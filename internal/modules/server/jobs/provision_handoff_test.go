package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/retry"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/tests/testutil"
)

func TestWaitForSSHRecoversFromArchivedProvisionHandoff(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db := testutil.SQLite(t, &models.Server{}, &models.InstalledService{})
	ip, provider := "192.0.2.10", "provider"
	server := models.Server{Name: "retry", Status: types.ServerStatusStarting, PublicIPv4: &ip,
		PrivateKey: "key", Provider: types.ProviderDigitalOcean, ServerProviderID: &provider}
	server.TeamID = "team"
	require.NoError(t, db.Create(&server).Error)
	logger := zerolog.Nop()
	client := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	dispatcher := taskrunner.NewFakeDispatcher()
	deps := NewJobDepsWithParams(db, repositories.NewRegistry(db), &logger, nil, dispatcher, nil, client)
	wait := WaitForServerToConnectJob{Deps: deps, Payload: WaitForServerToConnectPayload{
		ServerID: server.ID, TeamID: server.TeamID, ServerProviderID: provider,
	}}
	oldTask, err := NewProvisionServerTask(server.ID, server.TeamID, nil, nil)
	require.NoError(t, err)
	info, err := client.EnqueueDefault(oldTask)
	require.NoError(t, err)
	require.NoError(t, client.Inspector().ArchiveTask(info.Queue, info.ID))
	err = wait.Handle(ctx)
	require.ErrorContains(t, err, "archived")
	wait.Failed(ctx, err)
	require.NoError(t, db.First(&server, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusFailed, server.Status)
	require.True(t, server.Connected)
	pending, err := client.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Empty(t, pending, "a failed enqueue must preserve the live host")

	require.NoError(t, db.Model(&server).Updates(map[string]any{"status": types.ServerStatusStarting, "provision_attempt": 1}).Error)
	require.NoError(t, wait.Handle(ctx))
	wait.Failed(ctx, errors.New("late failure"))
	require.Equal(t, 1, dispatcher.ExecutionCount())
	wait.Payload.Attempt = 1
	require.NoError(t, wait.Handle(ctx))
	require.NoError(t, wait.Handle(ctx))
	pending, err = client.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, TypeProvisionServer, pending[0].Type)
	var next ProvisionServerPayload
	require.NoError(t, json.Unmarshal(pending[0].Payload, &next))
	require.Equal(t, int64(1), next.Attempt)

	wait.Failed(ctx, errProvisionSSHUnavailable)
	wait.Failed(ctx, errors.New("late failure before the successor starts"))
	require.NoError(t, db.First(&server, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusStarting, server.Status)
	require.True(t, server.Connected)

	stale := ProvisionServerJob{Deps: deps, Payload: ProvisionServerPayload{ServerID: server.ID, TeamID: server.TeamID}}
	require.NoError(t, stale.Handle(ctx))
	stale.Failed(ctx, errors.New("stale delivery"))
	active := ProvisionServerJob{Deps: deps, Payload: next}
	require.NoError(t, active.claim(db))
	duplicate := ProvisionServerJob{Deps: deps, Payload: next}
	require.NoError(t, duplicate.Handle(ctx))
	wait.Failed(ctx, errors.New("lost enqueue acknowledgement"))
	require.NoError(t, db.First(&server, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusProvisioning, server.Status)
	require.True(t, server.Connected)
}

func sshRetryFixture(t *testing.T, attempt int64) (*WaitForServerToConnectJob, *taskrunner.FakeDispatcher) {
	t.Helper()
	f := cloudRecoveryTest(t, models.CloudCreateCreated, nil)
	require.NoError(t, f.db.Model(&models.Server{}).Where("id = ?", "server-a").Updates(map[string]any{
		"status": types.ServerStatusStarting, "provision_attempt": attempt, "private_key": "test-key",
		"public_ipv4": "192.0.2.12", "connected": false,
	}).Error)
	dispatcher := taskrunner.NewFakeDispatcher()
	deps := NewJobDepsWithParams(f.db, f.job.Deps.Repos, f.job.Deps.Logger, nil, dispatcher, nil, f.client)
	config := retry.ServerConnectionRetry
	t.Cleanup(func() { retry.ServerConnectionRetry = config })
	retry.ServerConnectionRetry = retry.Config{MaxAttempts: 2, Initial: time.Microsecond}
	return &WaitForServerToConnectJob{Deps: deps, Payload: WaitForServerToConnectPayload{
		ServerID: "server-a", TeamID: "team-a", ServerProviderID: "provider-a", Attempt: attempt,
	}}, dispatcher
}

func TestSSHFailureCleansOnlyTheOriginalAttempt(t *testing.T) {
	for _, attempt := range []int64{0, 1} {
		t.Run(fmt.Sprint(attempt), func(t *testing.T) {
			wait, dispatcher := sshRetryFixture(t, attempt)
			dispatcher.SetDefaultFailure(1, "unreachable")
			err := wait.Handle(t.Context())
			require.ErrorIs(t, err, errProvisionSSHUnavailable)
			wait.Failed(t.Context(), err)
			var server models.Server
			require.NoError(t, wait.Deps.DB.First(&server, "id = ?", wait.Payload.ServerID).Error)
			require.Equal(t, types.ServerStatusFailed, server.Status)
			require.False(t, server.Connected)
			info, inspectErr := wait.Deps.Queue.Inspector().GetTaskInfo(queue.QueueDefault, "cleanup_provisioning:"+server.ID)
			if attempt == 0 {
				require.NoError(t, inspectErr)
				require.Equal(t, TypeCleanupFailedProvisioning, info.Type)
			} else {
				require.True(t, errors.Is(inspectErr, asynq.ErrTaskNotFound) || errors.Is(inspectErr, asynq.ErrQueueNotFound))
			}
			require.Equal(t, 2, dispatcher.ExecutionCount())
		})
	}
}

func TestWaitForSSHStopsWhenTheAttemptChanges(t *testing.T) {
	for _, afterRead := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(afterRead), func(t *testing.T) {
			wait, dispatcher := sshRetryFixture(t, 1)
			reads := 0
			require.NoError(t, wait.Deps.DB.Callback().Query().After("gorm:query").Register("advance_attempt", func(tx *gorm.DB) {
				if tx.Statement.Table != "servers" {
					return
				}
				reads++
				if reads == afterRead {
					require.NoError(t, wait.Deps.DB.Exec("UPDATE servers SET provision_attempt = 2 WHERE id = ?", wait.Payload.ServerID).Error)
				}
			}))
			require.NoError(t, wait.Handle(t.Context()))
			if afterRead <= 2 {
				require.Zero(t, dispatcher.ExecutionCount())
			}
			var server models.Server
			require.NoError(t, wait.Deps.DB.First(&server, "id = ?", wait.Payload.ServerID).Error)
			require.False(t, server.Connected)
			require.Equal(t, int64(2), server.ProvisionAttempt)
			require.Equal(t, types.ServerStatusStarting, server.Status)
		})
	}
}

