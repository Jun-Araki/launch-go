package services

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/docker/jobs"
	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/repositories"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	pkgservice "github.com/kkz6/launch-go/internal/pkg/service"
)

const (
	staleTeamID     = "team00000000000000000000001"
	staleServerID   = "server000000000000000000001"
	staleProjectID  = "project00000000000000000001"
	staleWorkloadID = "workload0000000000000000001"

	alreadyDeploying = "already in progress"
)

type staleBuildingFixture struct {
	db    *gorm.DB
	deps  *ServiceDeps
	queue *queue.Client
}

func newStaleBuildingFixture(t *testing.T) staleBuildingFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&models.Project{},
		&models.Application{},
		&models.Compose{},
		&models.Deployment{},
	))

	project := &models.Project{BaseModel: basemodels.BaseModel{ID: staleProjectID}, Name: "production"}
	project.TeamID = staleTeamID
	project.ServerID = staleServerID
	require.NoError(t, db.Create(project).Error)

	queueClient := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = queueClient.Close() })

	nopLogger := zerolog.Nop()
	return staleBuildingFixture{
		db:    db,
		queue: queueClient,
		deps: &ServiceDeps{ModuleDeps: pkgservice.ModuleDeps[*repositories.Registry]{
			Dependencies: pkgservice.Dependencies{DB: db, Logger: &nopLogger, Queue: queueClient},
			Repos:        repositories.NewRegistry(db),
		}},
	}
}

func (f staleBuildingFixture) queued(t *testing.T, taskType string) int {
	t.Helper()
	queues, err := f.queue.Inspector().Queues()
	require.NoError(t, err)
	count := 0
	for _, name := range queues {
		pending, err := f.queue.Inspector().ListPendingTasks(name)
		require.NoError(t, err)
		for _, task := range pending {
			if task.Type == taskType {
				count++
			}
		}
	}
	return count
}

// buildingSince returns the updated_at a workload has when a deploy job put it
// on "building" that long ago.
func buildingSince(age time.Duration) *time.Time {
	at := time.Now().UTC().Add(-age)
	return &at
}

func (f staleBuildingFixture) createApplication(t *testing.T, updatedAt *time.Time) {
	t.Helper()
	app := &models.Application{
		BaseModel:    basemodels.BaseModel{ID: staleWorkloadID, UpdatedAt: updatedAt},
		ProjectID:    staleProjectID,
		Name:         "api",
		SourceType:   dockertypes.SourceTypeImage,
		SourceConfig: dbtype.JSONMap{"image": "nginx:1.27"},
		Status:       dockertypes.ApplicationStatusBuilding,
	}
	app.TeamID = staleTeamID
	app.ServerID = staleServerID
	require.NoError(t, f.db.Create(app).Error)
}

// markApplicationDeployedBefore gives the application a past deploy without
// moving its updated_at, which the tests set on purpose.
func (f staleBuildingFixture) markApplicationDeployedBefore(t *testing.T) {
	t.Helper()
	require.NoError(t, f.db.Model(&models.Application{}).Where("id = ?", staleWorkloadID).
		UpdateColumn("last_deployed_at", buildingSince(24*time.Hour)).Error)
}

func (f staleBuildingFixture) createCompose(t *testing.T, updatedAt *time.Time, deployedBefore bool) {
	t.Helper()
	yaml := "services:\n  web:\n    image: nginx:1.27\n"
	compose := &models.Compose{
		BaseModel:         basemodels.BaseModel{ID: staleWorkloadID, UpdatedAt: updatedAt},
		ProjectID:         staleProjectID,
		Name:              "stack",
		ComposeSourceType: "raw_yaml",
		RawYAML:           &yaml,
		Status:            dockertypes.ApplicationStatusBuilding,
	}
	if deployedBefore {
		compose.LastDeployedAt = buildingSince(24 * time.Hour)
	}
	compose.TeamID = staleTeamID
	compose.ServerID = staleServerID
	require.NoError(t, f.db.Create(compose).Error)
}

// A deploy job cannot run longer than its queue timeout. A workload still on
// "building" after that has no job behind it — the worker was killed
// mid-deploy, or the row was stranded before failures were recorded past the
// deadline — and must not refuse every deploy from then on.
func TestDeployRefusesOnlyWhileADeployJobCanStillBeRunning(t *testing.T) {
	inFlight := buildingSince(10 * time.Minute)
	stranded := buildingSince(2 * time.Hour)
	ctx := context.Background()

	t.Run("application deploy in flight", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createApplication(t, inFlight)

		_, err := NewApplicationService(fixture.deps).Deploy(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01")
		require.ErrorContains(t, err, alreadyDeploying)
		require.Zero(t, fixture.queued(t, jobs.TypeDeployApplication))
	})

	t.Run("application stranded on building", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createApplication(t, stranded)

		deployment, err := NewApplicationService(fixture.deps).Deploy(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01")
		require.NoError(t, err)
		require.Equal(t, dockertypes.DeploymentStatusPending, deployment.Status)
		require.Equal(t, 1, fixture.queued(t, jobs.TypeDeployApplication))
	})

	// A restart replaces the same container a deploy is replacing.
	t.Run("application restart in flight", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createApplication(t, inFlight)
		fixture.markApplicationDeployedBefore(t)

		err := NewApplicationService(fixture.deps).Lifecycle(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01", "restart")
		require.ErrorContains(t, err, alreadyDeploying)
		require.Zero(t, fixture.queued(t, jobs.TypeDeployApplication))
	})

	t.Run("application restart stranded on building", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createApplication(t, stranded)
		fixture.markApplicationDeployedBefore(t)

		require.NoError(t, NewApplicationService(fixture.deps).Lifecycle(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01", "restart"))
		require.Equal(t, 1, fixture.queued(t, jobs.TypeDeployApplication))
	})

	t.Run("compose deploy in flight", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createCompose(t, inFlight, true)

		_, err := NewComposeService(fixture.deps).Deploy(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01")
		require.ErrorContains(t, err, alreadyDeploying)
		require.Zero(t, fixture.queued(t, jobs.TypeDeployCompose))
	})

	t.Run("compose stranded on building", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createCompose(t, stranded, true)

		deployment, err := NewComposeService(fixture.deps).Deploy(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01")
		require.NoError(t, err)
		require.Equal(t, dockertypes.DeploymentStatusPending, deployment.Status)
		require.Equal(t, 1, fixture.queued(t, jobs.TypeDeployCompose))
	})

	t.Run("compose reload in flight", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createCompose(t, inFlight, true)

		err := NewComposeService(fixture.deps).Reload(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01")
		require.ErrorContains(t, err, alreadyDeploying)
		require.Zero(t, fixture.queued(t, jobs.TypeDeployCompose))
	})

	t.Run("compose reload stranded on building", func(t *testing.T) {
		fixture := newStaleBuildingFixture(t)
		fixture.createCompose(t, stranded, true)

		require.NoError(t, NewComposeService(fixture.deps).Reload(ctx, staleWorkloadID, staleProjectID, staleServerID, staleTeamID, "user-01"))
		require.Equal(t, 1, fixture.queued(t, jobs.TypeDeployCompose))
	})
}
