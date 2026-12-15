package services

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/providers"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/launch/sshkey"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

type initialCloudTransport func(*http.Request) (*http.Response, error)

func (f initialCloudTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func initialProvisionFixture(t *testing.T) (*Service, *miniredis.Miniredis, string) {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	provisionTestSigner(t)
	agentVerMu.Lock()
	previousVersion, previousExpiry := agentVerCache, agentVerExpires
	agentVerCache, agentVerExpires = "1.0.0", time.Now().Add(time.Hour)
	agentVerMu.Unlock()
	t.Cleanup(func() {
		agentVerMu.Lock()
		defer agentVerMu.Unlock()
		agentVerCache, agentVerExpires = previousVersion, previousExpiry
	})
	svc, db, existing := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.AutoMigrate(&models.FirewallRule{}, &models.SSHKey{}, &models.ServerProvider{}))
	require.NoError(t, db.AutoMigrate(&models.ServerSSHKey{}))
	redis := miniredis.RunT(t)
	svc.Queue = queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { require.NoError(t, svc.Queue.Close()) })
	return svc, redis, existing.TeamID
}

func TestCreateServerRecoversFirstJobAfterQueueOutage(t *testing.T) {
	ctx := t.Context()
	svc, redis, teamID := initialProvisionFixture(t)
	account := models.ServerProvider{TeamID: &teamID, Provider: types.ProviderLinode, Connected: true, Credentials: dbtype.EncryptedString(`{"token":"test"}`)}
	require.NoError(t, svc.DB().Create(&account).Error)
	key := models.SSHKey{Name: "Deploy", PublicKey: "ssh-ed25519 test"}
	key.TeamID, key.UserID = teamID, "owner"
	require.NoError(t, svc.DB().Create(&key).Error)

	redis.SetError("ERR queue unavailable during create")
	created, err := svc.CreateServer(ctx, teamID, "owner", &dto.CreateServerRequest{
		Name: "Cloud app", Provider: types.ProviderLinode.String(), Type: "docker", Region: "us-east", Size: "g6-nanode-1",
		CredentialID: account.ID, SSHKeyIDs: []string{key.ID, key.ID},
	})
	require.NoError(t, err)
	stored, err := svc.GetServerRaw(ctx, created.ID, teamID)
	require.NoError(t, err)
	require.True(t, stored.InitialProvisionPending)
	var installed []string
	require.NoError(t, svc.DB().Model(&models.InstalledService{}).Where("server_id = ?", created.ID).Pluck("software", &installed).Error)
	require.ElementsMatch(t, []string{"docker", "traefik", "launch_agent"}, installed)
	var firewall []string
	require.NoError(t, svc.DB().Model(&models.FirewallRule{}).Where("server_id = ?", created.ID).Pluck("port", &firewall).Error)
	require.ElementsMatch(t, []string{"22", "80", "443"}, firewall)
	require.Nil(t, created.Progress)
	require.Equal(t, "Waiting for provisioning to start", *created.ProgressStep)
	status := dto.BuildProvisionStatus(stored, nil)
	require.NotNil(t, status.CurrentStep)
	require.Equal(t, "waiting_for_provisioning", status.CurrentStep.Name)

	redis.SetError("")
	workerQueue := queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { require.NoError(t, workerQueue.Close()) })
	inspector := workerQueue.Inspector()
	reconcile := func() {
		t.Helper()
		require.NoError(t, jobs.ReconcileInitialProvisioning(ctx, svc.DB(), workerQueue))
	}
	reconcile()
	reconcile()
	deliveries, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	require.Equal(t, jobs.TypeCreateOnProvider, deliveries[0].Type)

	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, deliveries[0].ID))
	reconcile()
	deliveries, err = inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	var payload jobs.CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(deliveries[0].Payload, &payload))
	require.Equal(t, created.ID, payload.ServerID)
	require.Equal(t, teamID, payload.TeamID)
	require.Equal(t, account.ID, payload.ServerProviderID)
	require.Equal(t, []string{key.ID}, payload.SSHKeyIDs)
	require.NotNil(t, payload.UserID)
	require.Equal(t, "owner", *payload.UserID)

	creates := 0
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = initialCloudTransport(func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "POST /v4/linode/instances":
			creates++
		case "GET /v4/linode/instances/42":
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":42,"ipv4":["192.0.2.42"]}`)), Request: r}, nil
	})
	deps := jobs.NewJobDepsWithParams(svc.DB(), svc.Repos(), svc.Logger, nil, nil, providers.NewFactory(sshkey.NewGeneratorWithBits(1024)), workerQueue)
	job := jobs.CreateOnProviderJob{Deps: deps, Payload: payload}
	require.NoError(t, job.Handle(ctx))
	require.NoError(t, job.Handle(ctx), "redelivery of an already completed create")
	require.Equal(t, 1, creates)
	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, deliveries[0].ID))
	reconcile()
	deliveries, err = inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	require.Equal(t, jobs.TypeWaitForServerToConnect, deliveries[0].Type)
	stored, err = svc.GetServerRaw(ctx, created.ID, teamID)
	require.NoError(t, err)
	require.False(t, stored.InitialProvisionPending)
	require.Equal(t, "42", stored.ProviderData["provider_server_id"])
}

