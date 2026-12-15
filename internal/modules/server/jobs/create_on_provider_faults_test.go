package jobs

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
)

func TestCloudCreateRejectsUnusableConnectionsAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		setup         func(*testing.T, *cloudRecoveryFixture)
	}{
		{"missing connection", "find cloud provider connection", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Delete(&models.ServerProvider{}, "id = ?", "provider-a").Error)
		}},
		{"connection moved to another team", "connection is unavailable", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Model(&models.ServerProvider{}).Where("id = ?", "provider-a").Update("team_id", "team-b").Error)
		}},
		{"invalid credentials", "credentials are invalid", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Model(&models.ServerProvider{}).Where("id = ?", "provider-a").Update("credentials", dbtype.EncryptedString("not valid JSON")).Error)
		}},
		{"unknown provider", "unsupported provider", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Model(&models.ServerProvider{}).Where("id = ?", "provider-a").Update("provider", "unknown").Error)
			require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("provider", "unknown").Error)
		}},
		{"conflicting identities", "invalid or inconsistent", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("provider_data", dbtype.JSONMap{"droplet_id": "41", "provider_server_id": "42"}).Error)
		}},
		{"created VM is missing its identity", "could not confirm", func(t *testing.T, f *cloudRecoveryFixture) {
			require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("cloud_create_state", models.CloudCreateCreated).Error)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
			tc.setup(t, f)
			require.ErrorContains(t, f.job.Handle(t.Context()), tc.message)
			require.Zero(t, f.creates)
			require.Zero(t, f.lookups)
		})
	}
}

func TestCloudReplacementChecksRemovalAndPreservesRejection(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateDeleted, dbtype.JSONMap{"droplet_id": "34"})
	f.lookupStatus = http.StatusForbidden
	require.ErrorContains(t, f.job.Handle(t.Context()), "verify removal of previous instance")
	require.Zero(t, f.creates)
	f.lookupStatus = http.StatusNotFound
	f.createStatus = http.StatusUnprocessableEntity
	require.ErrorContains(t, f.job.Handle(t.Context()), "create cloud server")
	s := f.server(t)
	require.Equal(t, models.CloudCreateDeleted, s.CloudCreateState)
	require.Equal(t, "34", s.ProviderData["droplet_id"])
	require.Equal(t, 1, f.creates)
}

func TestCloudCreateRequiresDurableClaimAndRejection(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, state, message string
		creates                       int
	}{
		{"claim", "WHEN NEW.cloud_create_state = 'pending'", models.CloudCreateReady, "storage error", 0},
		{"rejection", "WHEN OLD.cloud_create_state = 'pending' AND NEW.cloud_create_state = 'ready'", models.CloudCreatePending, "record rejected create", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
			f.createStatus = http.StatusUnprocessableEntity
			require.NoError(t, f.db.Exec("CREATE TRIGGER fail_cloud_update BEFORE UPDATE ON servers "+tc.trigger+" BEGIN SELECT RAISE(ABORT,'storage error'); END").Error)
			require.ErrorContains(t, f.job.Handle(t.Context()), tc.message)
			require.Equal(t, tc.creates, f.creates)
			require.Equal(t, tc.state, f.server(t).CloudCreateState)
		})
	}
}

