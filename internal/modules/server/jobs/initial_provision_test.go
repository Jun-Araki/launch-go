package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

func TestInitialProvisionReplacesArchivedDeliveryBeforeWorkerClaim(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
	server := f.server(t)
	require.NoError(t, f.db.Model(server).Update("initial_provision_pending", true).Error)
	create, err := NewCreateOnProviderTask(server.ID, server.TeamID, *server.ServerProviderID, &server.UserID, nil)
	require.NoError(t, err)
	delivery, err := f.client.EnqueueDefault(create)
	require.NoError(t, err)
	inspector := f.client.Inspector()
	require.NoError(t, inspector.ArchiveTask(queue.QueueDefault, delivery.ID))

	require.NoError(t, ReconcileInitialProvisioning(t.Context(), f.db, f.client))
	require.NoError(t, ReconcileInitialProvisioning(t.Context(), f.db, f.client))
	current := f.server(t)
	require.Positive(t, current.ProvisionAttempt)
	require.True(t, current.InitialProvisionPending)
	pending, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NotEqual(t, delivery.ID, pending[0].ID)
	require.NoError(t, f.job.Handle(t.Context()), "a late copy of the original job must stop before the provider call")
	require.Zero(t, f.creates)
	var payload CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(pending[0].Payload, &payload))
	worker := CreateOnProviderJob{Deps: f.job.Deps, Payload: payload}
	require.NoError(t, worker.Handle(t.Context()))
	require.NoError(t, worker.Handle(t.Context()))
	require.Equal(t, 1, f.creates)
	require.Equal(t, "35", f.server(t).ProviderData["provider_server_id"])
	require.False(t, f.server(t).InitialProvisionPending)
}

func TestInitialProvisionScanVisitsEveryBatchAndSkipsLegacyServers(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
	for i := range 100 {
		row := models.Server{Name: "Missing account", Provider: types.ProviderLinode, Status: types.ServerStatusNew,
			CloudCreateState: models.CloudCreateReady, InitialProvisionPending: true}
		row.ID = fmt.Sprintf("pending-%03d", i)
		require.NoError(t, f.db.Create(&row).Error)
	}
	server := f.server(t)
	require.NoError(t, f.db.Model(server).Update("initial_provision_pending", true).Error)
	require.NoError(t, f.db.Exec("INSERT INTO servers (id, team_id, user_id, name, provider, server_provider_id, status, cloud_create_state, launch_token) SELECT 'legacy', team_id, user_id, name, provider, server_provider_id, status, cloud_create_state, 'legacy' FROM servers WHERE id = ?", server.ID).Error)
	require.NoError(t, f.db.Exec("CREATE TRIGGER reject_one BEFORE UPDATE OF status ON servers WHEN OLD.id = 'pending-001' BEGIN SELECT RAISE(FAIL, 'cannot update this row'); END").Error)
	require.ErrorContains(t, ReconcileInitialProvisioning(t.Context(), f.db, f.client), "pending-001")
	var count int64
	require.NoError(t, f.db.Model(&models.Server{}).Where("status = ? AND initial_provision_pending = FALSE", types.ServerStatusFailed).Count(&count).Error)
	require.EqualValues(t, 99, count)
	pending, err := f.client.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Contains(t, string(pending[0].Payload), server.ID)
}

func TestInitialProvisionStopsAutomaticDispatchBeforeCallingProvider(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
	require.NoError(t, f.db.Model(f.server(t)).Update("initial_provision_pending", true).Error)
	f.createStatus = 0
	f.duringCreate = func() {
		current := f.server(t)
		require.False(t, current.InitialProvisionPending)
		require.Equal(t, models.CloudCreatePending, current.CloudCreateState)
		require.NoError(t, ReconcileInitialProvisioning(t.Context(), f.db, f.client))
	}
	err := f.job.Handle(t.Context())
	require.ErrorIs(t, err, errCloudCreateUnconfirmed)
	f.job.Failed(t.Context(), err)
	require.NoError(t, ReconcileInitialProvisioning(t.Context(), f.db, f.client))
	require.NoError(t, f.job.Handle(t.Context()))
	require.Equal(t, 1, f.creates)
	current := f.server(t)
	require.False(t, current.InitialProvisionPending)
	require.Equal(t, models.CloudCreatePending, current.CloudCreateState)
	require.Equal(t, types.ServerStatusFailed, current.Status)
	queues, err := f.client.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, queues)
}

