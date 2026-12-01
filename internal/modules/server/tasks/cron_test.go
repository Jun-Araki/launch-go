package tasks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func cronTaskEnvironment(t *testing.T) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(bin, 0755))
	// Exercise the generated shell without requiring privileged ownership changes.
	require.NoError(t, os.WriteFile(filepath.Join(bin, "chown"), []byte("#!/bin/bash\nexit 0\n"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "install"), []byte("#!/bin/bash\nmkdir -p -- \"${@: -1}\"\n"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "runuser"), []byte("#!/bin/sh\n[ \"$1\" = -u ] && [ \"$3\" = -- ] || exit 90\nshift 3\nexec \"$@\"\n"), 0755))
	return dir, append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
}

func runCronTask(t *testing.T, script string, env []string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cron.sh")
	require.NoError(t, os.WriteFile(path, []byte(script), 0700))
	cmd := exec.Command("bash", path)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("shell output: %s", out)
	}
	return err
}

func TestCronScriptSnapshotPreservesLiteralContentAndCleansUp(t *testing.T) {
	dir, env := cronTaskEnvironment(t)
	marker := filepath.Join(dir, "must-not-run")
	body := "#!/bin/bash\nprintf '%s\\n' \"100% literal\"\n# CRONEOF\n# $(touch '" + marker + "')\ncat <<'CRONEOF'\nquote's and $variables\nCRONEOF"
	config := UploadCronConfig{
		Path: filepath.Join(dir, "cron-job"), Contents: "* * * * * root /bin/bash /script.sh",
		LogPath: filepath.Join(dir, "logs", "cron.log"), User: "root",
		ScriptPath: filepath.Join(dir, "scripts", "job.sh"), ScriptContent: body,
	}
	require.NoError(t, runCronTask(t, UploadCron(config).Script(), env))
	stored, err := os.ReadFile(config.ScriptPath)
	require.NoError(t, err)
	require.Equal(t, body+"\n", string(stored))
	_, err = os.Stat(marker)
	require.True(t, os.IsNotExist(err))
	cron, err := os.ReadFile(config.Path)
	require.NoError(t, err)
	require.Equal(t, config.Contents+"\n", string(cron))

	// Switching back to a command removes the previous installed snapshot.
	config.ScriptContent = ""
	config.Contents = "0 1 * * * root echo command"
	require.NoError(t, runCronTask(t, UploadCron(config).Script(), env))
	_, err = os.Stat(config.ScriptPath)
	require.True(t, os.IsNotExist(err))
	config.ScriptContent = body
	require.NoError(t, runCronTask(t, UploadCron(config).Script(), env))
	require.NoError(t, runCronTask(t, DeleteCron(DeleteCronConfig{Path: config.Path, ScriptPath: config.ScriptPath}).Script(), env))
	for _, path := range []string{config.Path, config.ScriptPath} {
		_, err = os.Stat(path)
		require.True(t, os.IsNotExist(err))
	}
}

func TestCronInvalidBashPreservesPreviousInstallation(t *testing.T) {
	dir, env := cronTaskEnvironment(t)
	config := UploadCronConfig{Path: filepath.Join(dir, "cron-job"), Contents: "* * * * * root /bin/bash /script.sh", LogPath: filepath.Join(dir, "cron.log"), User: "root", ScriptPath: filepath.Join(dir, "scripts", "job.sh"), ScriptContent: "echo original"}
	require.NoError(t, runCronTask(t, UploadCron(config).Script(), env))
	config.ScriptContent = "if then"
	config.Contents = "0 0 * * * root /bin/bash /script.sh"
	require.Error(t, runCronTask(t, UploadCron(config).Script(), env))
	body, err := os.ReadFile(config.ScriptPath)
	require.NoError(t, err)
	require.Equal(t, "echo original\n", string(body))
	cron, err := os.ReadFile(config.Path)
	require.NoError(t, err)
	require.Contains(t, string(cron), "* * * * * root")
}

func TestCronTasksElevateNonRootProviderLogin(t *testing.T) {
	dir, env := cronTaskEnvironment(t)
	// Exercise the noninteractive elevation wrapper without real sudo or SSH.
	marker := filepath.Join(dir, "sudo-calls")
	env = append(env, "CRON_TEST_SUDO_MARKER="+marker)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "sudo"), []byte(`#!/bin/bash
[ "$1" = '-n' ] && [ "$2" = '--' ] || exit 91
printf 'called\n' >> "$CRON_TEST_SUDO_MARKER"
shift 2
export TEST_EFFECTIVE_UID=0
exec "$@"
`), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "id"), []byte("#!/bin/sh\necho \"${TEST_EFFECTIVE_UID:-1000}\"\n"), 0755))
	config := UploadCronConfig{
		Path: filepath.Join(dir, "cron-job"), Contents: "* * * * * root /bin/bash /script.sh",
		LogPath: filepath.Join(dir, "cron.log"), User: "root",
		ScriptPath: filepath.Join(dir, "scripts", "job.sh"), ScriptContent: "#" + strings.Repeat("x", 256*1024) + "\n" + "printf '%s\\n' '$HOME 100% `literal`'",
		ElevatePrivileges: true,
	}
	require.NoError(t, runCronTask(t, UploadCron(config).Script(), env))
	body, err := os.ReadFile(config.ScriptPath)
	require.NoError(t, err)
	require.Equal(t, config.ScriptContent+"\n", string(body))
	// A remote syntax error must remain a failure through the sudo wrapper.
	config.ScriptContent = "if then"
	require.Error(t, runCronTask(t, UploadCron(config).Script(), env))
	require.NoError(t, runCronTask(t, DeleteCron(DeleteCronConfig{
		Path: config.Path, ScriptPath: config.ScriptPath, ElevatePrivileges: true,
	}).Script(), env))
	for _, path := range []string{config.Path, config.ScriptPath} {
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err))
	}
	calls, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "called\ncalled\ncalled\n", string(calls))
}