func TestCreateServerPublishesInitialJobBeforeReturningWhenQueueIsAvailable(t *testing.T) {
	ctx := t.Context()
	svc, _, teamID := initialProvisionFixture(t)
	account := models.ServerProvider{TeamID: &teamID, Provider: types.ProviderLinode, Connected: true, Credentials: dbtype.EncryptedString(`{"token":"test"}`)}
	require.NoError(t, svc.DB().Create(&account).Error)
	created, err := svc.CreateServer(ctx, teamID, "owner", &dto.CreateServerRequest{
		Name: "Cloud app", Provider: types.ProviderLinode.String(), Type: "docker", Region: "us-east", Size: "g6-nanode-1", CredentialID: account.ID,
	})
	require.NoError(t, err)
	deliveries, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	require.Equal(t, jobs.TypeCreateOnProvider, deliveries[0].Type)
	var payload jobs.CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(deliveries[0].Payload, &payload))
	require.Equal(t, created.ID, payload.ServerID)
}

func TestConcurrentInitialProvisionReplacesArchivedDeliveryOnce(t *testing.T) {
	db := serverPostgresTestDB(t)
	for _, statement := range []string{
		"CREATE TABLE servers (id TEXT PRIMARY KEY, team_id TEXT, user_id TEXT, provider TEXT, server_provider_id TEXT, status TEXT, archived_at TIMESTAMP, updated_at TIMESTAMP, cloud_create_state TEXT, initial_provision_pending BOOLEAN, provision_attempt BIGINT)",
		"CREATE TABLE ssh_keys (id TEXT PRIMARY KEY, team_id TEXT)",
		"CREATE TABLE server_ssh_keys (server_id TEXT, ssh_key_id TEXT)",
		"INSERT INTO servers (id, team_id, user_id, provider, server_provider_id, status, cloud_create_state, initial_provision_pending, provision_attempt) VALUES ('server', 'team', 'owner', 'linode', 'connection', 'new', 'ready', TRUE, 0)",
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	redis := miniredis.RunT(t)
	client := queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	original, err := jobs.NewCreateOnProviderTask("server", "team", "connection", nil, nil)
	require.NoError(t, err)
	first, err := client.EnqueueDefault(original)
	require.NoError(t, err)
	inspector := client.Inspector()
	require.NoError(t, inspector.ArchiveTask(queue.QueueDefault, first.ID))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var contenders atomic.Int32
	var replacements atomic.Int64
	bothReady := make(chan struct{})
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:coordinate-replacement", func(tx *gorm.DB) {
		if contenders.Add(1) == 2 {
			close(bothReady)
		}
		select {
		case <-bothReady:
		case <-ctx.Done():
		}
	}))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:count-replacements", func(tx *gorm.DB) {
		replacements.Add(tx.RowsAffected)
	}))
	results := make(chan error, 2)
	for range 2 {
		go func() {
			results <- db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
				return jobs.ReconcileInitialProvisioning(ctx, conn, client)
			})
		}()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	require.EqualValues(t, 2, contenders.Load())
	require.EqualValues(t, 1, replacements.Load())
	var attempt int64
	require.NoError(t, db.Table("servers").Where("id = ?", "server").Pluck("provision_attempt", &attempt).Error)
	require.EqualValues(t, 1, attempt)
	deliveries, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	require.NotEqual(t, first.ID, deliveries[0].ID)
	require.Equal(t, jobs.TypeCreateOnProvider, deliveries[0].Type)
	var payload jobs.CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(deliveries[0].Payload, &payload))
	require.Equal(t, "server", payload.ServerID)
	require.Equal(t, attempt, payload.Attempt)
}

func TestInitialProvisioningLeavesCustomAndImportedServersAwaitingConnection(t *testing.T) {
	ctx := t.Context()
	svc, _, teamID := initialProvisionFixture(t)
	custom, err := svc.CreateServer(ctx, teamID, "owner", &dto.CreateServerRequest{
		Name: "BYO server", Provider: types.ProviderCustom.String(), Type: "docker", IP: "192.0.2.10",
	})
	require.NoError(t, err)
	require.NoError(t, svc.DB().Exec("CREATE UNIQUE INDEX idx_servers_contabo_import ON servers (team_id, contabo_instance_key)").Error)
	account := models.ServerProvider{TeamID: &teamID, Provider: types.ProviderContabo, Connected: true,
		Credentials: dbtype.EncryptedString(`{"client_id":"test","client_secret":"test","api_user":"test","api_password":"test"}`)}
	require.NoError(t, svc.DB().Create(&account).Error)
	stub := &contaboStub{}
	require.NoError(t, json.Unmarshal([]byte(`{"instanceId":123,"tenantId":"test","displayName":"Imported server","status":"running","osType":"Linux","ipConfig":{"v4":{"ip":"8.8.4.4"}}}`), &stub.instance))
	svc.contabo = stub
	importRequest := &dto.ImportContaboVPSRequest{InstanceID: "123", Type: "docker"}
	require.NoError(t, svc.DB().Exec("CREATE TRIGGER reject_import BEFORE INSERT ON servers BEGIN SELECT RAISE(ABORT, 'import failed'); END").Error)
	_, err = svc.ImportContaboVPS(ctx, account.ID, teamID, "owner", importRequest)
	require.ErrorContains(t, err, "import failed")
	require.NoError(t, svc.DB().Exec("DROP TRIGGER reject_import").Error)
	imported, err := svc.ImportContaboVPS(ctx, account.ID, teamID, "owner", importRequest)
	require.NoError(t, err)
	for _, server := range []dto.ServerResponse{custom, imported} {
		require.Equal(t, types.ServerStatusAwaitingConnection.String(), server.Status)
		stored, err := svc.GetServerRaw(ctx, server.ID, teamID)
		require.NoError(t, err)
		require.False(t, stored.InitialProvisionPending)
	}
	require.NoError(t, jobs.ReconcileInitialProvisioning(ctx, svc.DB(), svc.Queue))
	queues, err := svc.Queue.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, queues)
}
