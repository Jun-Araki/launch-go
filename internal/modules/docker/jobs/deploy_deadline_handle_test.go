package jobs

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/database/serializers"
	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockerrepos "github.com/kkz6/launch-go/internal/modules/docker/repositories"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	serverrepos "github.com/kkz6/launch-go/internal/modules/server/repositories"
	servertasks "github.com/kkz6/launch-go/internal/modules/server/tasks"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// deadlineBoundDispatcher stands in for a build that is still running when the
// job's deadline arrives: it holds the task until the context is cancelled and
// then returns the context's error, as an SSH session bound to that context does.
type deadlineBoundDispatcher struct {
	reached atomic.Bool
}

func (d *deadlineBoundDispatcher) Run(ctx context.Context, _ *taskrunner.PendingTask) (*taskrunner.TaskResult, error) {
	d.reached.Store(true)
	<-ctx.Done()
	return nil, ctx.Err()
}

type deployHandleFixture struct {
	db         *gorm.DB
	deps       *JobDeps
	recorder   *dockerBackupRecordingBroadcaster
	dispatcher *deadlineBoundDispatcher
}

const (
	handleTeamID       = "team00000000000000000000001"
	handleServerID     = "server000000000000000000001"
	handleProjectID    = "project00000000000000000001"
	handleWorkloadID   = "workload0000000000000000001"
	handleDeploymentID = "deployment00000000000000001"
)

func newDeployHandleFixture(t *testing.T, targetType string) deployHandleFixture {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))

	db, err := gorm.Open(
		sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"),
		&gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
			Logger:                                   logger.Default.LogMode(logger.Silent),
		},
	)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&servermodels.Server{},
		&servermodels.InstalledService{},
		&servermodels.Task{},
		&dockermodels.Project{},
		&dockermodels.Application{},
		&dockermodels.Compose{},
		&dockermodels.Deployment{},
	))

	ip := "192.0.2.10"
	server := &servermodels.Server{
		BaseModel:  basemodels.BaseModel{ID: handleServerID},
		Name:       "docker-host",
		PublicIPv4: &ip,
		PrivateKey: dbtype.EncryptedString("test-private-key"),
	}
	server.TeamID = handleTeamID
	server.UserID = "user00000000000000000000001"
	require.NoError(t, db.Create(server).Error)

	project := &dockermodels.Project{BaseModel: basemodels.BaseModel{ID: handleProjectID}, Name: "production"}
	project.TeamID = handleTeamID
	project.ServerID = handleServerID
	require.NoError(t, db.Create(project).Error)

	deployment := &dockermodels.Deployment{
		BaseModel:  basemodels.BaseModel{ID: handleDeploymentID},
		TargetType: targetType,
		TargetID:   handleWorkloadID,
		Status:     dockertypes.DeploymentStatusPending,
	}
	deployment.TeamID = handleTeamID
	deployment.ServerID = handleServerID
	require.NoError(t, db.Create(deployment).Error)

	nopLogger := zerolog.Nop()
	recorder := &dockerBackupRecordingBroadcaster{}
	dispatcher := &deadlineBoundDispatcher{}
	return deployHandleFixture{
		db:         db,
		recorder:   recorder,
		dispatcher: dispatcher,
		deps: &JobDeps{
			Deps: &pkgjobs.Deps{
				DB:          db,
				Logger:      &nopLogger,
				Broadcaster: recorder,
				Dispatcher:  dispatcher,
			},
			Repos:       dockerrepos.NewRegistry(db),
			ServerRepos: serverrepos.NewRegistry(db),
			TaskRunnerDeps: &servertasks.TaskRunnerDeps{
				DB:          db,
				Dispatcher:  dispatcher,
				Logger:      &nopLogger,
				Broadcaster: recorder,
			},
		},
	}
}

func (f deployHandleFixture) eventCount(event string) int {
	count := 0
	for _, call := range f.recorder.calls {
		if call.event == event {
			count++
		}
	}
	return count
}

func (f deployHandleFixture) requireDeploymentFailedByDeadline(t *testing.T) {
	t.Helper()
	var deployment dockermodels.Deployment
	require.NoError(t, f.db.First(&deployment, "id = ?", handleDeploymentID).Error)
	require.Equal(t, dockertypes.DeploymentStatusFailed, deployment.Status)
	require.NotNil(t, deployment.FinishedAt)
	require.NotNil(t, deployment.Error)
	require.Contains(t, *deployment.Error, context.DeadlineExceeded.Error())
}

func shortJobDeadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

// The whole job, with a build still running when the job's deadline arrives.
// The workload must end on "failed": left on "building" it refuses every
// further deploy.
func TestDeployApplicationJobLeavesBuildingWhenDeadlineStopsTheBuild(t *testing.T) {
	newApp := func(t *testing.T, fixture deployHandleFixture) {
		t.Helper()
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
	}
	requireAppFailed := func(t *testing.T, fixture deployHandleFixture) {
		t.Helper()
		require.True(t, fixture.dispatcher.reached.Load(), "the build must have started")
		var app dockermodels.Application
		require.NoError(t, fixture.db.First(&app, "id = ?", handleWorkloadID).Error)
		require.Equal(t, dockertypes.ApplicationStatusFailed, app.Status)
		require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
	}

	t.Run("deploy", func(t *testing.T) {
		fixture := newDeployHandleFixture(t, "application")
		newApp(t, fixture)
		job := &DeployApplicationJob{Deps: fixture.deps, Payload: DeployApplicationPayload{
			ApplicationID: handleWorkloadID, DeploymentID: handleDeploymentID,
			ServerID: handleServerID, TeamID: handleTeamID,
		}}

		require.NoError(t, job.Handle(shortJobDeadline(t)))
		requireAppFailed(t, fixture)
		fixture.requireDeploymentFailedByDeadline(t)
	})

	t.Run("restart", func(t *testing.T) {
		fixture := newDeployHandleFixture(t, "application")
		newApp(t, fixture)
		job := &DeployApplicationJob{Deps: fixture.deps, Payload: DeployApplicationPayload{
			ApplicationID: handleWorkloadID, ServerID: handleServerID, TeamID: handleTeamID,
			Recreate: true,
		}}

		require.NoError(t, job.Handle(shortJobDeadline(t)))
		requireAppFailed(t, fixture)
	})
}

func TestDeployComposeJobLeavesBuildingWhenDeadlineStopsTheBuild(t *testing.T) {
	newCompose := func(t *testing.T, fixture deployHandleFixture) {
		t.Helper()
		yaml := "services:\n  web:\n    image: nginx:1.27\n"
		compose := &dockermodels.Compose{
			BaseModel:         basemodels.BaseModel{ID: handleWorkloadID},
			ProjectID:         handleProjectID,
			Name:              "stack",
			ComposeSourceType: "raw_yaml",
			RawYAML:           &yaml,
			Status:            dockertypes.ApplicationStatusRunning,
		}
		compose.TeamID = handleTeamID
		compose.ServerID = handleServerID
		require.NoError(t, fixture.db.Create(compose).Error)
	}
	requireComposeFailed := func(t *testing.T, fixture deployHandleFixture) {
		t.Helper()
		require.True(t, fixture.dispatcher.reached.Load(), "the build must have started")
		var compose dockermodels.Compose
		require.NoError(t, fixture.db.First(&compose, "id = ?", handleWorkloadID).Error)
		require.Equal(t, dockertypes.ApplicationStatusFailed, compose.Status)
		require.Equal(t, 1, fixture.eventCount("docker.compose.failed"))
	}

	t.Run("deploy", func(t *testing.T) {
		fixture := newDeployHandleFixture(t, "compose")
		newCompose(t, fixture)
		job := &DeployComposeJob{Deps: fixture.deps, Payload: DeployComposePayload{
			ComposeID: handleWorkloadID, DeploymentID: handleDeploymentID,
			ServerID: handleServerID, TeamID: handleTeamID,
		}}

		require.NoError(t, job.Handle(shortJobDeadline(t)))
		requireComposeFailed(t, fixture)
		fixture.requireDeploymentFailedByDeadline(t)
	})

	t.Run("reload", func(t *testing.T) {
		fixture := newDeployHandleFixture(t, "compose")
		newCompose(t, fixture)
		job := &DeployComposeJob{Deps: fixture.deps, Payload: DeployComposePayload{
			ComposeID: handleWorkloadID, ServerID: handleServerID, TeamID: handleTeamID,
			Recreate: true,
		}}

		require.NoError(t, job.Handle(shortJobDeadline(t)))
		requireComposeFailed(t, fixture)
	})
}
