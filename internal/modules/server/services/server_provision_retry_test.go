package services

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/service"
)

func failedServerFixture(t *testing.T, provider types.ServerProvider) (*Service, *gorm.DB, models.Server) {
	t.Helper()
	svc, db, server := serverDeleteFixture(t, provider)
	require.NoError(t, db.AutoMigrate(&models.SSHKey{}, &models.ServerSSHKey{}))
	lastError := "previous setup failed"
	server.Status, server.ProvisionError, server.Progress = types.ServerStatusFailed, &lastError, 37
	if provider != types.ProviderCustom {
		credentialID := "credential"
		server.ServerProviderID = &credentialID
		server.ProviderData = dbtype.JSONMap{"provider_server_id": "123"}
	}
	require.NoError(t, db.Save(&server).Error)
	return svc, db, server
}

func TestRetryProvisionQueuesOneFreshAttemptDespiteArchivedTask(t *testing.T) {
	for _, tc := range []struct {
		name      string
		provider  types.ServerProvider
		connected bool
		imported  bool
	}{
		{"cloud before SSH", types.ProviderDigitalOcean, false, false},
		{"cloud after SSH", types.ProviderDigitalOcean, true, false},
		{"custom", types.ProviderCustom, true, false},
		{"imported Contabo", types.ProviderCustom, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, server := failedServerFixture(t, tc.provider)
			attachTestQueue(t, svc)
			ctx := t.Context()
			server.Connected = tc.connected
			if tc.imported {
				key := "contabo-123"
				server.ContaboInstanceKey = &key
			}
			require.NoError(t, db.Save(&server).Error)
			key := models.SSHKey{Name: "backup key", PublicKey: "ssh-ed25519 test"}
			key.TeamID = server.TeamID
			require.NoError(t, db.Create(&key).Error)
			require.NoError(t, db.Create(&models.ServerSSHKey{ServerID: server.ID, SSHKeyID: key.ID}).Error)

			var original *asynq.Task
			var err error
			if server.Provider == types.ProviderCustom {
				original, err = jobs.NewProvisionServerTask(server.ID, server.TeamID, nil, nil)
			} else {
				original, err = jobs.NewCreateOnProviderTask(server.ID, server.TeamID, *server.ServerProviderID, nil, nil)
			}
			require.NoError(t, err)
			first, err := svc.Queue.EnqueueDefault(original)
			require.NoError(t, err)
			require.NoError(t, svc.Queue.Inspector().ArchiveTask(queue.QueueDefault, first.ID))
			_, err = svc.Queue.EnqueueDefault(original)
			require.ErrorIs(t, err, asynq.ErrTaskIDConflict)

			const callers = 4
			results := make(chan error, callers)
			for range callers {
				go func() { results <- svc.RetryProvision(ctx, server.ID, server.TeamID, "owner") }()
			}
			for range callers {
				require.NoError(t, <-results)
			}

			var stored models.Server
			require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
			require.Equal(t, types.ServerStatusStarting, stored.Status)
			require.Nil(t, stored.ProvisionError)
			require.Positive(t, stored.ProvisionAttempt)
			inspector := svc.Queue.Inspector()
			pending, err := inspector.ListPendingTasks(queue.QueueDefault)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.NotEqual(t, first.ID, pending[0].ID)
			require.Equal(t, original.Type(), pending[0].Type)
			var payload jobs.CreateOnProviderPayload
			require.NoError(t, json.Unmarshal(pending[0].Payload, &payload))
			require.Equal(t, server.ID, payload.ServerID)
			require.Equal(t, server.TeamID, payload.TeamID)
			require.Equal(t, stored.ProvisionAttempt, payload.Attempt)
			require.Equal(t, []string{key.ID}, payload.SSHKeyIDs)
			require.Equal(t, "owner", *payload.UserID)
			if server.Provider != types.ProviderCustom {
				require.Equal(t, *server.ServerProviderID, payload.ServerProviderID)
			}
			archived, err := inspector.GetTaskInfo(queue.QueueDefault, first.ID)
			require.NoError(t, err)
			require.Equal(t, asynq.TaskStateArchived, archived.State)
		})
	}
}

