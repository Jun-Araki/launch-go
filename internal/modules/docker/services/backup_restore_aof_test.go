package services

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/database/serializers"
	backupmodels "github.com/kkz6/launch-go/internal/modules/backup/models"
	backuprepos "github.com/kkz6/launch-go/internal/modules/backup/repositories"
	backuptypes "github.com/kkz6/launch-go/internal/modules/backup/types"
	"github.com/kkz6/launch-go/internal/modules/docker/dto"
	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/repositories"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	serverrepos "github.com/kkz6/launch-go/internal/modules/server/repositories"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	pkgservice "github.com/kkz6/launch-go/internal/pkg/service"
)

func TestRestoreRefusesARedisTargetWithAOFOn(t *testing.T) {
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
		Logger:                                   logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&servermodels.Server{},
		&servermodels.InstalledService{},
		&backupmodels.StorageProvider{},
		&models.Project{},
		&models.Database{},
		&models.DatabaseBackup{},
		&models.DatabaseBackupRun{},
	))

	server := &servermodels.Server{BaseModel: basemodels.BaseModel{ID: aofServerID}, Name: "docker-host"}
	server.TeamID = aofTeamID
	server.UserID = "user"
	require.NoError(t, db.Create(server).Error)

	provider := &backupmodels.StorageProvider{
		ID: 7, TeamID: aofTeamID, UserID: "user", Provider: backuptypes.StorageDriverS3,
		Credentials: dbtype.EncryptedJSONMap{
			"endpoint": "https://objects.example.com", "region": "eu-1",
			"bucket": "nightly", "key": "access", "secret": "secret",
		},
	}
	require.NoError(t, db.Create(provider).Error)

	project := models.Project{Name: "production"}
	project.ID = aofProjectID
	project.TeamID = aofTeamID
	project.ServerID = aofServerID
	require.NoError(t, db.Create(&project).Error)
	createAOFTestDatabase(t, db, "cache", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false})
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: true})

	backup := models.DatabaseBackup{DatabaseID: "cache", StorageProviderID: provider.ID, Enabled: true}
	backup.ID = "backup-cache"
	backup.TeamID = aofTeamID
	require.NoError(t, db.Create(&backup).Error)
	objectKey := "cache/dump.rdb.gz"
	run := models.DatabaseBackupRun{BackupID: backup.ID, Status: "success", ObjectKey: &objectKey}
	run.ID = "run-cache"
	require.NoError(t, db.Create(&run).Error)

	nopLogger := zerolog.Nop()
	service := NewBackupService(&ServiceDeps{
		ModuleDeps: pkgservice.ModuleDeps[*repositories.Registry]{
			// No queue: a restore that got past the guard would fail on it
			// with a different error.
			Dependencies: pkgservice.Dependencies{DB: db, Logger: &nopLogger},
			Repos:        repositories.NewRegistry(db),
		},
		ServerRepos: serverrepos.NewRegistry(db),
		BackupRepos: backuprepos.NewRegistry(db),
	})

	target := "queue"
	err = service.Restore(context.Background(), "cache", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.RestoreBackupRequest{RunID: run.ID, TargetDatabaseID: &target})
	require.ErrorContains(t, err, "AOF persistence on")
}
