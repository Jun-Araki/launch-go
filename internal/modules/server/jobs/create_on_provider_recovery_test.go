package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/providers"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/launch/sshkey"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

type cloudRecoveryFixture struct {
	job              *CreateOnProviderJob
	db               *gorm.DB
	client           *queue.Client
	creates, lookups int
	lookupStatus     int
	createStatus     int
	duringCreate     func()
}

func cloudRecoveryTest(t *testing.T, state string, data dbtype.JSONMap) *cloudRecoveryFixture {
	t.Helper()
	fixture, db, _, _ := newDeleteTestJob(t, http.StatusOK)
	require.NoError(t, db.Model(&models.Server{}).Where("id = ?", "server-a").Updates(map[string]any{
		"status": types.ServerStatusNew, "cloud_create_state": state, "provider_data": data,
		"completed_provision_steps": dbtype.JSONStringSlice{"setup"},
	}).Error)
	fixture.Deps.ProviderFactory = providers.NewFactory(sshkey.NewGeneratorWithBits(1024))
	client := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	fixture.Deps.Queue = client
	f := &cloudRecoveryFixture{
		job: &CreateOnProviderJob{Deps: fixture.Deps, Payload: CreateOnProviderPayload{
			ServerID: "server-a", TeamID: "team-a", ServerProviderID: "provider-a",
			SSHKeyIDs: []string{"key-a"},
		}},
		db: db, client: client, lookupStatus: http.StatusOK, createStatus: http.StatusCreated,
	}
	http.DefaultTransport = deleteRoundTripper(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "api.digitalocean.com", r.URL.Host)
		var body string
		status := http.StatusOK
		switch r.Method + " " + r.URL.Path {
		case "POST /v2/account/keys":
			body = `{"ssh_key":{"id":12}}`
		case "POST /v2/droplets":
			f.creates++
			if f.duringCreate != nil {
				f.duringCreate()
			}
			if f.createStatus == 0 {
				return nil, errors.New("lost cloud reply")
			}
			status = f.createStatus
			body = `{"droplet":{"id":35}}`
		case "GET /v2/droplets/35", "GET /v2/droplets/34":
			f.lookups++
			if r.URL.Path == "/v2/droplets/34" {
				status = f.lookupStatus
			}
			body = fmt.Sprintf(`{"droplet":{"id":%s,"networks":{"v4":[{"type":"public","ip_address":"192.0.2.35"}]}}}`, strings.TrimPrefix(r.URL.Path, "/v2/droplets/"))
		default:
			return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return f
}

func (f *cloudRecoveryFixture) server(t *testing.T) *models.Server {
	t.Helper()
	var server models.Server
	require.NoError(t, f.db.First(&server, "id = ?", "server-a").Error)
	return &server
}

func (f *cloudRecoveryFixture) retry(t *testing.T) *CreateOnProviderJob {
	t.Helper()
	f.job.Payload.Attempt++
	require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", f.job.Payload.ServerID).
		Updates(map[string]any{"status": types.ServerStatusStarting, "provision_attempt": f.job.Payload.Attempt}).Error)
	return &CreateOnProviderJob{Deps: f.job.Deps, Payload: f.job.Payload}
}

func TestCloudResumeChecksSavedVMBeforeCreating(t *testing.T) {
	for _, tt := range []struct {
		name, state         string
		lookup              int
		connected, succeeds bool
		creates             int
	}{
		{"live disconnected VM", "", 200, false, true, 0},
		{"live connected VM", models.CloudCreateCreated, 200, true, true, 0},
		{"legacy missing VM", "", 404, false, false, 0},
		{"provider rejects lookup", models.CloudCreateCreated, 403, false, false, 0},
		{"cleanup not yet complete", models.CloudCreateDeleted, 200, false, false, 0},
		{"cleanup verified", models.CloudCreateDeleted, 404, false, true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := cloudRecoveryTest(t, tt.state, dbtype.JSONMap{"provider_server_id": "34"})
			require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Updates(map[string]any{
				"connected": tt.connected, "public_ipv4": "192.0.2.1",
			}).Error)
			f.lookupStatus = tt.lookup
			resume := f.retry(t)
			err := resume.Handle(t.Context())
			require.Equal(t, tt.creates, f.creates)
			require.Positive(t, f.lookups)
			if !tt.succeeds {
				require.Error(t, err)
				resume.Failed(t.Context(), err)
				require.Equal(t, types.ServerStatusFailed, f.server(t).Status)
				names, err := f.client.Inspector().Queues()
				require.NoError(t, err)
				require.Empty(t, names)
				return
			}
			require.NoError(t, err)
			prefix := "wait_connect"
			if tt.connected {
				prefix = "provision"
			}
			id, _ := provisionTaskID(prefix, "server-a", []int64{resume.Payload.Attempt})
			_, err = f.client.Inspector().GetTaskInfo(queue.QueueDefault, id)
			require.NoError(t, err)
			server := f.server(t)
			require.Equal(t, "192.0.2.35", *server.PublicIPv4)
			if tt.creates == 0 {
				require.Equal(t, dbtype.JSONStringSlice{"setup"}, server.CompletedProvisionSteps)
			}
		})
	}
}

