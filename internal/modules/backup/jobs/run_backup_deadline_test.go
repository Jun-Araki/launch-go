package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	backupmodels "github.com/kkz6/launch-go/internal/modules/backup/models"
	backuptypes "github.com/kkz6/launch-go/internal/modules/backup/types"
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
func TestRunManualBackupJobRecordsFailureAfterJobDeadline(t *testing.T) {
	f := newManualBackupFixture(t)
	run := createManualBackupRun(t, f, backuptypes.BackupJobStatusPending)
	recorder := &manualBackupBroadcast{}
	f.deps.Broadcaster = recorder
	job := &RunManualBackupJob{
		Deps: f.deps,
		Payload: RunManualBackupPayload{
			ServerID: f.serverID,
			BackupID: f.backupID,
			TeamID:   f.teamID,
			JobID:    run.ID,
		},
	}
	ctx := expiredJobContext(t)

	handleErr := job.Handle(ctx)
	require.ErrorIs(t, handleErr, context.DeadlineExceeded)
	job.Failed(ctx, handleErr)

	var persisted backupmodels.BackupJob
	require.NoError(t, f.db.First(&persisted, "id = ?", run.ID).Error)
	require.Equal(t, backuptypes.BackupJobStatusFailed, persisted.Status)
	require.NotNil(t, persisted.Error)
	require.Contains(t, *persisted.Error, context.DeadlineExceeded.Error())
	require.Equal(t, "backup.run.failed", recorder.event)
	require.Equal(t, run.ID, recorder.data["job_id"])
}

// A backup may run for up to an hour. A schedule tighter than that must not
// start a second backup of the same server while the first is still going.
func TestPollDueBackupsSkipsBackupWithRunInProgress(t *testing.T) {
	now := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	for _, status := range []backuptypes.BackupJobStatus{
		backuptypes.BackupJobStatusPending,
		backuptypes.BackupJobStatusRunning,
	} {
		t.Run(string(status), func(t *testing.T) {
			db, deps := newScheduledBackupPollerFixture(t)
			backup := createScheduledBackup(t, db, "backup-due", "0 0 * * *", true)
			inProgress := &backupmodels.BackupJob{
				Status:            status,
				BackupID:          backup.ID,
				StorageProviderID: backup.StorageProviderID,
			}
			inProgress.TeamID = backup.TeamID
			createdAt := now.Add(-40 * time.Minute)
			inProgress.CreatedAt = &createdAt
			require.NoError(t, db.Create(inProgress).Error)

			enqueued := 0
			job := &PollDueBackupsJob{
				Deps: deps,
				now:  func() time.Time { return now },
				enqueue: func(*asynq.Task, ...asynq.Option) (*asynq.TaskInfo, error) {
					enqueued++
					return &asynq.TaskInfo{ID: "queued"}, nil
				},
			}

			require.NoError(t, job.Handle(context.Background()))
			require.Zero(t, enqueued)
			var count int64
			require.NoError(t, db.Model(&backupmodels.BackupJob{}).Count(&count).Error)
			require.Equal(t, int64(1), count, "a skipped tick must not leave a run row behind")
		})
	}
}

// A run left on "running" by a lost worker must not block the schedule for
// good: once it is older than the job timeout it no longer counts. Finished
// and failed runs never count.
func TestPollDueBackupsDispatchesPastFinishedAndAbandonedRuns(t *testing.T) {
	now := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	db, deps := newScheduledBackupPollerFixture(t)
	backup := createScheduledBackup(t, db, "backup-due", "0 0 * * *", true)
	for _, row := range []struct {
		status    backuptypes.BackupJobStatus
		createdAt time.Time
	}{
		{backuptypes.BackupJobStatusRunning, now.Add(-runBackupJobTimeout - time.Minute)},
		{backuptypes.BackupJobStatusFinished, now.Add(-5 * time.Minute)},
		{backuptypes.BackupJobStatusFailed, now.Add(-5 * time.Minute)},
	} {
		earlier := &backupmodels.BackupJob{
			Status:            row.status,
			BackupID:          backup.ID,
			StorageProviderID: backup.StorageProviderID,
		}
		earlier.TeamID = backup.TeamID
		createdAt := row.createdAt
		earlier.CreatedAt = &createdAt
		require.NoError(t, db.Create(earlier).Error)
	}

	enqueued := 0
	job := &PollDueBackupsJob{
		Deps: deps,
		now:  func() time.Time { return now },
		enqueue: func(*asynq.Task, ...asynq.Option) (*asynq.TaskInfo, error) {
			enqueued++
			return &asynq.TaskInfo{ID: "queued"}, nil
		},
	}

	require.NoError(t, job.Handle(context.Background()))
	require.Equal(t, 1, enqueued)
}

func TestPollDueBackupsSkipsWhenInProgressCheckFails(t *testing.T) {
	now := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	db, deps := newScheduledBackupPollerFixture(t)
	backup := createScheduledBackup(t, db, "backup-due", "0 0 * * *", true)
	require.NoError(t, db.Migrator().DropTable(&backupmodels.BackupJob{}))

	enqueued := 0
	job := &PollDueBackupsJob{
		Deps: deps,
		now:  func() time.Time { return now },
		enqueue: func(*asynq.Task, ...asynq.Option) (*asynq.TaskInfo, error) {
			enqueued++
			return &asynq.TaskInfo{ID: "queued"}, nil
		},
	}

	require.NoError(t, job.Handle(context.Background()))
	require.Zero(t, enqueued, backup.ID)
}
