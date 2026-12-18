package jobs

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/util"
)

func ageAgo(age time.Duration) *time.Time {
	at := time.Now().UTC().Add(-age)
	return &at
}

func createReaperApplication(t *testing.T, db *gorm.DB, id string, status dockertypes.ApplicationStatus, updatedAt *time.Time) {
	t.Helper()
	app := &dockermodels.Application{ProjectID: "project-01", Name: id, SourceType: dockertypes.SourceTypeImage, Status: status}
	app.ID = id
	app.TeamID = deadlineTeamID
	app.ServerID = deadlineServerID
	app.UpdatedAt = updatedAt
	require.NoError(t, db.Create(app).Error)
}

func createReaperCompose(t *testing.T, db *gorm.DB, id string, status dockertypes.ApplicationStatus, updatedAt *time.Time) {
	t.Helper()
	compose := &dockermodels.Compose{ProjectID: "project-01", Name: id, ComposeSourceType: "raw_yaml", Status: status}
	compose.ID = id
	compose.TeamID = deadlineTeamID
	compose.ServerID = deadlineServerID
	compose.UpdatedAt = updatedAt
	require.NoError(t, db.Create(compose).Error)
}

func createReaperDeployment(t *testing.T, db *gorm.DB, id, targetType, targetID string, status dockertypes.DeploymentStatus) {
	t.Helper()
	deployment := &dockermodels.Deployment{TargetType: targetType, TargetID: targetID, Status: status}
	deployment.ID = id
	deployment.TeamID = deadlineTeamID
	deployment.ServerID = deadlineServerID
	require.NoError(t, db.Create(deployment).Error)
}

func deploymentStatus(t *testing.T, db *gorm.DB, id string) dockermodels.Deployment {
	t.Helper()
	var deployment dockermodels.Deployment
	require.NoError(t, db.First(&deployment, "id = ?", id).Error)
	return deployment
}

// A worker killed mid-deploy records nothing. The sweep ends what it left
// behind, and leaves alone everything a job can still be working on.
func TestReapStrandedDeploysEndsOnlyDeploysNoJobCanBeRunning(t *testing.T) {
	// The fixture's own deployment belongs to the stranded application.
	fixture := newDeployDeadlineFixture(t, "application", "app-stranded")
	db := fixture.db

	createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))
	createReaperDeployment(t, db, "dep-app-pending", "application", "app-stranded", dockertypes.DeploymentStatusPending)
	createReaperDeployment(t, db, "dep-app-done", "application", "app-stranded", dockertypes.DeploymentStatusSuccess)

	createReaperApplication(t, db, "app-in-flight", dockertypes.ApplicationStatusBuilding, ageAgo(10*time.Minute))
	createReaperDeployment(t, db, "dep-in-flight", "application", "app-in-flight", dockertypes.DeploymentStatusDeploying)

	createReaperApplication(t, db, "app-running", dockertypes.ApplicationStatusRunning, ageAgo(72*time.Hour))

	createReaperCompose(t, db, "compose-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))
	createReaperDeployment(t, db, "dep-compose", "compose", "compose-stranded", dockertypes.DeploymentStatusBuilding)
	createReaperCompose(t, db, "compose-in-flight", dockertypes.ApplicationStatusBuilding, ageAgo(10*time.Minute))

	job := &ReapStrandedDeploysJob{Deps: fixture.deps}
	require.NoError(t, job.Handle(context.Background()))

	appStatus := func(id string) dockertypes.ApplicationStatus {
		var app dockermodels.Application
		require.NoError(t, db.First(&app, "id = ?", id).Error)
		return app.Status
	}
	composeStatus := func(id string) dockertypes.ApplicationStatus {
		var compose dockermodels.Compose
		require.NoError(t, db.First(&compose, "id = ?", id).Error)
		return compose.Status
	}

	require.Equal(t, dockertypes.ApplicationStatusFailed, appStatus("app-stranded"))
	require.Equal(t, dockertypes.ApplicationStatusBuilding, appStatus("app-in-flight"))
	require.Equal(t, dockertypes.ApplicationStatusRunning, appStatus("app-running"))
	require.Equal(t, dockertypes.ApplicationStatusFailed, composeStatus("compose-stranded"))
	require.Equal(t, dockertypes.ApplicationStatusBuilding, composeStatus("compose-in-flight"))

	ended := deploymentStatus(t, db, fixture.deployment.ID)
	require.Equal(t, dockertypes.DeploymentStatusFailed, ended.Status)
	require.NotNil(t, ended.FinishedAt)
	require.NotNil(t, ended.Error)
	require.Equal(t, strandedDeployMessage, *ended.Error)
	require.Equal(t, dockertypes.DeploymentStatusFailed, deploymentStatus(t, db, "dep-compose").Status)

	require.Equal(t, dockertypes.DeploymentStatusPending, deploymentStatus(t, db, "dep-app-pending").Status,
		"a placeholder waiting on GitHub Actions is not a deploy in progress")
	require.Equal(t, dockertypes.DeploymentStatusSuccess, deploymentStatus(t, db, "dep-app-done").Status)
	require.Equal(t, dockertypes.DeploymentStatusDeploying, deploymentStatus(t, db, "dep-in-flight").Status)

	require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
	require.Equal(t, 1, fixture.eventCount("docker.compose.failed"))
	for _, call := range fixture.recorder.calls {
		payload, ok := call.data.(map[string]any)
		require.True(t, ok)
		require.Equal(t, deadlineTeamID, payload["team_id"])
		require.Equal(t, deadlineServerID, payload["server_id"])
		require.Equal(t, "failed", payload["status"])
		if call.event == "docker.application.failed" {
			require.Equal(t, "app-stranded", payload["application_id"])
			require.Equal(t, fixture.deployment.ID, payload["deployment_id"])
		}
	}

	// A second sweep finds nothing left to end.
	require.NoError(t, job.Handle(context.Background()))
	require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
	require.Equal(t, 1, fixture.eventCount("docker.compose.failed"))

	// The freed workload is no longer treated as deploying.
	var app dockermodels.Application
	require.NoError(t, db.First(&app, "id = ?", "app-stranded").Error)
	require.False(t, DeployInFlight(app.Status, app.UpdatedAt, time.Now().UTC()))
}

