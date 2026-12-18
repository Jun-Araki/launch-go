package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

// beforeUpdateOf runs fn once, just before the first UPDATE on table.
func beforeUpdateOf(t *testing.T, db *gorm.DB, table string, fn func(tx *gorm.DB)) {
	t.Helper()
	done := false
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:before_"+table, func(tx *gorm.DB) {
		if done || tx.Statement.Table != table {
			return
		}
		done = true
		fn(tx)
	}))
}

func reaperApplicationStatus(t *testing.T, db *gorm.DB, id string) dockertypes.ApplicationStatus {
	t.Helper()
	var app dockermodels.Application
	require.NoError(t, db.First(&app, "id = ?", id).Error)
	return app.Status
}

// A deploy can start between the sweep's read and its write. That workload is
// building for a reason again, so the sweep must leave it and its new
// deployment alone and send nothing.
func TestReapStrandedDeploysLeavesAWorkloadThatStartedDeployingMeanwhile(t *testing.T) {
	fixture := newDeployDeadlineFixture(t, "application", "app-stranded")
	db := fixture.db
	createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))
	beforeUpdateOf(t, db, "docker_applications", func(tx *gorm.DB) {
		require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).
			Exec("UPDATE docker_applications SET updated_at = ? WHERE id = ?", time.Now().UTC(), "app-stranded").Error)
	})

	require.NoError(t, (&ReapStrandedDeploysJob{Deps: fixture.deps}).Handle(context.Background()))

	require.Equal(t, dockertypes.ApplicationStatusBuilding, reaperApplicationStatus(t, db, "app-stranded"))
	require.Equal(t, dockertypes.DeploymentStatusDeploying, deploymentStatus(t, db, fixture.deployment.ID).Status)
	require.Zero(t, fixture.eventCount("docker.application.failed"))
}

// A failed write to the workload or to its deployments undoes the other, and
// the sweep carries on to the next sweep instead of failing the job.
func TestReapStrandedDeploysRollsBackWhenAWriteFails(t *testing.T) {
	for _, table := range []string{"docker_applications", "docker_deployments"} {
		t.Run(table, func(t *testing.T) {
			fixture := newDeployDeadlineFixture(t, "application", "app-stranded")
			db := fixture.db
			createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))
			beforeUpdateOf(t, db, table, func(tx *gorm.DB) {
				_ = tx.AddError(errors.New("write refused"))
			})

			job := &ReapStrandedDeploysJob{Deps: fixture.deps}
			require.NoError(t, job.Handle(context.Background()))

			require.Equal(t, dockertypes.ApplicationStatusBuilding, reaperApplicationStatus(t, db, "app-stranded"))
			require.Equal(t, dockertypes.DeploymentStatusDeploying, deploymentStatus(t, db, fixture.deployment.ID).Status)
			require.Zero(t, fixture.eventCount("docker.application.failed"))

			// The refusal was a one-off: the next sweep ends both.
			require.NoError(t, job.Handle(context.Background()))
			require.Equal(t, dockertypes.ApplicationStatusFailed, reaperApplicationStatus(t, db, "app-stranded"))
			require.Equal(t, dockertypes.DeploymentStatusFailed, deploymentStatus(t, db, fixture.deployment.ID).Status)
			require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
		})
	}
}

// A stranded workload whose deployments all finished is still ended; the event
// then names no deployment.
func TestReapStrandedDeploysEndsAWorkloadWithNoDeploymentInFlight(t *testing.T) {
	fixture := newDeployDeadlineFixture(t, "application", "app-other")
	db := fixture.db
	createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))

	require.NoError(t, (&ReapStrandedDeploysJob{Deps: fixture.deps}).Handle(context.Background()))

	require.Equal(t, dockertypes.ApplicationStatusFailed, reaperApplicationStatus(t, db, "app-stranded"))
	require.Equal(t, dockertypes.DeploymentStatusDeploying, deploymentStatus(t, db, fixture.deployment.ID).Status,
		"another workload's deployment is not touched")
	require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
	payload, ok := fixture.recorder.calls[0].data.(map[string]any)
	require.True(t, ok)
	require.NotContains(t, payload, "deployment_id")
}

// When the workloads cannot be read at all the job reports the error, so the
// failure shows up in the queue instead of passing as an empty sweep.
func TestReapStrandedDeploysReportsAnUnreadableWorkloadTable(t *testing.T) {
	fixture := newDeployDeadlineFixture(t, "application", "app-stranded")
	require.NoError(t, fixture.db.Migrator().DropTable(&dockermodels.Application{}))

	job := NewReapStrandedDeploysJob(ReapStrandedDeploysPayload{}).(*ReapStrandedDeploysJob)
	job.Deps = fixture.deps
	err := job.Handle(context.Background())
	require.Error(t, err)
	job.Failed(context.Background(), err)
	require.Zero(t, fixture.eventCount("docker.application.failed"))
}

func TestReapStrandedDeploysTaskHasTheRegisteredType(t *testing.T) {
	task, err := NewReapStrandedDeploysTask()
	require.NoError(t, err)
	require.Equal(t, TypeReapStrandedDeploys, task.Type())
}

// Only the job's own deadline rewrites the error. A deploy that failed for any
// other reason keeps what the task runner reported.
func TestDeployFailureCauseKeepsTheReportedErrorWithoutADeadline(t *testing.T) {
	lead, output := deployFailureCause(context.Background(), "build log", nil)
	require.Empty(t, lead)
	require.Equal(t, "build log", output)

	lead, output = deployFailureCause(context.Background(), "build log", errors.New("ssh: connection lost"))
	require.Equal(t, "ssh: connection lost", lead)
	require.Equal(t, "build log", output)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	lead, _ = deployFailureCause(cancelled, "", context.Canceled)
	require.Equal(t, context.Canceled.Error(), lead, "a cancelled job is not a job that ran out of time")
}