func TestSSHCheckInfrastructureFailurePreservesTheHost(t *testing.T) {
	for _, failure := range []string{"first read", "no address", "record connectivity", "record failure", "lock unavailable", "check successor"} {
		t.Run(failure, func(t *testing.T) {
			wait, dispatcher := sshRetryFixture(t, 0)
			ctx := t.Context()
			switch failure {
			case "first read":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "no address":
				require.NoError(t, wait.Deps.DB.Exec("UPDATE servers SET public_ipv4 = NULL").Error)
			case "record connectivity":
				require.NoError(t, wait.Deps.DB.Exec("CREATE TRIGGER reject_connect BEFORE UPDATE OF connected ON servers BEGIN SELECT RAISE(FAIL, 'write failed'); END").Error)
			case "lock unavailable":
				require.NoError(t, wait.Deps.DB.Exec("ALTER TABLE servers RENAME TO unavailable").Error)
			case "record failure":
				dispatcher.SetDefaultFailure(1, "unreachable")
				require.NoError(t, wait.Deps.DB.Exec("CREATE TRIGGER reject_failure BEFORE UPDATE OF status ON servers BEGIN SELECT RAISE(FAIL, 'write failed'); END").Error)
			case "check successor":
				dispatcher.SetDefaultFailure(1, "unreachable")
				require.NoError(t, wait.Deps.Queue.Close())
			}
			err := wait.Handle(ctx)
			require.Error(t, err)
			wait.Failed(ctx, err)
			if failure == "lock unavailable" {
				require.NoError(t, wait.Deps.DB.Exec("ALTER TABLE unavailable RENAME TO servers").Error)
			}
			var server models.Server
			require.NoError(t, wait.Deps.DB.First(&server, "id = ?", wait.Payload.ServerID).Error)
			if failure == "record failure" || failure == "lock unavailable" {
				require.Equal(t, types.ServerStatusStarting, server.Status)
			} else {
				require.Equal(t, types.ServerStatusFailed, server.Status)
			}
			require.False(t, server.Connected)
			if failure != "check successor" {
				queues, err := wait.Deps.Queue.Inspector().Queues()
				require.NoError(t, err)
				require.Empty(t, queues)
			}
		})
	}
}

func TestProvisioningQueueFailuresRemainRecoverable(t *testing.T) {
	wait, _ := sshRetryFixture(t, 1)
	ctx := t.Context()
	wantErr := errors.New("cannot serialize task")
	build := func() (*asynq.Task, error) { return nil, wantErr }
	require.ErrorIs(t, dispatchProvisioningTask(ctx, wait.Deps.Queue, "unbuilt", build), wantErr)
	build = func() (*asynq.Task, error) { return NewProvisionServerTask("a", "t", nil, nil, 1) }
	require.NoError(t, dispatchProvisioningTask(ctx, wait.Deps.Queue, "provision:a:1", build))
	require.ErrorIs(t, dispatchProvisioningTask(ctx, wait.Deps.Queue, "missing", build), asynq.ErrTaskNotFound)
	live, err := ProvisionAttemptHasWork(nil, "a", 1)
	require.Error(t, err)
	require.False(t, live)
	require.NoError(t, wait.Deps.Queue.Close())
	live, err = ProvisionAttemptHasWork(wait.Deps.Queue.Inspector(), "a", 1)
	require.Error(t, err)
	require.False(t, live)
}