// The workload and its deployments must change together. If the deployments
// cannot be ended, the workload has to stay on "building": that is what makes
// the next sweep find it and try again.
func TestReapStrandedDeploysLeavesTheWorkloadForTheNextSweepWhenItCannotFinish(t *testing.T) {
	fixture := newDeployDeadlineFixture(t, "application", "app-stranded")
	db := fixture.db
	createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))
	require.NoError(t, db.Migrator().RenameTable("docker_deployments", "docker_deployments_away"))

	job := &ReapStrandedDeploysJob{Deps: fixture.deps}
	require.NoError(t, job.Handle(context.Background()))

	var app dockermodels.Application
	require.NoError(t, db.First(&app, "id = ?", "app-stranded").Error)
	require.Equal(t, dockertypes.ApplicationStatusBuilding, app.Status)
	require.Zero(t, fixture.eventCount("docker.application.failed"))

	require.NoError(t, db.Migrator().RenameTable("docker_deployments_away", "docker_deployments"))
	require.NoError(t, job.Handle(context.Background()))

	require.NoError(t, db.First(&app, "id = ?", "app-stranded").Error)
	require.Equal(t, dockertypes.ApplicationStatusFailed, app.Status)
	require.Equal(t, dockertypes.DeploymentStatusFailed, deploymentStatus(t, db, fixture.deployment.ID).Status)
	require.Equal(t, 1, fixture.eventCount("docker.application.failed"))
}

// updated_at is a timestamp without a time zone. A worker running outside UTC
// must still stamp "building" so that the API and the sweep, which compare in
// UTC, see a deploy that has only just started.
func TestBuildingTimestampSurvivesPostgresOutsideUTC(t *testing.T) {
	dsn := os.Getenv("DOCKER_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("DOCKER_TEST_POSTGRES_DSN is required to check timestamps against PostgreSQL")
	}

	for _, zone := range []*time.Location{
		time.FixedZone("west", -8*60*60),
		time.FixedZone("east", 9*60*60),
	} {
		t.Run(zone.String(), func(t *testing.T) {
			previous := time.Local
			time.Local = zone
			t.Cleanup(func() { time.Local = previous })

			base, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
			require.NoError(t, err)
			schema := "deploy_clock_" + strings.ToLower(util.NewULID())
			require.NoError(t, base.Exec("CREATE SCHEMA "+schema).Error)
			t.Cleanup(func() {
				base.Exec("DROP SCHEMA " + schema + " CASCADE")
				sqlDB, _ := base.DB()
				_ = sqlDB.Close()
			})
			parsed, err := url.Parse(dsn)
			require.NoError(t, err)
			query := parsed.Query()
			query.Set("search_path", schema)
			parsed.RawQuery = query.Encode()
			db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{
				Logger:                                   logger.Default.LogMode(logger.Silent),
				DisableForeignKeyConstraintWhenMigrating: true,
			})
			require.NoError(t, err)
			t.Cleanup(func() { sqlDB, _ := db.DB(); _ = sqlDB.Close() })
			require.NoError(t, db.Exec("CREATE DOMAIN longtext AS text").Error)
			require.NoError(t, db.AutoMigrate(&dockermodels.Application{}, &dockermodels.Compose{}, &dockermodels.Deployment{}))

			createReaperApplication(t, db, "app-just-started", dockertypes.ApplicationStatusRunning, ageAgo(72*time.Hour))
			require.NoError(t, db.Model(&dockermodels.Application{}).Where("id = ?", "app-just-started").
				Updates(buildingFields(time.Now())).Error)
			createReaperApplication(t, db, "app-stranded", dockertypes.ApplicationStatusBuilding, ageAgo(2*time.Hour))

			var started, stranded dockermodels.Application
			require.NoError(t, db.First(&started, "id = ?", "app-just-started").Error)
			require.NoError(t, db.First(&stranded, "id = ?", "app-stranded").Error)
			require.NotNil(t, started.UpdatedAt)
			require.WithinDuration(t, time.Now(), *started.UpdatedAt, time.Minute)
			require.True(t, DeployInFlight(started.Status, started.UpdatedAt, time.Now().UTC()))
			require.False(t, DeployInFlight(stranded.Status, stranded.UpdatedAt, time.Now().UTC()))

			fixture := newDeployDeadlineFixture(t, "application", "unused")
			fixture.deps.DB = db
			require.NoError(t, (&ReapStrandedDeploysJob{Deps: fixture.deps}).Handle(context.Background()))

			require.NoError(t, db.First(&started, "id = ?", "app-just-started").Error)
			require.NoError(t, db.First(&stranded, "id = ?", "app-stranded").Error)
			require.Equal(t, dockertypes.ApplicationStatusBuilding, started.Status)
			require.Equal(t, dockertypes.ApplicationStatusFailed, stranded.Status)
		})
	}
}
