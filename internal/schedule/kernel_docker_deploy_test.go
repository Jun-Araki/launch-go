package schedule

import (
	"testing"

	"github.com/stretchr/testify/require"

	dockerjobs "github.com/kkz6/launch-go/internal/modules/docker/jobs"
)

func TestStrandedDeployReaperIsRegistered(t *testing.T) {
	for _, task := range GetScheduledTasks() {
		if task.Name != "docker-reap-stranded-deploys" {
			continue
		}
		require.Equal(t, "*/5 * * * *", task.CronSpec)
		require.NotNil(t, task.Task)
		require.Equal(t, dockerjobs.TypeReapStrandedDeploys, task.Task.Type())
		return
	}
	t.Fatal("stranded deploy reaper is not registered")
}
