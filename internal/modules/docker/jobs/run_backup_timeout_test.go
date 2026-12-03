package jobs

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
)

// The queue job must outlive the dump task it runs. asynq cancels a job with
// no explicit timeout after 30 minutes, which is shorter than the dump task's
// own limit, so a long backup was killed before the task could finish.
func TestNewRunBackupTaskTimeoutCoversDumpTask(t *testing.T) {
	redis := miniredis.RunT(t)
	client := asynq.NewClient(asynq.RedisClientOpt{Addr: redis.Addr()})
	defer client.Close()

	dumpTimeout := tasks.RunBackup(tasks.BackupRunConfig{}).Timeout()

	for _, runID := range []string{"run", ""} {
		task, err := NewRunBackupTask("backup", "database", "project", "server", "team", runID, "schedule")
		require.NoError(t, err)

		info, err := client.Enqueue(task)
		require.NoError(t, err)
		require.Equal(t, runBackupJobTimeout, info.Timeout)
		require.Greater(t, info.Timeout, dumpTimeout)
		require.Greater(t, info.Timeout, 30*time.Minute)
	}
}
