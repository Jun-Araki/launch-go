package jobs

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

func TestBackupRunRecordsActualDumpNamespaceBeforeExecution(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(map[bool]string{false: "scheduled", true: "manual"}[manual], func(t *testing.T) {
			fixture := newBackupExecutionFixture(t, manual)
			require.NoError(t, fixture.db.Model(&models.Database{}).Where("id = ?", fixture.job.Payload.DatabaseID).Update("engine", dockertypes.DatabaseEngineMongo).Error)
			require.NoError(t, fixture.db.Model(&models.DatabaseBackup{}).Where("id = ?", fixture.backupID).Update("database_name", "analytics").Error)
			require.NoError(t, fixture.job.Handle(context.Background()))
			var run models.DatabaseBackupRun
			require.NoError(t, fixture.db.First(&run, "id = ?", fixture.job.runID).Error)
			require.NotNil(t, run.SourceDatabase)
			require.Equal(t, "analytics", *run.SourceDatabase)
			require.Contains(t, fixture.dispatcher.GetExecution(0).Script, "--db=analytics")
		})
	}
}

func TestBackupSourceRemainsImmutableAcrossConfigChanges(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)
	require.NoError(t, fixture.db.Model(&models.DatabaseBackupRun{}).Where("id = ?", fixture.runID).Update("status", "running").Error)
	var run models.DatabaseBackupRun
	require.NoError(t, fixture.db.First(&run, "id = ?", fixture.runID).Error)
	source, err := fixture.job.captureSourceDatabase(context.Background(), &run, "production")
	require.NoError(t, err)
	require.Equal(t, "production", source)
	// A retry reloads the run but observes a newer backup configuration.
	require.NoError(t, fixture.db.First(&run, "id = ?", fixture.runID).Error)
	source, err = fixture.job.captureSourceDatabase(context.Background(), &run, "changed-settings")
	require.NoError(t, err)
	require.Equal(t, "production", source)
}

func TestBackupDoesNotExecuteWhenSourceCannotBeRecorded(t *testing.T) {
	fixture := newBackupExecutionFixture(t, true)
	require.NoError(t, fixture.db.Callback().Update().Before("gorm:update").Register("reject_source_metadata", func(tx *gorm.DB) {
		updates, _ := tx.Statement.Dest.(map[string]interface{})
		if _, exists := updates["source_database"]; exists {
			tx.AddError(errors.New("source metadata unavailable"))
		}
	}))
	err := fixture.job.Handle(context.Background())
	require.ErrorContains(t, err, "record backup source database")
	require.Zero(t, fixture.dispatcher.ExecutionCount())
}

func TestBackupSourceReusesConcurrentCapture(t *testing.T) {
	for _, savedSource := range []string{"original-database", ""} {
		t.Run("source="+savedSource, func(t *testing.T) {
			fixture := newBackupExecutionFixture(t, true)
			require.NoError(t, fixture.db.Model(&models.DatabaseBackupRun{}).Where("id = ?", fixture.runID).Update("status", "running").Error)
			var staleRun models.DatabaseBackupRun
			require.NoError(t, fixture.db.First(&staleRun, "id = ?", fixture.runID).Error)
			require.Nil(t, staleRun.SourceDatabase)

			// Another attempt captures the source after this one loads the row.
			// An explicitly recorded empty namespace must also remain immutable.
			require.NoError(t, fixture.db.Model(&models.DatabaseBackupRun{}).Where("id = ?", fixture.runID).Update("source_database", savedSource).Error)
			source, err := fixture.job.captureSourceDatabase(context.Background(), &staleRun, "changed-settings")
			require.NoError(t, err)
			require.Equal(t, savedSource, source)
			require.NotNil(t, staleRun.SourceDatabase)
			require.Equal(t, savedSource, *staleRun.SourceDatabase)

			var persisted models.DatabaseBackupRun
			require.NoError(t, fixture.db.First(&persisted, "id = ?", fixture.runID).Error)
			require.NotNil(t, persisted.SourceDatabase)
			require.Equal(t, savedSource, *persisted.SourceDatabase)
		})
	}
}

func TestBackupSourceCaptureRacesPreventExecution(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trigger    string
		errMessage string
		deleted    bool
		status     string
	}{
		{
			name: "metadata write ignored", trigger: "SELECT RAISE(IGNORE);",
			errMessage: "backup source could not be recorded", status: "running",
		},
		{
			name:       "run deleted before capture",
			trigger:    "DELETE FROM docker_database_backup_runs WHERE id = OLD.id; SELECT RAISE(IGNORE);",
			errMessage: "record backup source database", deleted: true,
		},
		{
			name:    "run becomes terminal before capture",
			trigger: "UPDATE docker_database_backup_runs SET status = 'failed' WHERE id = OLD.id; SELECT RAISE(IGNORE);",
			status:  "failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newBackupExecutionFixture(t, true)
			// Apply the competing database change immediately before the source
			// write, after the worker has claimed and loaded the running attempt.
			require.NoError(t, fixture.db.Exec(`
				CREATE TRIGGER change_run_before_source
				BEFORE UPDATE OF source_database ON docker_database_backup_runs
				BEGIN `+tc.trigger+` END
			`).Error)

			err := fixture.job.Handle(context.Background())
			if tc.errMessage == "" {
				require.NoError(t, err, "a terminal attempt must be skipped")
			} else {
				require.ErrorContains(t, err, tc.errMessage)
			}
			require.Zero(t, fixture.dispatcher.ExecutionCount())

			var persisted models.DatabaseBackupRun
			readErr := fixture.db.First(&persisted, "id = ?", fixture.runID).Error
			if tc.deleted {
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
				require.ErrorIs(t, readErr, gorm.ErrRecordNotFound)
			} else {
				require.NoError(t, readErr)
				require.Equal(t, tc.status, persisted.Status)
				require.Nil(t, persisted.SourceDatabase)
			}
		})
	}
}