func TestCloudCreateUnusableSuccessResponseBlocksReplay(t *testing.T) {
	for _, body := range []string{`{"droplet":{}}`, `{"droplet":{"id":"../wrong"}}`} {
		t.Run(body, func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
			next := http.DefaultTransport
			http.DefaultTransport = deleteRoundTripper(func(r *http.Request) (*http.Response, error) {
				resp, err := next.RoundTrip(r)
				if err == nil && r.URL.Path == "/v2/droplets" {
					require.NoError(t, resp.Body.Close())
					resp.Body = io.NopCloser(strings.NewReader(body))
				}
				return resp, err
			})
			require.ErrorIs(t, f.job.Handle(t.Context()), errCloudCreateUnconfirmed)
			require.ErrorIs(t, f.retry(t).Handle(t.Context()), errCloudCreateUnconfirmed)
			require.Equal(t, models.CloudCreatePending, f.server(t).CloudCreateState)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestCloudCreateLateResultDoesNotOverwriteAnotherAttempt(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	f.duringCreate = func() {
		require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("provision_attempt", 9).Error)
	}
	require.ErrorContains(t, f.job.Handle(t.Context()), "server changed before saving")
	s := f.server(t)
	require.Equal(t, int64(9), s.ProvisionAttempt)
	require.Empty(t, s.ProviderData)
	require.Equal(t, 1, f.creates)
	require.Zero(t, f.lookups)
}

func TestCloudCreateCanceledWhileWaitingForAddressRetainsVM(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	next := http.DefaultTransport
	http.DefaultTransport = deleteRoundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if err == nil && r.URL.Path == "/v2/droplets/35" {
			require.NoError(t, resp.Body.Close())
			resp.Body = io.NopCloser(strings.NewReader(`{"droplet":{"id":35}}`))
			cancel()
		}
		return resp, err
	})
	require.ErrorIs(t, f.job.Handle(ctx), context.Canceled)
	http.DefaultTransport = next
	require.NoError(t, f.retry(t).Handle(t.Context()))
	s := f.server(t)
	require.Equal(t, "35", s.ProviderData["provider_server_id"])
	require.Equal(t, "192.0.2.35", *s.PublicIPv4)
	require.Equal(t, 1, f.creates)
}

func TestCloudSaveProviderAddressBeforeHandoff(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	require.NoError(t, f.db.Model(&models.ServerProvider{}).Where("id = ?", "provider-a").Update("provider", types.ProviderLinode).Error)
	require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("provider", types.ProviderLinode).Error)
	var requests []string
	http.DefaultTransport = deleteRoundTripper(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "api.linode.com", r.URL.Host)
		requests = append(requests, r.Method+" "+r.URL.Path)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: r,
			Body: io.NopCloser(strings.NewReader(`{"id":35,"ipv4":["192.0.2.35"],"specs":{"vcpus":2,"memory":4096,"disk":8192}}`))}, nil
	})
	require.NoError(t, f.job.Handle(t.Context()))
	require.NoError(t, f.retry(t).Handle(t.Context()))
	require.Equal(t, []string{"POST /v4/linode/instances", "GET /v4/linode/instances/35"}, requests)
	s := f.server(t)
	require.Equal(t, "35", s.ProviderData["provider_server_id"])
	require.Equal(t, "192.0.2.35", *s.PublicIPv4)
}

func TestCloudFailureCallbackDoesNotOverwriteConfirmedCreate(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreatePending, dbtype.JSONMap{})
	err := f.job.Handle(t.Context())
	require.ErrorIs(t, err, errCloudCreateUnconfirmed)
	require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Updates(map[string]any{
		"cloud_create_state": models.CloudCreateCreated, "provider_data": dbtype.JSONMap{"droplet_id": "35"}, "status": types.ServerStatusStarting,
	}).Error)
	f.job.Failed(t.Context(), err)
	s := f.server(t)
	require.Equal(t, types.ServerStatusStarting, s.Status)
	require.Equal(t, "35", s.ProviderData["droplet_id"])
}

func TestCloudResumeWaitsForAddressWriteBeforeDispatch(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateCreated, dbtype.JSONMap{"droplet_id": "35"})
	require.NoError(t, f.db.Exec("CREATE TRIGGER fail_resume BEFORE UPDATE OF status ON servers BEGIN SELECT RAISE(ABORT, 'write unavailable'); END").Error)
	err := f.job.Handle(t.Context())
	require.ErrorContains(t, err, "write unavailable")
	f.job.Failed(t.Context(), err)
	require.Equal(t, types.ServerStatusNew, f.server(t).Status)
	queues, err := f.client.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, queues)
	require.Empty(t, f.job.Deps.Broadcaster.(*deleteBroadcast).events)
	require.NoError(t, f.db.Exec("DROP TRIGGER fail_resume").Error)
	require.NoError(t, f.job.Handle(t.Context()))
	require.Equal(t, types.ServerStatusStarting, f.server(t).Status)
	require.Equal(t, 2, f.lookups)
	require.Zero(t, f.creates)
}
