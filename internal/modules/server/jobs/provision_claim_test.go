package jobs

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/tasks"
	servertemplates "github.com/kkz6/launch-go/internal/modules/server/tasks/templates"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/broadcast"
	"github.com/kkz6/launch-go/internal/pkg/signedurl"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/templates"
	"github.com/kkz6/launch-go/tests/testutil"
)

func provisionClaimFixture(t *testing.T) (ProvisionServerJob, *taskrunner.FakeDispatcher) {
	t.Helper()
	if !templates.Has("server", "provision/configure_firewall.sh") {
		require.NoError(t, templates.Register("server", servertemplates.FS, nil))
	}
	signer := signedurl.GetDefaultSigner()
	signedurl.SetDefaultSigner(signedurl.NewSigner("test-key"))
	t.Cleanup(func() { signedurl.SetDefaultSigner(signer) })
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db := testutil.SQLite(t, &models.Server{}, &models.InstalledService{}, &models.Task{})
	logger := zerolog.Nop()
	server := models.Server{Name: "web", Status: types.ServerStatusStarting, ProvisionAttempt: 2}
	server.TeamID = "team"
	require.NoError(t, db.Create(&server).Error)
	dispatcher := taskrunner.NewFakeDispatcher()
	client := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return ProvisionServerJob{Deps: NewJobDepsWithParams(db, nil, &logger, nil, dispatcher, nil, client),
		Payload: ProvisionServerPayload{ServerID: server.ID, TeamID: server.TeamID, Attempt: 2}}, dispatcher
}

func TestProvisionRunnerOnlyClaimsItsOwnStartingAttempt(t *testing.T) {
	job, dispatcher := provisionClaimFixture(t)
	job.Payload.Attempt--
	require.NoError(t, job.Handle(t.Context()))
	job.Failed(t.Context(), errors.New("late failure"))
	job.Payload.Attempt++
	job.Payload.TeamID = "other-team"
	require.NoError(t, job.Handle(t.Context()))
	job.Payload.TeamID = "team"
	err := job.Handle(t.Context())
	require.ErrorContains(t, err, "no public IP")
	require.True(t, job.claimed)
	redelivery := ProvisionServerJob{Deps: job.Deps, Payload: job.Payload}
	require.NoError(t, redelivery.Handle(t.Context()))
	redelivery.Failed(t.Context(), errors.New("duplicate delivery"))
	job.Failed(t.Context(), err)
	var server models.Server
	require.NoError(t, job.Deps.DB.First(&server, "id = ?", job.Payload.ServerID).Error)
	require.Equal(t, types.ServerStatusFailed, server.Status)
	require.Zero(t, dispatcher.ExecutionCount())
}

func TestProvisionRunnerRollsBackClaimWhenTaskCannotBeRecorded(t *testing.T) {
	for _, phase := range []string{"server update", "task insert"} {
		t.Run(phase, func(t *testing.T) {
			job, dispatcher := provisionClaimFixture(t)
			db := job.Deps.DB
			target := "UPDATE OF status ON servers"
			if phase == "task insert" {
				target = "INSERT ON tasks"
			}
			require.NoError(t, db.Exec("CREATE TRIGGER reject_claim BEFORE "+target+" BEGIN SELECT RAISE(ABORT, 'write failed'); END").Error)
			require.ErrorContains(t, job.Handle(t.Context()), "write failed")
			require.False(t, job.claimed)
			var server models.Server
			require.NoError(t, db.First(&server, "id = ?", job.Payload.ServerID).Error)
			require.Equal(t, types.ServerStatusStarting, server.Status)
			var n int64
			require.NoError(t, db.Model(&models.Task{}).Count(&n).Error)
			require.Zero(t, n)
			require.Zero(t, dispatcher.ExecutionCount())
			if phase == "server update" {
				job.Failed(t.Context(), errors.New("claim failed"))
			}
			require.NoError(t, db.Exec("DROP TRIGGER reject_claim").Error)
			require.ErrorContains(t, job.Handle(t.Context()), "no public IP")
			require.True(t, job.claimed)
			require.NoError(t, db.Migrator().DropTable(&models.Server{}))
			require.Error(t, job.Handle(t.Context()))
		})
	}
}

