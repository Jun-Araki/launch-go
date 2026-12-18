package jobs

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/config"
	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/broadcast"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

// failedEventCounter counts failure events from the worker's goroutine. The
// shared recording broadcaster is not safe to read while another goroutine
// writes to it.
type failedEventCounter struct {
	broadcast.NopBroadcaster
	failed atomic.Int32
}

func (c *failedEventCounter) BroadcastToTeam(_ string, event string, _ any) {
	if event == "docker.application.failed" {
		c.failed.Add(1)
	}
}

// The other deadline tests call Handle directly. This one goes through a real
// asynq worker, so the deadline is the one asynq itself enforces: asynq stops
// waiting for the handler when it passes, and the handler is left to finish on
// its own with a cancelled context. The deploy must still end on "failed".
//
// The task is queued the way the service queues it, with the timeout cut from
// 35 minutes to one second so the build is still running when it fires.
func TestDeployJobOnARealWorkerRecordsFailureWhenAsynqDeadlineFires(t *testing.T) {
	fixture := newDeployHandleFixture(t, "application")
	app := &dockermodels.Application{
		BaseModel:    basemodels.BaseModel{ID: handleWorkloadID},
		ProjectID:    handleProjectID,
		Name:         "api",
		SourceType:   dockertypes.SourceTypeImage,
		SourceConfig: dbtype.JSONMap{"image": "nginx:1.27"},
		Status:       dockertypes.ApplicationStatusRunning,
	}
	app.TeamID = handleTeamID
	app.ServerID = handleServerID
	require.NoError(t, fixture.db.Create(app).Error)

	redis := miniredis.RunT(t)
	queueClient := queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { _ = queueClient.Close() })
	fixture.deps.Queue = queueClient
	events := &failedEventCounter{}
	fixture.deps.Broadcaster = events
	fixture.deps.TaskRunnerDeps.Broadcaster = events

	previousDeps := deps
	deps = fixture.deps
	t.Cleanup(func() { deps = previousDeps })

	mux := asynq.NewServeMux()
	pkgjobs.RegisterTyped(mux, TypeDeployApplication, NewDeployApplicationJob)
	server := asynq.NewServer(
		asynq.RedisClientOpt{Addr: redis.Addr()},
		asynq.Config{
			Concurrency:     1,
			Queues:          map[string]int{queue.QueueDefault: 1},
			LogLevel:        asynq.FatalLevel,
			ShutdownTimeout: time.Second,
		},
	)
	require.NoError(t, server.Start(mux))
	t.Cleanup(server.Shutdown)

	task, err := NewDeployApplicationTask(handleWorkloadID, handleDeploymentID, handleServerID, handleTeamID)
	require.NoError(t, err)
	info, err := queueClient.EnqueueDefault(task, asynq.Timeout(time.Second))
	require.NoError(t, err)
	require.Equal(t, time.Second, info.Timeout)

	// The failure event is the last thing the job does, so waiting for it
	// also means every write below has been made.
	require.Eventually(t, func() bool { return events.failed.Load() > 0 },
		15*time.Second, 50*time.Millisecond, "the job must report the failure after asynq's deadline")

	require.True(t, fixture.dispatcher.reached.Load(), "the build must have started")
	var stored dockermodels.Application
	require.NoError(t, fixture.db.First(&stored, "id = ?", handleWorkloadID).Error)
	require.Equal(t, dockertypes.ApplicationStatusFailed, stored.Status)
	var deployment dockermodels.Deployment
	require.NoError(t, fixture.db.First(&deployment, "id = ?", handleDeploymentID).Error)
	require.Equal(t, dockertypes.DeploymentStatusFailed, deployment.Status)
	require.NotNil(t, deployment.Error)
	require.Contains(t, *deployment.Error, deployDeadlineMessage)
	require.EqualValues(t, 1, events.failed.Load())
}