func TestRetryProvisionPreservesFailureUntilWorkIsQueued(t *testing.T) {
	for _, tc := range []string{"wrong team", "archived server", "missing queue", "queue error", "inspect error", "SSH setup running", "unknown creation", "legacy missing ID", "malformed ID", "missing credential", "SSH key load failed", "claim update failed"} {
		t.Run(tc, func(t *testing.T) {
			svc, db, server := failedServerFixture(t, types.ProviderDigitalOcean)
			team := server.TeamID
			switch tc {
			case "inspect error":
				server.Status = types.ServerStatusStarting
			case "SSH setup running":
				server.Status = types.ServerStatusProvisioning
			case "wrong team":
				team = "someone-else"
			case "archived server":
				now := time.Now()
				server.ArchivedAt = &now
			case "unknown creation":
				server.CloudCreateState = models.CloudCreatePending
			case "legacy missing ID":
				server.ProviderData = nil
			case "malformed ID":
				server.ProviderData = dbtype.JSONMap{"droplet_id": []string{"123"}}
			case "missing credential":
				server.ServerProviderID = nil
			case "claim update failed":
				require.NoError(t, db.Exec("CREATE TRIGGER reject_retry_claim BEFORE UPDATE OF provision_attempt ON servers WHEN NEW.provision_attempt != OLD.provision_attempt BEGIN SELECT RAISE(ABORT, 'claim failed'); END").Error)
			case "SSH key load failed":
				require.NoError(t, db.Migrator().DropTable(&models.ServerSSHKey{}))
			}
			require.NoError(t, db.Save(&server).Error)
			if tc == "queue error" || tc == "inspect error" {
				redis := miniredis.RunT(t)
				redis.SetError("ERR queue unavailable")
				svc.Queue = queue.NewClient(config.RedisConfig{Address: redis.Addr()})
				t.Cleanup(func() { require.NoError(t, svc.Queue.Close()) })
			} else if tc != "missing queue" {
				attachTestQueue(t, svc)
			}

			err := svc.RetryProvision(t.Context(), server.ID, team, "owner")
			require.Error(t, err)
			if tc == "unknown creation" || tc == "legacy missing ID" || tc == "malformed ID" {
				require.ErrorContains(t, err, "Check the provider account")
			}
			var stored models.Server
			require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
			require.Equal(t, server.Status, stored.Status)
			require.Equal(t, server.ProvisionError, stored.ProvisionError)
			require.Equal(t, server.ProvisionAttempt, stored.ProvisionAttempt)
			require.Equal(t, server.Progress, stored.Progress)
			if svc.Queue != nil && tc != "queue error" && tc != "inspect error" {
				queues, err := svc.Queue.Inspector().Queues()
				require.NoError(t, err)
				require.Empty(t, queues)
			}
		})
	}
}

func TestRetryProvisionRecoversStartingServerAfterDeliveryStops(t *testing.T) {
	for _, tc := range []string{"missing legacy delivery", "archived delivery"} {
		t.Run(tc, func(t *testing.T) {
			svc, db, server := failedServerFixture(t, types.ProviderDigitalOcean)
			attachTestQueue(t, svc)
			server.Status = types.ServerStatusStarting
			if tc == "archived delivery" {
				server.ProvisionAttempt = 12
				task, err := jobs.NewWaitForServerToConnectTask(server.ID, server.TeamID, *server.ServerProviderID, nil, nil, server.ProvisionAttempt)
				require.NoError(t, err)
				info, err := svc.Queue.EnqueueDefault(task)
				require.NoError(t, err)
				require.NoError(t, svc.Queue.Inspector().ArchiveTask(queue.QueueDefault, info.ID))
			}
			require.NoError(t, db.Save(&server).Error)
			require.NoError(t, svc.RetryProvision(t.Context(), server.ID, server.TeamID, "owner"))
			pending, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, jobs.TypeCreateOnProvider, pending[0].Type)
			var payload jobs.CreateOnProviderPayload
			require.NoError(t, json.Unmarshal(pending[0].Payload, &payload))
			require.Greater(t, payload.Attempt, server.ProvisionAttempt)
		})
	}
}

