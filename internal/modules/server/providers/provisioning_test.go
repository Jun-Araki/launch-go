package providers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/launch/sshkey"
)

func TestVerifyProvisionInstance(t *testing.T) {
	for _, tc := range []struct {
		provider        types.ServerProvider
		key, path, body string
	}{
		{types.ProviderDigitalOcean, "droplet_id", "/droplets/41", `{"droplet":{"id":41,"networks":{"v4":[{"type":"public","ip_address":"192.0.2.1"}]}}}`},
		{types.ProviderHetzner, "hetzner_id", "/servers/41", `{"server":{"id":41,"public_net":{"ipv4":{"ip":"192.0.2.1"}}}}`},
		{types.ProviderLinode, "linode_id", "/linode/instances/41", `{"id":41,"ipv4":["192.0.2.1"]}`},
		{types.ProviderVultr, "vultr_id", "/instances/41", `{"instance":{"id":"41","main_ip":"192.0.2.1"}}`},
	} {
		t.Run(string(tc.provider), func(t *testing.T) {
			status, body := http.StatusOK, tc.body
			credentials := map[string]any{"token": "test"}
			requests := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("lookup did not use the connection credential")
				}
				if r.Method != http.MethodGet || r.URL.Path != tc.path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
			}))
			defer api.Close()
			provider := testCloudProviders(api.URL, nil)[string(tc.provider)]
			server := &models.Server{Provider: tc.provider, ProviderData: map[string]any{"provider_server_id": float64(41)}}
			get := func() error {
				ip, err := provider.GetPublicIPv4(t.Context(), server, credentials)
				if err == nil {
					require.Equal(t, "192.0.2.1", ip)
				}
				return err
			}
			require.NoError(t, get())
			delete(server.ProviderData, "provider_server_id")
			require.ErrorContains(t, get(), "instance ID is missing")
			server.ProviderData[tc.key] = "41"
			require.NoError(t, get())
			delete(credentials, "token")
			require.ErrorIs(t, get(), ErrInvalidCredentials)
			credentials["token"] = "test"
			server.ProviderData["provider_server_id"] = "41"
			server.ProviderData[tc.key] = "42"
			require.Error(t, get())
			require.Equal(t, 2, requests)
			server.ProviderData[tc.key] = "41"
			body = strings.ReplaceAll(tc.body, "41", "42")
			require.Error(t, get())
			status = http.StatusTemporaryRedirect
			require.Error(t, get())
			status = http.StatusForbidden
			err := get()
			require.Error(t, err)
			require.False(t, IsInstanceNotFound(err))
			status = http.StatusNotFound
			require.True(t, IsInstanceNotFound(get()))
		})
	}
}

func TestProvisionInstanceIDRejectsUnusableIdentity(t *testing.T) {
	for _, id := range []any{nil, "", "../instances/42", "41?other=42", "41/42", 4.5} {
		server := &models.Server{Provider: types.ProviderDigitalOcean, ProviderData: map[string]any{"droplet_id": id}}
		_, err := ProvisionInstanceID(server)
		require.Error(t, err)
	}
	_, err := ProvisionInstanceID(&models.Server{Provider: types.ProviderAWS})
	require.Error(t, err)
}

type provisioningKeyGenerator struct {
	sshkey.Generator
	err error
}

func (g provisioningKeyGenerator) Generate() (*sshkey.KeyPair, error) {
	return &sshkey.KeyPair{PublicKey: "public-key", PrivateKey: "private-key"}, g.err
}

func TestCloudCreateFailureClassification(t *testing.T) {
	for _, cloud := range []struct {
		name, keyPath, vmPath string
	}{
		{"digitalocean", "/account/keys", "/droplets"},
		{"hetzner", "/ssh_keys", "/servers"},
		{"linode", "", "/linode/instances"},
		{"vultr", "/ssh-keys", "/instances"},
	} {
		for _, tc := range []struct {
			name                                                      string
			keyStatus, vmStatus                                       int
			invalidKey, keyGenerationFails, safeToRetry, loseResponse bool
		}{
			{name: "key generation failed", keyGenerationFails: true, safeToRetry: true},
			{name: "key registration failed", keyStatus: http.StatusServiceUnavailable, safeToRetry: true},
			{name: "key response missing ID", keyStatus: http.StatusCreated, invalidKey: true, safeToRetry: true},
			{name: "VM create rejected", vmStatus: http.StatusUnprocessableEntity, safeToRetry: true},
			{name: "VM create unauthorized", vmStatus: http.StatusUnauthorized, safeToRetry: true},
			{name: "VM create redirected", vmStatus: http.StatusTemporaryRedirect},
			{name: "VM create unconfirmed", vmStatus: http.StatusServiceUnavailable},
			{name: "response lost after VM create", vmStatus: http.StatusCreated, loseResponse: true},
			{name: "VM create malformed response", vmStatus: http.StatusCreated},
		} {
			if cloud.keyPath == "" && tc.keyStatus > 0 {
				continue
			}
			t.Run(cloud.name+"/"+tc.name, func(t *testing.T) {
				var requests []string
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests = append(requests, r.URL.Path)
					if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer test" {
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					}
					switch r.URL.Path {
					case cloud.keyPath:
						if tc.keyStatus > 0 {
							w.WriteHeader(tc.keyStatus)
						}
						if tc.invalidKey {
							_, _ = w.Write([]byte(`{"ssh_key":{}}`))
						} else {
							_, _ = w.Write([]byte(`{"ssh_key":{"id":"51"}}`))
						}
					case cloud.vmPath:
						if tc.loseResponse {
							panic(http.ErrAbortHandler)
						}
						w.Header().Set("Location", "/redirected")
						w.WriteHeader(tc.vmStatus)
						if tc.vmStatus == http.StatusCreated {
							_, _ = w.Write([]byte("invalid JSON"))
						}
					default:
						t.Errorf("unexpected provider path %s", r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
				generator := provisioningKeyGenerator{}
				if tc.keyGenerationFails {
					generator.err = errors.New("generate key failed")
				}
				provider := testCloudProviders(api.URL, generator)[cloud.name]
				_, err := provider.Create(t.Context(), &models.Server{Provider: provider.Type()}, map[string]any{"token": "test"})
				api.Close()
				require.Error(t, err)
				require.Equal(t, tc.safeToRetry, IsDefinitiveCreateRejection(err), "%v", err)
				var want []string
				if !tc.keyGenerationFails && cloud.keyPath != "" {
					want = append(want, cloud.keyPath)
				}
				if tc.vmStatus != 0 {
					want = append(want, cloud.vmPath)
				}
				require.Equal(t, want, requests)
			})
		}
	}
}

func TestVultrInvalidImageRejectedBeforeCreate(t *testing.T) {
	provider := NewVultrProvider(nil)
	provider.config.Images = map[string]any{types.OSUbuntu24.String(): "invalid"}
	_, err := provider.Create(t.Context(), &models.Server{}, map[string]any{"token": "test"})
	require.ErrorIs(t, err, errBeforeInstanceCreate)
}
