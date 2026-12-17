package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockerrepos "github.com/kkz6/launch-go/internal/modules/docker/repositories"
	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/modules/git/access"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

const (
	deadlineTeamID   = "team-01"
	deadlineServerID = "server-01"
)

func expiredDeployContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	return ctx
}

type deployDeadlineFixture struct {
	db         *gorm.DB
	deps       *JobDeps
	recorder   *dockerBackupRecordingBroadcaster
	deployment *dockermodels.Deployment
}

// newDeployDeadlineFixture stores a deployment that is mid-flight for the
// given target, the state a deploy is in when the job's deadline fires.
func newDeployDeadlineFixture(t *testing.T, targetType, targetID string) deployDeadlineFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&dockermodels.Application{},
		&dockermodels.Compose{},
		&dockermodels.Deployment{},
	))

	deployment := &dockermodels.Deployment{
		TargetType: targetType,
		TargetID:   targetID,
		Status:     dockertypes.DeploymentStatusDeploying,
	}
	deployment.ID = "deployment-01"
	deployment.TeamID = deadlineTeamID
	deployment.ServerID = deadlineServerID
	require.NoError(t, db.Create(deployment).Error)

	recorder := &dockerBackupRecordingBroadcaster{}
	nopLogger := zerolog.Nop()
	return deployDeadlineFixture{
		db:         db,
		recorder:   recorder,
		deployment: deployment,
		deps: &JobDeps{
			Deps:  &pkgjobs.Deps{DB: db, Logger: &nopLogger, Broadcaster: recorder},
			Repos: dockerrepos.NewRegistry(db),
		},
	}
}

func (f deployDeadlineFixture) requireDeploymentFailed(t *testing.T) {
	t.Helper()
	var deployment dockermodels.Deployment
	require.NoError(t, f.db.First(&deployment, "id = ?", f.deployment.ID).Error)
	require.Equal(t, dockertypes.DeploymentStatusFailed, deployment.Status)
	require.NotNil(t, deployment.FinishedAt)
}

func (f deployDeadlineFixture) eventCount(event string) int {
	count := 0
	for _, call := range f.recorder.calls {
		if call.event == event {
			count++
		}
	}
	return count
}

func newApplicationDeadlineJob(t *testing.T) (deployDeadlineFixture, *DeployApplicationJob) {
	t.Helper()
	fixture := newDeployDeadlineFixture(t, "application", "application-01")
	app := &dockermodels.Application{
		ProjectID:  "project-01",
		Name:       "api",
		SourceType: dockertypes.SourceTypeImage,
		Status:     dockertypes.ApplicationStatusBuilding,
	}
	app.ID = "application-01"
	app.TeamID = deadlineTeamID
	app.ServerID = deadlineServerID
	require.NoError(t, fixture.db.Create(app).Error)

	return fixture, &DeployApplicationJob{
		Deps: fixture.deps,
		Payload: DeployApplicationPayload{
			ApplicationID: app.ID,
			DeploymentID:  fixture.deployment.ID,
			ServerID:      deadlineServerID,
			TeamID:        deadlineTeamID,
		},
		app:        app,
		deployment: fixture.deployment,
	}
}

func newComposeDeadlineJob(t *testing.T) (deployDeadlineFixture, *DeployComposeJob) {
	t.Helper()
	fixture := newDeployDeadlineFixture(t, "compose", "compose-01")
	compose := &dockermodels.Compose{
		ProjectID:         "project-01",
		Name:              "stack",
		ComposeSourceType: "raw_yaml",
		Status:            dockertypes.ApplicationStatusBuilding,
	}
	compose.ID = "compose-01"
	compose.TeamID = deadlineTeamID
	compose.ServerID = deadlineServerID
	require.NoError(t, fixture.db.Create(compose).Error)

	return fixture, &DeployComposeJob{
		Deps: fixture.deps,
		Payload: DeployComposePayload{
			ComposeID:    compose.ID,
			DeploymentID: fixture.deployment.ID,
			ServerID:     deadlineServerID,
			TeamID:       deadlineTeamID,
		},
		compose:    compose,
		deployment: fixture.deployment,
	}
}

