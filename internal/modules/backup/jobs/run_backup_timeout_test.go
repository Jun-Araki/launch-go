package jobs

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/backup/tasks"
)

// The queue job must outlive the backup task it runs. asynq cancels a job
// with no explicit timeout after 30 minutes, which is shorter than the backup
// task's own limit, so a long server backup was killed before it could finish.
func TestRunBackupTasksTimeoutCoversBackupTask(t *testing.T) {
	redis := miniredis.RunT(t)
	client := asynq.NewClient(asynq.RedisClientOpt{Addr: redis.Addr()})
	defer client.Close()

	backupTimeout := tasks.RunBackup(tasks.RunBackupConfig{}).Timeout()

	manual, err := NewRunManualBackupTask("server", "backup", "team", "job", nil)
	require.NoError(t, err)
	legacy, err := NewRunManualBackupTask("server", "backup", "team", "", nil)
	require.NoError(t, err)
	scheduled, err := NewRunScheduledBackupTask("server", "backup", "team", "job-2", time.Now())
	require.NoError(t, err)

	for name, task := range map[string]*asynq.Task{
		"manual": manual, "manual without job id": legacy, "scheduled": scheduled,
	} {
		info, err := client.Enqueue(task)
		require.NoError(t, err, name)
		require.Equal(t, runBackupJobTimeout, info.Timeout, name)
		require.Greater(t, info.Timeout, backupTimeout, name)
		require.Greater(t, info.Timeout, 30*time.Minute, name)
	}
}