func TestRetryProvisionWaitsForLiveStage(t *testing.T) {
	for _, stage := range []string{"wait", "provision"} {
		t.Run(stage, func(t *testing.T) {
			svc, db, server := failedServerFixture(t, types.ProviderDigitalOcean)
			attachTestQueue(t, svc)
			server.Status, server.ProvisionAttempt = types.ServerStatusStarting, 42
			require.NoError(t, db.Save(&server).Error)
			var task *asynq.Task
			var err error
			if stage == "wait" {
				task, err = jobs.NewWaitForServerToConnectTask(server.ID, server.TeamID, *server.ServerProviderID, nil, nil, server.ProvisionAttempt)
			} else {
				task, err = jobs.NewProvisionServerTask(server.ID, server.TeamID, nil, nil, server.ProvisionAttempt)
			}
			require.NoError(t, err)
			queued, err := svc.Queue.EnqueueDefault(task)
			require.NoError(t, err)
			require.NoError(t, svc.RetryProvision(t.Context(), server.ID, server.TeamID, "owner"))
			pending, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, queued.ID, pending[0].ID)
		})
	}
}

func TestRetryProvisionMarksStalledUncertainCreationFailed(t *testing.T) {
	svc, db, server := failedServerFixture(t, types.ProviderDigitalOcean)
	attachTestQueue(t, svc)
	server.Status, server.CloudCreateState, server.ProvisionAttempt = types.ServerStatusStarting, models.CloudCreatePending, 7
	require.NoError(t, db.Save(&server).Error)
	err := svc.RetryProvision(t.Context(), server.ID, server.TeamID, "owner")
	require.ErrorContains(t, err, "Check the provider account")
	var stored models.Server
	require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusFailed, stored.Status)
	require.Equal(t, server.ProvisionAttempt, stored.ProvisionAttempt)
	require.NotNil(t, stored.ProvisionError)
	require.Contains(t, *stored.ProvisionError, "Check the provider account")
	queues, err := svc.Queue.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, queues)
}

func TestConcurrentPostgresRetryWaitsForFirstAttempt(t *testing.T) {
	db := serverPostgresTestDB(t)
	for _, statement := range []string{
		"CREATE TABLE servers (id TEXT PRIMARY KEY, team_id TEXT, provider TEXT, status TEXT, provision_attempt BIGINT DEFAULT 0, updated_at TIMESTAMP, provision_error TEXT, progress INT)",
		"CREATE TABLE ssh_keys (id TEXT PRIMARY KEY, created_at TIMESTAMP, updated_at TIMESTAMP, team_id TEXT, user_id TEXT, is_global BOOLEAN, description TEXT, public_key TEXT, name TEXT, fingerprint TEXT)",
		"CREATE TABLE server_ssh_keys (server_id TEXT, ssh_key_id TEXT)",
		"INSERT INTO servers (id, team_id, provider, status) VALUES ('server', 'team', 'custom_server', 'failed')",
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	svc := NewService(ServiceDeps{Dependencies: service.Dependencies{DB: db}})
	attachTestQueue(t, svc)

	firstRead, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	var unlock sync.Once
	releaseFirst := func() { unlock.Do(func() { close(release) }) }
	defer releaseFirst()
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:hold-retry-read", func(tx *gorm.DB) {
		if tx.Statement.Table == "servers" && held.CompareAndSwap(false, true) {
			close(firstRead)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}))
	firstDone := make(chan error, 1)
	go func() { firstDone <- svc.RetryProvision(ctx, "server", "team", "owner") }()
	select {
	case <-firstRead:
	case <-ctx.Done():
		t.Fatal("the first retry did not reach the server row")
	}

	secondDone := make(chan error, 1)
	backend := make(chan int, 1)
	go func() {
		secondDone <- db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
			var pid int
			if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			backend <- pid
			other := NewService(ServiceDeps{Dependencies: service.Dependencies{DB: conn, Queue: svc.Queue}})
			return other.RetryProvision(ctx, "server", "team", "owner")
		})
	}()
	var pid int
	select {
	case pid = <-backend:
	case err := <-secondDone:
		t.Fatalf("the second connection failed: %v", err)
	case <-ctx.Done():
		t.Fatal("the second retry did not start")
	}
	require.Eventually(t, func() bool {
		var waiting bool
		return db.Raw("SELECT COALESCE(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = ?", pid).Scan(&waiting).Error == nil && waiting
	}, 2*time.Second, 10*time.Millisecond)
	releaseFirst()
	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	pending, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
}

func TestRetryProvisionReportsServerReadFailure(t *testing.T) {
	svc, db, server := failedServerFixture(t, types.ProviderDigitalOcean)
	require.NoError(t, db.Exec("ALTER TABLE servers RENAME TO unavailable_servers").Error)
	err := svc.RetryProvision(t.Context(), server.ID, server.TeamID, "owner")
	require.ErrorContains(t, err, "no such table")
}