func TestInitialDispatchFailureKeepsAnUnclaimedRequest(t *testing.T) {
	for _, issue := range []string{"queue unavailable", "missing row", "read canceled", "keys unavailable", "attempt update failed", "delivery grouped"} {
		t.Run(issue, func(t *testing.T) {
			f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
			server := f.server(t)
			require.NoError(t, f.db.Model(server).Update("initial_provision_pending", true).Error)
			ctx := t.Context()
			id, client := server.ID, f.client
			switch issue {
			case "queue unavailable":
				client = nil
			case "missing row":
				id = "unknown"
			case "read canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			case "keys unavailable":
				require.NoError(t, f.db.Exec("ALTER TABLE server_ssh_keys RENAME TO unavailable").Error)
			case "attempt update failed", "delivery grouped":
				task, err := NewCreateOnProviderTask(id, server.TeamID, *server.ServerProviderID, nil, nil)
				require.NoError(t, err)
				if issue == "delivery grouped" {
					_, err := client.EnqueueContext(ctx, task, asynq.Group("cloud"))
					require.NoError(t, err)
				} else {
					info, err := client.EnqueueDefault(task)
					require.NoError(t, err)
					require.NoError(t, client.Inspector().ArchiveTask(info.Queue, info.ID))
					require.NoError(t, f.db.Exec("CREATE TRIGGER reject_generation BEFORE UPDATE OF provision_attempt ON servers BEGIN SELECT RAISE(FAIL, 'cannot advance attempt'); END").Error)
				}
			}
			err := DispatchInitialProvision(ctx, f.db, client, id)
			if issue == "missing row" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.False(t, errors.Is(err, errProvisionDeliveryEnded))
			}
			require.True(t, f.server(t).InitialProvisionPending)
			require.Zero(t, f.server(t).ProvisionAttempt)
			require.Zero(t, f.creates)
		})
	}
}

func TestInitialProvisioningStopsWhenScanIsCanceled(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
	require.NoError(t, f.db.Model(f.server(t)).Update("initial_provision_pending", true).Error)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, f.db.Callback().Query().After("gorm:query").Register("stop_after_batch", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]models.Server); ok {
			cancel()
		}
	}))
	require.ErrorIs(t, ReconcileInitialProvisioning(ctx, f.db, f.client), context.Canceled)
	queues, err := f.client.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, queues)
}

func TestReconcileRecoversIfReplacementEnqueueOrRedisEntryIsLost(t *testing.T) {
	f := cloudRecoveryTest(t, models.CloudCreateReady, nil)
	server := f.server(t)
	require.NoError(t, f.db.Model(server).Update("initial_provision_pending", true).Error)
	redis := miniredis.RunT(t)
	client := queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx := t.Context()
	require.NoError(t, DispatchInitialProvision(ctx, f.db, client, server.ID))
	inspector := client.Inspector()
	original, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, original, 1)
	require.NoError(t, inspector.ArchiveTask(queue.QueueDefault, original[0].ID))
	require.NoError(t, f.db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("interrupt_replacement_enqueue", func(tx *gorm.DB) {
		if tx.Statement.Table == "servers" {
			redis.SetError("ERR queue became unavailable")
		}
	}))
	require.ErrorContains(t, ReconcileInitialProvisioning(ctx, f.db, client), "queue became unavailable")
	redis.SetError("")
	current := f.server(t)
	require.EqualValues(t, 1, current.ProvisionAttempt)
	require.True(t, current.InitialProvisionPending)
	require.NoError(t, ReconcileInitialProvisioning(ctx, f.db, client))
	replacement, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, replacement, 1)
	require.NotEqual(t, original[0].ID, replacement[0].ID)
	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, replacement[0].ID))
	require.NoError(t, ReconcileInitialProvisioning(ctx, f.db, client))
	restored, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, restored, 1)
	require.Equal(t, replacement[0].ID, restored[0].ID)
	require.Equal(t, replacement[0].Payload, restored[0].Payload)
	require.Equal(t, current.ProvisionAttempt, f.server(t).ProvisionAttempt)
	require.Zero(t, f.creates)
}
