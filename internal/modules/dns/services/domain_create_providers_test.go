package services

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/dns/dto"
	"github.com/kkz6/launch-go/internal/modules/dns/models"
	"github.com/kkz6/launch-go/internal/modules/dns/repositories"
	"github.com/kkz6/launch-go/internal/pkg/apperror"
	"github.com/kkz6/launch-go/internal/pkg/service"
	"github.com/kkz6/launch-go/tests/testapp"
)

func dnsImportFixture(t *testing.T, provider string) (*ServiceRegistry, *gorm.DB, *dto.CreateDomainRequest) {
	t.Helper()
	db := testapp.Database(t, &models.DomainProvider{}, &models.Domain{}, &models.DNSRecord{})
	require.NoError(t, db.Table("domain_providers").Create(map[string]any{
		"id": "provider", "team_id": "team", "user_id": "user", "provider": provider, "credentials": "",
	}).Error)
	logger := zerolog.Nop()
	deps := &ServiceDeps{ModuleDeps: service.ModuleDeps[*repositories.Registry]{
		Dependencies: service.Dependencies{DB: db, Logger: &logger}, Repos: repositories.NewRegistry(db),
	}}
	return NewServiceRegistry(deps), db, &dto.CreateDomainRequest{
		Label: "Example", Address: "example.org", Provider: "provider",
	}
}

type dnsRoundTripper func(*http.Request) (*http.Response, error)

