package services

import (
	"context"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/repositories"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/broadcast"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgservice "github.com/kkz6/launch-go/internal/pkg/service"
)

const (
	restoreTestTeamID    = "team-01"
	restoreTestServerID  = "server-01"
	restoreTestProjectID = "project-01"
)

func newRestoreTestService(t *testing.T) (*BackupService, *gorm.DB) {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Project{}, &models.Database{}))

	project := models.Project{Name: "production"}
	project.ID = restoreTestProjectID
	project.TeamID = restoreTestTeamID
	project.ServerID = restoreTestServerID
	require.NoError(t, db.Create(&project).Error)

	nopLogger := zerolog.Nop()
	service := NewBackupService(&ServiceDeps{
		ModuleDeps: pkgservice.ModuleDeps[*repositories.Registry]{
			Dependencies: pkgservice.Dependencies{
				DB:          db,
				Logger:      &nopLogger,
				Broadcaster: broadcast.NopModelBroadcaster{},
			},
			Repos: repositories.NewRegistry(db),
		},
	})
	return service, db
}

func createRestoreTestDatabase(
	t *testing.T, db *gorm.DB, id, name string, engine dockertypes.DatabaseEngine, version string,
) *models.Database {
	t.Helper()
	d := models.Database{
		ProjectID:     restoreTestProjectID,
		Name:          name,
		Engine:        engine,
		EngineVersion: version,
		Credentials:   dbtype.EncryptedString(`{"Username":"launch"}`),
	}
	d.ID = id
	d.TeamID = restoreTestTeamID
	d.ServerID = restoreTestServerID
	require.NoError(t, db.Create(&d).Error)
	return &d
}

// TestResolveRestoreTarget_RejectsOlderEngineVersion is the regression
// guard for both cases from the review: a Redis 8.2 snapshot into Redis 6
// and a PostgreSQL 18 dump into PostgreSQL 16. resolveRestoreTarget runs
// before the restore task is built or dispatched, so a rejection here
// means the target database is never touched.
func TestResolveRestoreTarget_RejectsOlderEngineVersion(t *testing.T) {
	cases := []struct {
		name          string
		engine        dockertypes.DatabaseEngine
		sourceVersion string
		targetVersion string
	}{
		{"redis 8.2 into redis 6", dockertypes.DatabaseEngineRedis, "8.2", "6"},
		{"postgres 18 into postgres 16", dockertypes.DatabaseEnginePostgres, "18", "16"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, db := newRestoreTestService(t)
			source := createRestoreTestDatabase(t, db, "db-source", "source", tc.engine, tc.sourceVersion)
			createRestoreTestDatabase(t, db, "db-target", "target", tc.engine, tc.targetVersion)

			targetID := "db-target"
			target, project, err := service.resolveRestoreTarget(
				context.Background(), source, restoreTestTeamID, restoreTestServerID, &targetID,
			)

			require.Error(t, err)
			require.Nil(t, target)
			require.Nil(t, project)
			var fiberErr *fiber.Error
			require.ErrorAs(t, err, &fiberErr)
			require.Equal(t, 400, fiberErr.Code)
			require.Contains(t, err.Error(), "same or a newer version")
		})
	}
}

func TestResolveRestoreTarget_AllowsSameOrNewerEngineVersion(t *testing.T) {
	cases := []struct {
		name          string
		engine        dockertypes.DatabaseEngine
		sourceVersion string
		targetVersion string
	}{
		{"redis same version", dockertypes.DatabaseEngineRedis, "8.2", "8.2"},
		{"redis 7 into redis 8.2", dockertypes.DatabaseEngineRedis, "7", "8.2"},
		{"postgres 16 into postgres 18", dockertypes.DatabaseEnginePostgres, "16", "18"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service, db := newRestoreTestService(t)
			source := createRestoreTestDatabase(t, db, "db-source", "source", tc.engine, tc.sourceVersion)
			createRestoreTestDatabase(t, db, "db-target", "target", tc.engine, tc.targetVersion)

			targetID := "db-target"
			target, project, err := service.resolveRestoreTarget(
				context.Background(), source, restoreTestTeamID, restoreTestServerID, &targetID,
			)

			require.NoError(t, err)
			require.Equal(t, "db-target", target.ID)
			require.Equal(t, restoreTestProjectID, project.ID)
		})
	}
}

// Restoring into the source database itself is always allowed: its own
// snapshots match its own version.
func TestResolveRestoreTarget_InPlaceSkipsVersionCheck(t *testing.T) {
	service, db := newRestoreTestService(t)
	source := createRestoreTestDatabase(t, db, "db-source", "source", dockertypes.DatabaseEngineRedis, "8.2")

	target, _, err := service.resolveRestoreTarget(
		context.Background(), source, restoreTestTeamID, restoreTestServerID, nil,
	)

	require.NoError(t, err)
	require.Equal(t, source.ID, target.ID)
}
