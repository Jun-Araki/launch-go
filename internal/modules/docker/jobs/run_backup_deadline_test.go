package jobs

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
	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockerrepos "github.com/kkz6/launch-go/internal/modules/docker/repositories"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

func expiredJobContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	return ctx
}

// When the queue job's deadline is what stops a backup, the job's context is
// already cancelled by the time the failure is recorded. The run must still
// reach "failed", otherwise it stays on "running" and no failure event fires.
func TestRunBackupJobRecordsFailureAfterJobDeadline(t *testing.T) {
	t.Run("failure path inside Handle", func(t *testing.T) {
		fixture := newBackupExecutionFixture(t, true)

		persisted, err := fixture.job.recordFailure(
			expiredJobContext(t), fixture.backupID, fixture.runID, context.DeadlineExceeded.Error(),
		)
		require.NoError(t, err)
		require.True(t, persisted)

		var run dockermodels.DatabaseBackupRun
		require.NoError(t, fixture.db.First(&run, "id = ?", fixture.runID).Error)
		require.Equal(t, "failed", run.Status)
		require.NotNil(t, run.FinishedAt)
	})

	t.Run("framework fallback after Handle returns", func(t *testing.T) {
		fixture := newBackupExecutionFixture(t, true)
		ctx := expiredJobContext(t)

		handleErr := fixture.job.Handle(ctx)
		require.ErrorIs(t, handleErr, context.DeadlineExceeded)
		fixture.job.Failed(ctx, handleErr)

		var run dockermodels.DatabaseBackupRun
		require.NoError(t, fixture.db.First(&run, "id = ?", fixture.runID).Error)
		require.Equal(t, "failed", run.Status)
		require.NotNil(t, run.Error)
		require.Contains(t, *run.Error, context.DeadlineExceeded.Error())

		failedEvents := 0
		for _, call := range fixture.recorder.calls {
			if call.event == "docker.database.backup.run.failed" {
				failedEvents++
			}
		}
		require.Equal(t, 1, failedEvents)
	})
}

func newBackupPollerFixture(t *testing.T) (*gorm.DB, *PollDueBackupsJob, *dockermodels.DatabaseBackup) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&dockermodels.Database{},
		&dockermodels.DatabaseBackup{},
		&dockermodels.DatabaseBackupRun{},
	))

	everyMinute := "* * * * *"
	backup := &dockermodels.DatabaseBackup{
		DatabaseID:        "database-01",
		StorageProviderID: 1,
		Enabled:           true,
		CronSchedule:      &everyMinute,
	}
	backup.ID = "backup-01"
	backup.TeamID = "team-01"
	require.NoError(t, db.Create(backup).Error)

	database := &dockermodels.Database{ProjectID: "project-01", Name: "customers"}
	database.ID = backup.DatabaseID
	database.TeamID = backup.TeamID
	database.ServerID = "server-01"
	require.NoError(t, db.Create(database).Error)

	queueClient := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = queueClient.Close() })

	nopLogger := zerolog.Nop()
	job := &PollDueBackupsJob{Deps: &JobDeps{
		Deps:  &pkgjobs.Deps{DB: db, Logger: &nopLogger, Queue: queueClient},
		Repos: dockerrepos.NewRegistry(db),
	}}
	return db, job, backup
}

func queuedRunBackupTasks(t *testing.T, job *PollDueBackupsJob) int {
	t.Helper()
	queues, err := job.Deps.Queue.Inspector().Queues()
	require.NoError(t, err)
	count := 0
	for _, name := range queues {
		pending, err := job.Deps.Queue.Inspector().ListPendingTasks(name)
		require.NoError(t, err)
		for _, task := range pending {
			if task.Type == TypeRunBackup {
				count++
			}
		}
	}
	return count
}

// A dump may run for up to an hour. A schedule tighter than that must not
// start a second dump of the same database while the first is still going.
func TestPollDueBackupsSkipsBackupWithRunInProgress(t *testing.T) {
	for _, status := range []string{"triggered", "running"} {
		t.Run(status, func(t *testing.T) {
			db, job, backup := newBackupPollerFixture(t)
			startedAt := time.Now().UTC().Add(-40 * time.Minute)
			run := &dockermodels.DatabaseBackupRun{BackupID: backup.ID, Status: status, StartedAt: &startedAt}
			run.ID = "run-in-progress"
			require.NoError(t, db.Create(run).Error)

			require.NoError(t, job.Handle(context.Background()))
			require.Zero(t, queuedRunBackupTasks(t, job))
		})
	}
}

// A run left on "running" by a lost worker must not block the schedule for
// good, and finished runs never count.
func TestPollDueBackupsDispatchesPastFinishedAndAbandonedRuns(t *testing.T) {
	db, job, backup := newBackupPollerFixture(t)
	abandonedAt := time.Now().UTC().Add(-runBackupJobTimeout - time.Minute)
	recentAt := time.Now().UTC().Add(-5 * time.Minute)
	for id, row := range map[string]dockermodels.DatabaseBackupRun{
		"abandoned": {BackupID: backup.ID, Status: "running", StartedAt: &abandonedAt},
		"finished":  {BackupID: backup.ID, Status: "success", StartedAt: &recentAt},
	} {
		row.ID = id
		require.NoError(t, db.Create(&row).Error)
	}

	require.NoError(t, job.Handle(context.Background()))
	require.Equal(t, 1, queuedRunBackupTasks(t, job))
}

func TestPollDueBackupsSkipsWhenInProgressCheckFails(t *testing.T) {
	db, job, _ := newBackupPollerFixture(t)
	require.NoError(t, db.Migrator().DropTable(&dockermodels.DatabaseBackupRun{}))

	require.NoError(t, job.Handle(context.Background()))
	require.Zero(t, queuedRunBackupTasks(t, job))
}

// A run left on "running" by a lost worker must not block the schedule for
// good: once it is older than the job timeout it no longer counts.
func TestBackupRunHasActiveSinceIgnoresFinishedAndAbandonedRuns(t *testing.T) {
	db, job, backup := newBackupPollerFixture(t)
	repo := job.Deps.Repos.BackupRun()
	since := time.Now().UTC().Add(-runBackupJobTimeout)

	active, err := repo.HasActiveSince(context.Background(), backup.ID, since)
	require.NoError(t, err)
	require.False(t, active, "no runs yet")

	abandonedAt := time.Now().UTC().Add(-runBackupJobTimeout - time.Minute)
	recentAt := time.Now().UTC().Add(-5 * time.Minute)
	for id, row := range map[string]dockermodels.DatabaseBackupRun{
		"abandoned":    {BackupID: backup.ID, Status: "running", StartedAt: &abandonedAt},
		"finished":     {BackupID: backup.ID, Status: "success", StartedAt: &recentAt},
		"failed":       {BackupID: backup.ID, Status: "failed", StartedAt: &recentAt},
		"other-backup": {BackupID: "backup-02", Status: "running", StartedAt: &recentAt},
	} {
		row.ID = id
		require.NoError(t, db.Create(&row).Error)
	}

	active, err = repo.HasActiveSince(context.Background(), backup.ID, since)
	require.NoError(t, err)
	require.False(t, active)

	// A queued manual run has no start time yet; its creation time counts.
	queued := dockermodels.DatabaseBackupRun{BackupID: backup.ID, Status: "triggered"}
	queued.ID = "queued"
	require.NoError(t, db.Create(&queued).Error)

	active, err = repo.HasActiveSince(context.Background(), backup.ID, since)
	require.NoError(t, err)
	require.True(t, active)
}