func TestCloudCreatePreservesUncertainOutcome(t *testing.T) {
	for _, mode := range []string{"lost reply", "saved ID write failed", "provider rejected create"} {
		t.Run(mode, func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
			switch mode {
			case "lost reply":
				f.createStatus = 0
			case "saved ID write failed":
				require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_result BEFORE UPDATE ON servers WHEN NEW.cloud_create_state = 'created' BEGIN SELECT RAISE(ABORT,'failed write'); END`).Error)
			case "provider rejected create":
				f.createStatus = http.StatusUnprocessableEntity
			}
			err := f.job.Handle(t.Context())
			require.Error(t, err)
			f.job.Failed(t.Context(), err)
			require.Equal(t, 1, f.creates)
			if mode == "provider rejected create" {
				require.Equal(t, models.CloudCreateReady, f.server(t).CloudCreateState)
				return
			}
			require.Equal(t, models.CloudCreatePending, f.server(t).CloudCreateState)
			resume := f.retry(t)
			require.ErrorIs(t, resume.Handle(t.Context()), errCloudCreateUnconfirmed)
			require.Equal(t, 1, f.creates)
		})
	}
}

func TestLateCloudCreateResponseSurvivesDuplicateDelivery(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	f.duringCreate = func() {
		duplicate := &CreateOnProviderJob{Deps: f.job.Deps, Payload: f.job.Payload}
		err := duplicate.Handle(context.Background())
		require.ErrorIs(t, err, errCloudCreateUnconfirmed)
		duplicate.Failed(t.Context(), err)
		require.Equal(t, types.ServerStatusFailed, f.server(t).Status)
	}
	require.NoError(t, f.job.Handle(t.Context()))
	require.Equal(t, 1, f.creates)
	require.Equal(t, "35", f.server(t).ProviderData["provider_server_id"])
	require.Equal(t, types.ServerStatusStarting, f.server(t).Status)
}

func TestCloudCreateIgnoresStaleAttemptAndWrongTeam(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	for _, payload := range []CreateOnProviderPayload{
		{TeamID: "team-b", ServerID: "server-a", ServerProviderID: "provider-a"},
		{TeamID: "team-a", ServerID: "server-a", ServerProviderID: "provider-b"},
		{TeamID: "team-a", ServerID: "server-a", ServerProviderID: "provider-a", Attempt: 9},
	} {
		job := CreateOnProviderJob{Deps: f.job.Deps, Payload: payload}
		err := job.Handle(t.Context())
		if err != nil {
			job.Failed(t.Context(), err)
		}
	}
	require.Zero(t, f.creates)
	require.Zero(t, f.lookups)
	require.Equal(t, types.ServerStatusNew, f.server(t).Status)
}

func TestCloudCreateFailureRecoversFirstLookupWithoutOverwritingSuccessor(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprint(queued), func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateCreated, dbtype.JSONMap{"provider_server_id": "35"})
			require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Update("status", types.ServerStatusStarting).Error)
			if queued {
				task, err := NewWaitForServerToConnectTask("server-a", "team-a", "provider-a", nil, nil)
				require.NoError(t, err)
				_, err = f.client.EnqueueDefault(task)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := f.job.Handle(ctx)
			require.ErrorIs(t, err, context.Canceled)
			f.job.Failed(ctx, err)
			want := types.ServerStatusFailed
			if queued {
				want = types.ServerStatusStarting
			}
			require.Equal(t, want, f.server(t).Status)
			require.Zero(t, f.creates)
		})
	}
}

func TestCloudCreatePersistsKnownInstanceWhenJobIsCanceled(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, dbtype.JSONMap{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.duringCreate = cancel
	err := f.job.Handle(ctx)
	require.ErrorIs(t, err, context.Canceled)
	f.job.Failed(ctx, err)
	server := f.server(t)
	require.Equal(t, "35", server.ProviderData["provider_server_id"])
	require.Equal(t, models.CloudCreateCreated, server.CloudCreateState)
	require.Equal(t, types.ServerStatusFailed, server.Status)
	require.Equal(t, 1, f.creates)
}