// When the job's deadline is what stops a deploy, the job's context is already
// cancelled by the time the failure is recorded. The application must still
// leave "building": the Deploy endpoint answers 409 for as long as it stays.
func TestDeployApplicationRecordsFailureAfterJobDeadline(t *testing.T) {
	requireApplicationFailed := func(t *testing.T, fixture deployDeadlineFixture) {
		t.Helper()
		fixture.requireDeploymentFailed(t)
		var app dockermodels.Application
		require.NoError(t, fixture.db.First(&app, "id = ?", "application-01").Error)
		require.Equal(t, dockertypes.ApplicationStatusFailed, app.Status)
		require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
	}

	t.Run("task stopped by the deadline", func(t *testing.T) {
		fixture, job := newApplicationDeadlineJob(t)
		job.handleFailure(expiredDeployContext(t), "Step 4/9 : RUN npm ci", context.DeadlineExceeded, -1)
		requireApplicationFailed(t, fixture)

		var deployment dockermodels.Deployment
		require.NoError(t, fixture.db.First(&deployment, "id = ?", fixture.deployment.ID).Error)
		require.NotNil(t, deployment.Error)
		require.Contains(t, *deployment.Error, context.DeadlineExceeded.Error())
		require.Contains(t, *deployment.Error, "npm ci")
	})

	t.Run("pre-flight and post-task guards", func(t *testing.T) {
		fixture, job := newApplicationDeadlineJob(t)
		job.markDeploymentFailed(expiredDeployContext(t), "repository access was revoked")
		requireApplicationFailed(t, fixture)
	})

	t.Run("framework fallback", func(t *testing.T) {
		fixture, job := newApplicationDeadlineJob(t)
		job.Failed(expiredDeployContext(t), context.DeadlineExceeded)
		fixture.requireDeploymentFailed(t)
	})
}

func TestDeployComposeRecordsFailureAfterJobDeadline(t *testing.T) {
	requireComposeFailed := func(t *testing.T, fixture deployDeadlineFixture) {
		t.Helper()
		fixture.requireDeploymentFailed(t)
		var compose dockermodels.Compose
		require.NoError(t, fixture.db.First(&compose, "id = ?", "compose-01").Error)
		require.Equal(t, dockertypes.ApplicationStatusFailed, compose.Status)
		require.Equal(t, 1, fixture.eventCount("docker.compose.failed"))
	}

	t.Run("task stopped by the deadline", func(t *testing.T) {
		fixture, job := newComposeDeadlineJob(t)
		job.handleFailure(expiredDeployContext(t), "pulling images", context.DeadlineExceeded, -1)
		requireComposeFailed(t, fixture)
	})

	t.Run("pre-flight and post-task guards", func(t *testing.T) {
		fixture, job := newComposeDeadlineJob(t)
		job.markComposeDeploymentFailed(expiredDeployContext(t), "repository access was revoked")
		requireComposeFailed(t, fixture)
	})

	t.Run("framework fallback", func(t *testing.T) {
		fixture, job := newComposeDeadlineJob(t)
		job.Failed(expiredDeployContext(t), context.DeadlineExceeded)
		fixture.requireDeploymentFailed(t)
	})
}

func TestDeployInFlightStopsTrustingBuildingPastTheJobTimeout(t *testing.T) {
	now := time.Now().UTC()
	at := func(age time.Duration) *time.Time {
		updatedAt := now.Add(-age)
		return &updatedAt
	}

	require.True(t, DeployInFlight(dockertypes.ApplicationStatusBuilding, at(time.Minute), now))
	require.True(t, DeployInFlight(dockertypes.ApplicationStatusBuilding, at(deployJobTimeout), now),
		"a job at its deadline may still be recording the failure")
	require.False(t, DeployInFlight(dockertypes.ApplicationStatusBuilding, at(deployStaleAfter), now))
	require.True(t, DeployInFlight(dockertypes.ApplicationStatusBuilding, nil, now),
		"without a timestamp there is nothing to judge staleness by")
	require.False(t, DeployInFlight(dockertypes.ApplicationStatusRunning, at(time.Minute), now))
	require.False(t, DeployInFlight(dockertypes.ApplicationStatusFailed, at(time.Minute), now))
}

