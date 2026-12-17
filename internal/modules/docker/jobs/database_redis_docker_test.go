package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// This test runs RunDatabaseJob end to end against a real Redis in
// docker: the job reads the row, renders the script, the script runs,
// and the job writes the outcome back. Only the transport is replaced —
// the script runs in a local bash instead of over SSH. Opt-in:
//
//	LAUNCH_REDIS_DOCKER_TEST=1 go test -run TestRunDatabaseJobAgainstRealRedis ./internal/modules/docker/jobs/

// scriptRunningDispatcher runs each task's script locally and hands the
// real output and exit code to the job.
type scriptRunningDispatcher struct {
	*taskrunner.FakeDispatcher
}

func (d *scriptRunningDispatcher) Run(ctx context.Context, pt *taskrunner.PendingTask) (*taskrunner.TaskResult, error) {
	cmd := exec.CommandContext(ctx, "bash", "-s")
	cmd.Stdin = strings.NewReader(pt.Task.Script())
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		exitCode = 1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}
	d.FakeDispatcher.DefaultResult = &taskrunner.TaskResult{ExitCode: exitCode, Output: string(out)}
	return d.FakeDispatcher.Run(ctx, pt)
}

func TestRunDatabaseJobAgainstRealRedis(t *testing.T) {
	if os.Getenv("LAUNCH_REDIS_DOCKER_TEST") == "" {
		t.Skip("set LAUNCH_REDIS_DOCKER_TEST=1 to run against a real Redis in docker")
	}
	const password = "pw"
	fixture := newAOFJobFixture(t, nil)
	dispatcher := &scriptRunningDispatcher{FakeDispatcher: fixture.dispatcher}
	fixture.deps.Deps.Dispatcher = dispatcher
	fixture.deps.TaskRunnerDeps.Dispatcher = dispatcher

	// A project name of its own keeps the container apart from anything
	// else on this docker host. A pinned tag keeps the test off `latest`.
	projectName := fmt.Sprintf("aoftest%d", time.Now().UnixNano())
	require.NoError(t, fixture.db.Model(&dockermodels.Project{}).
		Where("id = ?", aofJobProjectID).Update("name", projectName).Error)
	require.NoError(t, fixture.db.Model(&dockermodels.Database{}).
		Where("id = ?", aofJobDatabaseID).Update("image_tag", "redis:7").Error)
	container := tasks.DatabaseContainerName(tasks.SlugFromName(projectName), tasks.SlugFromName("queue"))
	volume := tasks.DatabaseVolumeName(aofJobDatabaseID)
	_ = exec.Command("docker", "network", "create", "launch-network").Run()
	cleanup := func() {
		_ = exec.Command("docker", "rm", "-f", container).Run()
		_ = exec.Command("docker", "volume", "rm", volume).Run()
	}
	cleanup()
	t.Cleanup(cleanup)

	redis := func(args ...string) string {
		t.Helper()
		full := append([]string{"exec", "-e", "REDISCLI_AUTH=" + password, container, "redis-cli"}, args...)
		out, err := exec.Command("docker", full...).CombinedOutput()
		require.NoError(t, err, string(out))
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return strings.TrimSpace(lines[len(lines)-1])
	}
	setStored := func(column string, value any) {
		t.Helper()
		require.NoError(t, fixture.db.Model(&dockermodels.Database{}).
			Where("id = ?", aofJobDatabaseID).Update(column, value).Error)
	}

	// First run: a Redis whose setting was never chosen.
	fixture.run(t, nil)
	require.Equal(t, dockertypes.ApplicationStatusRunning, fixture.stored(t).Status)
	require.Eventually(t, func() bool {
		out, _ := exec.Command("docker", "exec", "-e", "REDISCLI_AUTH="+password,
			container, "redis-cli", "PING").CombinedOutput()
		return strings.TrimSpace(string(out)) == "PONG"
	}, 30*time.Second, 200*time.Millisecond)
	require.Equal(t, "OK", redis("SET", "kept", "value"))
	require.Equal(t, "no", redis("CONFIG", "GET", "appendonly"))

	// The toggle stores true and queues the run with the previous state.
	setStored("build_config", dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: true})
	fixture.run(t, &RedisAppendOnlyState{})
	row := fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	require.True(t, dockertypes.RedisAppendOnlyEnabled(row.BuildConfig))
	require.Equal(t, "yes", redis("CONFIG", "GET", "appendonly"))
	require.Equal(t, "value", redis("GET", "kept"))

	// Turning it off while Redis cannot be asked: the stored password is
	// wrong, so the script cannot read the mode and stops. The job must
	// leave the database running and put the setting back to true.
	idBefore, err := exec.Command("docker", "inspect", "--format", "{{.Id}}", container).Output()
	require.NoError(t, err)
	setStored("credentials", dbtype.EncryptedString(`{"Username":"default","Password":"wrong"}`))
	setStored("build_config", dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false})
	fixture.recorder.calls = nil
	fixture.run(t, &RedisAppendOnlyState{Set: true, Enabled: true})
	row = fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	require.True(t, dockertypes.RedisAppendOnlyEnabled(row.BuildConfig))
	event := fixture.failedEvent(t)
	require.Equal(t, "running", event["status"])
	require.Contains(t, event["error"], "Could not read the persistence mode of the running Redis")
	idAfter, err := exec.Command("docker", "inspect", "--format", "{{.Id}}", container).Output()
	require.NoError(t, err)
	require.Equal(t, string(idBefore), string(idAfter))
	require.Equal(t, "yes", redis("CONFIG", "GET", "appendonly"))

	// With the right password the same request goes through.
	setStored("credentials", dbtype.EncryptedString(`{"Username":"default","Password":"`+password+`"}`))
	setStored("build_config", dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false})
	require.Equal(t, "OK", redis("SET", "late", "write"))
	fixture.run(t, &RedisAppendOnlyState{Set: true, Enabled: true})
	row = fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	enabled, set := dockertypes.RedisAppendOnlySetting(row.BuildConfig)
	require.True(t, set)
	require.False(t, enabled)
	require.Equal(t, "no", redis("CONFIG", "GET", "appendonly"))
	require.Equal(t, "value", redis("GET", "kept"))
	require.Equal(t, "write", redis("GET", "late"))
}
