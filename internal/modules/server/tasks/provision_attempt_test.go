package tasks

import (
	"context"
	"testing"

	"github.com/hibiken/asynq"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/markers"
)

func TestRecoveredProvisionTaskCannotFinishOrUpdateANewerAttempt(t *testing.T) {
	RegisterTaskCallbacks()
	fresh := testConfig()
	fresh.ProvisionAttempt = 1
	docker := dockerConfig()
	docker.ProvisionAttempt = 1
	for _, original := range []taskrunner.CallbackPayload{ProvisionFreshServer(fresh), ProvisionDockerServer(docker)} {
		t.Run(original.TypeName(), func(t *testing.T) {
			db := provisionCallbackDB(t)
			seedProvisioningServer(t, db)
			require.NoError(t, db.Model(&models.Server{}).Where("id = ?", "server-123").Update("provision_attempt", 2).Error)
			events := &recoveryBroadcaster{}
			instance, err := taskrunner.MarshalInstance(original)
			require.NoError(t, err)
			handler, err := taskrunner.ReconstructFromInstance(instance)
			require.NoError(t, err)
			callback := provisionCallbackContext(t, db, events)
			require.NoError(t, handler.OnFailure(t.Context(), callback, "task-1", 1))
			require.NoError(t, handler.OnExpired(t.Context(), callback, "task-1"))
			require.NoError(t, handler.OnSuccess(t.Context(), callback, "task-1"))

			server := storedServer(t, db)
			server.TeamID = "team-123"
			task := models.Task{Type: original.TypeName(), Server: &server, Instance: dbtype.EncryptedString(instance)}
			task.ServerID = server.ID
			monitor := newRecoverer(t, db, events).markerHandlerForTask(&task)
			require.NotNil(t, monitor)
			require.NoError(t, monitor.OnMarker(t.Context(), "task-1", &markers.Marker{Type: markers.Progress, Value: "95"}))
			server = storedServer(t, db)
			require.Equal(t, types.ServerStatusProvisioning, server.Status)
			require.Zero(t, server.Progress)
			require.Empty(t, events.events)
		})
	}
}

func TestCurrentProvisionAttemptCanRecordTimeoutAfterContextCancellation(t *testing.T) {
	db := provisionCallbackDB(t)
	seedProvisioningServer(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, ProvisionFreshServer(testConfig()).OnExpired(ctx, provisionCallbackContext(t, db, &recoveryBroadcaster{}), "task-1"))
	require.Equal(t, types.ServerStatusFailed, storedServer(t, db).Status)
}

func TestRecoveredProvisionTaskWithUnreadableAttemptCannotUpdateProgress(t *testing.T) {
	task := recoveryTask(&models.Server{})
	task.Type = ProvisionFreshServerTaskType
	recoverer := newRecoverer(t, recoveryDB(t), &recoveryBroadcaster{})
	for _, instance := range []string{"invalid", `{"payload":"invalid"}`} {
		task.Instance = dbtype.EncryptedString(instance)
		require.Nil(t, recoverer.markerHandlerForTask(task))
	}
}

func TestRecoveredProvisionTaskBelongsToOriginalServerAndTeam(t *testing.T) {
	original := ProvisionFreshServer(testConfig())
	instance, err := taskrunner.MarshalInstance(original)
	require.NoError(t, err)
	server := models.Server{}
	server.ID, server.TeamID = original.callback.ServerID, original.callback.TeamID
	task := recoveryTask(&server)
	task.Type, task.Instance = original.TypeName(), dbtype.EncryptedString(instance)
	recoverer := newRecoverer(t, recoveryDB(t), &recoveryBroadcaster{})
	require.NotNil(t, recoverer.markerHandlerForTask(task))
	task.ServerID = "another-server"
	require.Nil(t, recoverer.markerHandlerForTask(task))
	task.ServerID, server.TeamID = server.ID, "another-team"
	require.Nil(t, recoverer.markerHandlerForTask(task))
}

type provisionCleanupQueue []string

func (q *provisionCleanupQueue) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	*q = append(*q, task.Type())
	return &asynq.TaskInfo{}, nil
}

func TestProvisionCleanupIsOnlyQueuedForTheFirstAttempt(t *testing.T) {
	for _, tt := range []struct {
		name     string
		attempt  int64
		wantJobs []string
	}{
		{"initial", 0, []string{"server:cleanup_failed_provisioning"}},
		{"resumed", 1, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fresh, docker := testConfig(), dockerConfig()
			fresh.ProvisionAttempt, docker.ProvisionAttempt = tt.attempt, tt.attempt
			for name, task := range map[string]taskrunner.CallbackHandler{"fresh": ProvisionFreshServer(fresh), "docker": ProvisionDockerServer(docker)} {
				t.Run(name, func(t *testing.T) {
					db := provisionCallbackDB(t)
					seedProvisioningServer(t, db)
					require.NoError(t, db.Model(&models.Server{}).Where("id = ?", "server-123").Update("provision_attempt", tt.attempt).Error)
					var queue provisionCleanupQueue
					callback := provisionCallbackContext(t, db, &recoveryBroadcaster{})
					callback.Queue = &queue
					require.NoError(t, task.OnExpired(t.Context(), callback, "task"))
					require.Equal(t, types.ServerStatusFailed, storedServer(t, db).Status)
					require.Equal(t, tt.wantJobs, []string(queue))
				})
			}
		})
	}
}