func (f dnsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func interceptDNSRequests(t *testing.T, respond func(*http.Request) (*http.Response, error)) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = dnsRoundTripper(respond)
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func dnsHTTPResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{Request: req, StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestCreateDomainRetainsProviderZoneAfterLocalSaveFailure(t *testing.T) {
	for _, api := range []struct {
		provider, zoneID, lookupURL, createURL, deleteURL string
		missingCode                                       int
		missing, found, created                           string
	}{
		{
			provider: "cloudflare", zoneID: "zone-id",
			lookupURL: "https://api.cloudflare.com/client/v4/zones?name=example.org",
			createURL: "https://api.cloudflare.com/client/v4/zones", deleteURL: "https://api.cloudflare.com/client/v4/zones/zone-id",
			missingCode: http.StatusOK, missing: `{"success":true,"result":[]}`,
			found:   `{"success":true,"result":[{"id":"zone-id","name":"example.org","name_servers":["ns.example.org"]}]}`,
			created: `{"success":true,"result":{"id":"zone-id"}}`,
		},
		{
			provider: "digitalocean", zoneID: "example.org",
			lookupURL: "https://api.digitalocean.com/v2/domains/example.org",
			createURL: "https://api.digitalocean.com/v2/domains", deleteURL: "https://api.digitalocean.com/v2/domains/example.org",
			missingCode: http.StatusNotFound, missing: `{"id":"not_found"}`,
			found: `{"domain":{"name":"example.org"}}`, created: `{"domain":{"name":"example.org"}}`,
		},
	} {
		for _, initial := range []struct {
			name   string
			exists bool
		}{{"existing", true}, {"new", false}} {
			t.Run(api.provider+"/"+initial.name, func(t *testing.T) {
				registry, db, req := dnsImportFixture(t, api.provider)
				zonesCreated, zonesDeleted := 0, 0
				exists := initial.exists
				interceptDNSRequests(t, func(r *http.Request) (*http.Response, error) {
					switch r.Method {
					case http.MethodGet:
						require.Equal(t, api.lookupURL, r.URL.String())
						if !exists {
							return dnsHTTPResponse(r, api.missingCode, api.missing), nil
						}
						return dnsHTTPResponse(r, http.StatusOK, api.found), nil
					case http.MethodPost:
						require.Equal(t, api.createURL, r.URL.String())
						require.False(t, exists, "must adopt an existing zone")
						exists = true
						zonesCreated++
						return dnsHTTPResponse(r, http.StatusCreated, api.created), nil
					case http.MethodDelete:
						require.Equal(t, api.deleteURL, r.URL.String())
						exists = false
						zonesDeleted++
						return dnsHTTPResponse(r, http.StatusNoContent, ""), nil
					default:
						t.Fatalf("unexpected provider request: %s %s", r.Method, r.URL)
						return nil, nil
					}
				})

				require.NoError(t, db.Exec("CREATE TRIGGER reject_domain BEFORE INSERT ON domains BEGIN SELECT RAISE(ABORT, 'forced write failure'); END").Error)
				ctx := t.Context()
				domains := registry.Domain()
				_, err := domains.CreateDomain(ctx, "team", "user", req)
				require.Zero(t, zonesDeleted)
				var saveErr *apperror.AppError
				require.ErrorAs(t, err, &saveErr)
				require.Equal(t, "dns.domain_save_unconfirmed", saveErr.Code)
				require.Equal(t, http.StatusInternalServerError, saveErr.HTTPStatus)
				require.ErrorContains(t, saveErr.Err, "forced write failure")
				require.NotContains(t, saveErr.Message, "forced write failure")
				require.True(t, exists)
				var count int64
				require.NoError(t, db.Model(&models.Domain{}).Count(&count).Error)
				require.Zero(t, count)

				require.NoError(t, db.Exec("DROP TRIGGER reject_domain").Error)
				saved, err := domains.CreateDomain(ctx, "team", "user", req)
				require.NoError(t, err)
				require.Equal(t, api.zoneID, saved.ProviderID)
				require.NoError(t, domains.DeleteDomain(ctx, saved.ID, "team", "user", false))
				require.True(t, exists, "local-only deletion must retain the provider zone")
				require.Zero(t, zonesDeleted)

				saved, err = domains.CreateDomain(ctx, "team", "user", req)
				require.NoError(t, err)
				require.NoError(t, domains.DeleteDomain(ctx, saved.ID, "team", "user", true))
				require.False(t, exists)
				require.Equal(t, 1, zonesDeleted)
				if initial.exists {
					require.Zero(t, zonesCreated)
				} else {
					require.Equal(t, 1, zonesCreated)
				}
			})
		}
	}
}

func TestCreateDomainRequiresProvidersFromTheCurrentTeam(t *testing.T) {
	registry, _, req := dnsImportFixture(t, "digitalocean")
	interceptDNSRequests(t, func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected provider request: %s %s", r.Method, r.URL)
		return nil, nil
	})
	_, err := registry.Domain().CreateDomain(t.Context(), "other-team", "user", req)
	var failure *fiber.Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusNotFound, failure.Code)
}

func TestCreateDomainRejectsUnsupportedProvider(t *testing.T) {
	registry, _, req := dnsImportFixture(t, "unknown")
	_, err := registry.Domain().CreateDomain(t.Context(), "team", "user", req)
	require.ErrorContains(t, err, "unsupported provider: unknown")
}

func TestCreateDomainStopsWhenProviderRejectsZoneCreation(t *testing.T) {
	registry, db, req := dnsImportFixture(t, "digitalocean")
	var requests []string
	interceptDNSRequests(t, func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method {
		case http.MethodGet:
			return dnsHTTPResponse(r, http.StatusNotFound, `{}`), nil
		case http.MethodPost:
			return dnsHTTPResponse(r, http.StatusForbidden, `{"message":"forbidden"}`), nil
		default:
			t.Fatalf("unexpected provider request: %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	_, err := registry.Domain().CreateDomain(t.Context(), "team", "user", req)
	var failure *fiber.Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusForbidden, failure.Code)
	require.Equal(t, []string{"GET /v2/domains/example.org", "POST /v2/domains"}, requests)
	var count int64
	require.NoError(t, db.Model(&models.Domain{}).Count(&count).Error)
	require.Zero(t, count)
}