type stopBeforeProvisionSSH struct{ broadcast.NopBroadcaster }

func (stopBeforeProvisionSSH) BroadcastToTeam(_ string, event string, _ any) {
	if event == "task.created" {
		panic("worker stopped before SSH")
	}
}

func TestProvisionTaskCanBeRecoveredBeforeSSHLaunch(t *testing.T) {
	job, dispatcher := provisionClaimFixture(t)
	tasks.RegisterTaskCallbacks()
	job.Deps.TaskRunnerDeps.Broadcaster = stopBeforeProvisionSSH{}
	require.PanicsWithValue(t, "worker stopped before SSH", func() { _ = job.Handle(t.Context()) })
	var task models.Task
	db := job.Deps.DB
	require.NoError(t, db.First(&task, "server_id = ?", job.Payload.ServerID).Error)
	require.Equal(t, string(types.TaskStatusRunning), task.Status)
	var server models.Server
	require.NoError(t, db.First(&server, "id = ?", job.Payload.ServerID).Error)
	require.Equal(t, types.ServerStatusProvisioning, server.Status)
	require.NoError(t, job.Handle(t.Context()))
	require.Zero(t, dispatcher.ExecutionCount())

	recoverer := tasks.NewTaskRecoverer(db, job.Deps.Logger, nil, job.Deps.Queue, nil, nil)
	require.NoError(t, recoverer.RecoverOrphanedTasks(t.Context()))
	require.NoError(t, db.First(&task, "id = ?", task.ID).Error)
	require.Equal(t, string(types.TaskStatusFailed), task.Status)
	require.NoError(t, db.First(&server, "id = ?", job.Payload.ServerID).Error)
	require.Equal(t, types.ServerStatusFailed, server.Status)
}

func TestProvisionDeliveriesThatReadStartingLaunchOneSSHScript(t *testing.T) {
	job, dispatcher := provisionClaimFixture(t)
	db := job.Deps.DB
	require.NoError(t, db.Model(&models.Server{}).Where("id = ?", job.Payload.ServerID).
		Updates(map[string]any{"public_ipv4": "192.0.2.19", "private_key": "fixture"}).Error)
	duplicate := ProvisionServerJob{Deps: job.Deps, Payload: job.Payload}
	require.NoError(t, job.loadServer(t.Context()))
	require.NoError(t, duplicate.loadServer(t.Context()))
	require.NotNil(t, job.server)
	require.NotNil(t, duplicate.server)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, delivery := range []*ProvisionServerJob{&job, &duplicate} {
		workers.Go(func() {
			<-start
			results <- delivery.start(t.Context())
		})
	}
	close(start)
	workers.Wait()
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	require.Eventually(t, func() bool {
		var task models.Task
		return db.First(&task, "server_id = ?", job.Payload.ServerID).Error == nil && task.Status == string(types.TaskStatusFinished)
	}, 2*time.Second, time.Millisecond)
	var count int64
	require.NoError(t, db.Model(&models.Task{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.Equal(t, 1, dispatcher.ExecutionCount())
}

func TestProvisionRunnerReportsFailureBeforeSSHLaunch(t *testing.T) {
	job, _ := provisionClaimFixture(t)
	events := &deleteBroadcast{}
	job.Deps.Broadcaster = events
	job.Deps.TaskRunnerDeps.Dispatcher = nil
	err := job.Handle(t.Context())
	require.ErrorContains(t, err, "no dispatcher")
	job.Failed(t.Context(), err)
	require.Equal(t, []string{"server.provision_failed"}, events.events)
	var server models.Server
	require.NoError(t, job.Deps.DB.First(&server, "id = ?", job.Payload.ServerID).Error)
	require.Equal(t, types.ServerStatusFailed, server.Status)
}