// DeployInFlight measures from the workload row's updated_at. That only works
// if the job's own write of "building" moves it; a workload last edited days
// ago would otherwise look stranded the moment its deploy starts.
func TestMarkingAWorkloadBuildingRestartsTheStalenessClock(t *testing.T) {
	longAgo := time.Now().UTC().Add(-72 * time.Hour)
	building := map[string]any{"status": dockertypes.ApplicationStatusBuilding}

	t.Run("application", func(t *testing.T) {
		fixture := newDeployDeadlineFixture(t, "application", "application-01")
		app := &dockermodels.Application{ProjectID: "project-01", Name: "api", SourceType: dockertypes.SourceTypeImage}
		app.ID = "application-01"
		app.UpdatedAt = &longAgo
		require.NoError(t, fixture.db.Create(app).Error)

		require.NoError(t, fixture.deps.Repos.Application().UpdateFields(context.Background(), app.ID, building))

		var stored dockermodels.Application
		require.NoError(t, fixture.db.First(&stored, "id = ?", app.ID).Error)
		require.True(t, DeployInFlight(stored.Status, stored.UpdatedAt, time.Now().UTC()))
	})

	t.Run("compose", func(t *testing.T) {
		fixture := newDeployDeadlineFixture(t, "compose", "compose-01")
		compose := &dockermodels.Compose{ProjectID: "project-01", Name: "stack", ComposeSourceType: "raw_yaml"}
		compose.ID = "compose-01"
		compose.UpdatedAt = &longAgo
		require.NoError(t, fixture.db.Create(compose).Error)

		require.NoError(t, fixture.deps.Repos.Compose().UpdateFields(context.Background(), compose.ID, building))

		var stored dockermodels.Compose
		require.NoError(t, fixture.db.First(&stored, "id = ?", compose.ID).Error)
		require.True(t, DeployInFlight(stored.Status, stored.UpdatedAt, time.Now().UTC()))
	})
}

// The queue job must outlast the task it runs. With no timeout on the queued
// task asynq applies 30 minutes, the same as the deploy task, and cancels a
// build the task would still have allowed.
func TestDeployTasksOutlastTheDeployScript(t *testing.T) {
	snapshot := &access.Snapshot{}
	constructors := map[string]func() (*asynq.Task, error){
		"application deploy": func() (*asynq.Task, error) {
			return NewDeployApplicationTask("application-01", "deployment-01", deadlineServerID, deadlineTeamID)
		},
		"application restart": func() (*asynq.Task, error) {
			return NewRecreateApplicationTask("application-01", deadlineServerID, deadlineTeamID)
		},
		"application deploy from GitHub Actions": func() (*asynq.Task, error) {
			return NewProtectedApplicationDeployTask(DeployApplicationPayload{
				ApplicationID: "application-01", DeploymentID: "deployment-02",
				ServerID: deadlineServerID, TeamID: deadlineTeamID,
				GitAccess: snapshot, RegistryCredentialReference: "reference-01",
			})
		},
		"compose deploy": func() (*asynq.Task, error) {
			return NewDeployComposeTask("compose-01", "deployment-03", deadlineServerID, deadlineTeamID)
		},
		"compose reload": func() (*asynq.Task, error) {
			return NewRecreateComposeTask("compose-01", deadlineServerID, deadlineTeamID)
		},
		"compose deploy from GitHub Actions": func() (*asynq.Task, error) {
			return NewProtectedComposeDeployTask(DeployComposePayload{
				ComposeID: "compose-01", DeploymentID: "deployment-04",
				ServerID: deadlineServerID, TeamID: deadlineTeamID,
				GitAccess: snapshot, RegistryCredentialReference: "reference-02",
			})
		},
	}

	scriptLimit := tasks.DeployApplication(tasks.DeployConfig{SourceType: dockertypes.SourceTypeImage}).Timeout()
	if composeLimit := tasks.DeployCompose(tasks.ComposeDeployConfig{}).Timeout(); composeLimit > scriptLimit {
		scriptLimit = composeLimit
	}
	require.Greater(t, deployJobTimeout, scriptLimit)

	queueClient := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = queueClient.Close() })

	for name, build := range constructors {
		t.Run(name, func(t *testing.T) {
			task, err := build()
			require.NoError(t, err)
			info, err := queueClient.EnqueueDefault(task)
			require.NoError(t, err)
			require.Equal(t, deployJobTimeout, info.Timeout)
		})
	}
}
