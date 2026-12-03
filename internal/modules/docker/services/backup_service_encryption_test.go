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
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgservice "github.com/kkz6/launch-go/internal/pkg/service"
)

// A throwaway age recipient generated for these tests. It is a public key;
// the matching identity was discarded.
const testBackupRecipient = "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"

const (
	encTeamID     = "team-enc"
	encServerID   = "server-enc"
	encProjectID  = "project-enc"
	encDatabaseID = "database-enc"
	encProviderID = uint64(701)
)

func newBackupEncryptionService(t *testing.T) (*BackupService, *gorm.DB) {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&models.Project{},
		&models.Database{},
		&models.DatabaseBackup{},
		&models.DatabaseBackupRun{},
		&backupmodels.StorageProvider{},
	))

	project := models.Project{Name: "production"}
	project.ID = encProjectID
	project.TeamID = encTeamID
	project.ServerID = encServerID
	require.NoError(t, db.Create(&project).Error)

	database := models.Database{
		ProjectID: encProjectID, Name: "customers", Engine: "postgres", EngineVersion: "16",
		Credentials: dbtype.EncryptedString(`{"Username":"launch"}`),
	}
	database.ID = encDatabaseID
	database.TeamID = encTeamID
	database.ServerID = encServerID
	require.NoError(t, db.Create(&database).Error)

	require.NoError(t, db.Create(&backupmodels.StorageProvider{
		ID:       encProviderID,
		TeamID:   encTeamID,
		UserID:   "user-enc",
		Provider: backuptypes.StorageDriverS3,
		Credentials: dbtype.EncryptedJSONMap{
			"endpoint": "https://objects.example.com",
			"region":   "eu-1",
			"bucket":   "nightly",
			"key":      "access",
			"secret":   "secret",
		},
	}).Error)

	nopLogger := zerolog.Nop()
	service := NewBackupService(&ServiceDeps{
		ModuleDeps: pkgservice.ModuleDeps[*repositories.Registry]{
			Dependencies: pkgservice.Dependencies{DB: db, Logger: &nopLogger},
			Repos:        repositories.NewRegistry(db),
		},
		BackupRepos: backuprepos.NewRegistry(db),
	})
	return service, db
}

func configureBackupForTest(
	t *testing.T, service *BackupService, key *string,
) (dto.BackupResponse, error) {
	t.Helper()
	return service.ConfigureBackup(
		context.Background(), encDatabaseID, encProjectID, encServerID, encTeamID, "user-enc",
		&dto.ConfigureBackupRequest{
			StorageProviderID:   encProviderID,
			Retention:           10,
			NotifyOnFailure:     true,
			Enabled:             true,
			EncryptionPublicKey: key,
		},
	)
}

func storedEncryptionKey(t *testing.T, db *gorm.DB) *string {
	t.Helper()
	var backup models.DatabaseBackup
	require.NoError(t, db.Where("database_id = ?", encDatabaseID).First(&backup).Error)
	return backup.EncryptionPublicKey
}

func TestConfigureBackupStoresTrimmedEncryptionKey(t *testing.T) {
	service, db := newBackupEncryptionService(t)

	resp, err := configureBackupForTest(t, service, strPtr("  "+testBackupRecipient+"\n"))
	require.NoError(t, err)
	require.NotNil(t, resp.EncryptionPublicKey)
	require.Equal(t, testBackupRecipient, *resp.EncryptionPublicKey)

	stored := storedEncryptionKey(t, db)
	require.NotNil(t, stored)
	require.Equal(t, testBackupRecipient, *stored)
}

func TestConfigureBackupWithoutKeyStoresNull(t *testing.T) {
	service, db := newBackupEncryptionService(t)

	resp, err := configureBackupForTest(t, service, nil)
	require.NoError(t, err)
	require.Nil(t, resp.EncryptionPublicKey)
	require.Nil(t, storedEncryptionKey(t, db))
}

func TestConfigureBackupOmittedKeyKeepsStoredKey(t *testing.T) {
	// A client that predates the field sends no key at all. That must not
	// switch encryption off.
	service, db := newBackupEncryptionService(t)
	_, err := configureBackupForTest(t, service, strPtr(testBackupRecipient))
	require.NoError(t, err)

	resp, err := configureBackupForTest(t, service, nil)
	require.NoError(t, err)
	require.NotNil(t, resp.EncryptionPublicKey)
	require.Equal(t, testBackupRecipient, *resp.EncryptionPublicKey)

	stored := storedEncryptionKey(t, db)
	require.NotNil(t, stored)
	require.Equal(t, testBackupRecipient, *stored)
}

func TestConfigureBackupEmptyKeyClearsStoredKey(t *testing.T) {
	service, db := newBackupEncryptionService(t)
	_, err := configureBackupForTest(t, service, strPtr(testBackupRecipient))
	require.NoError(t, err)

	resp, err := configureBackupForTest(t, service, strPtr("   "))
	require.NoError(t, err)
	require.Nil(t, resp.EncryptionPublicKey)
	require.Nil(t, storedEncryptionKey(t, db))
}

func TestConfigureBackupRejectsInvalidEncryptionKey(t *testing.T) {
	cases := map[string]string{
		"not an age key":   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA",
		"secret key":       "AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
		"one char changed": "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj3",
		"shell characters": "age1$(touch /tmp/x)",
	}
	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			service, db := newBackupEncryptionService(t)
			_, err := configureBackupForTest(t, service, strPtr(key))
			require.ErrorContains(t, err, "age public key")

			var count int64
			require.NoError(t, db.Model(&models.DatabaseBackup{}).Count(&count).Error)
			require.Zero(t, count, "an invalid key must not create a backup config")
		})
	}
}

func TestRestoreRefusesEncryptedRun(t *testing.T) {
	service, db := newBackupEncryptionService(t)
	resp, err := configureBackupForTest(t, service, strPtr(testBackupRecipient))
	require.NoError(t, err)

	objectKey := "customers/2026-12-03/run-enc.sql.gz.age"
	run := models.DatabaseBackupRun{BackupID: resp.ID, Status: "success", ObjectKey: &objectKey}
	run.ID = "run-enc"
	require.NoError(t, db.Create(&run).Error)

	err = service.Restore(
		context.Background(), encDatabaseID, encProjectID, encServerID, encTeamID, "user-enc",
		&dto.RestoreBackupRequest{RunID: run.ID},
	)
	require.ErrorContains(t, err, "encrypted")
}
