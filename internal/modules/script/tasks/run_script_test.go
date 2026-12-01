package tasks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRunScriptUsesActionName(t *testing.T) {
	t.Parallel()

	task := RunScript(RunScriptConfig{
		Name:    "Run Database Maintenance",
		Content: "echo done",
	})

	require.Equal(t, "Run Database Maintenance", task.Name())
}

func TestRunScriptUsesDefaultName(t *testing.T) {
	t.Parallel()

	task := RunScript(RunScriptConfig{Content: "echo done"})

	require.Equal(t, "Run Script", task.Name())
}

func TestRunScriptElevatesProviderLoginAndPreservesShellContent(t *testing.T) {
	// Fake sudo asserts the noninteractive invocation, then runs the real Bash
	// payload locally. No SSH or actual privilege escalation is involved.
	directory := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(directory, "sudo"), []byte("#!/bin/sh\n[ \"$1\" = '-n' ] && [ \"$2\" = '--' ] || exit 91\nshift 2\nexport TEST_EFFECTIVE_UID=0\nexec \"$@\"\n"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "id"), []byte("#!/bin/sh\necho \"${TEST_EFFECTIVE_UID:-1000}\"\n"), 0755))
	content := "#" + strings.Repeat("x", 256*1024) + "\r\n" + "printf '%s' 'quoted $HOME `literal` \"double\"'\nexit 7"
	task := RunScript(RunScriptConfig{Content: content, ElevatePrivileges: true})
	path := filepath.Join(directory, "run.sh")
	require.NoError(t, os.WriteFile(path, []byte(task.Script()), 0700))
	cmd := exec.Command("bash", path)
	cmd.Env = append(os.Environ(), "PATH="+directory+":"+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 7, exit.ExitCode())
	require.Equal(t, "quoted $HOME `literal` \"double\"", string(output))
	localTask := RunScript(RunScriptConfig{Content: content})
	require.Equal(t, strings.ReplaceAll(content, "\r\n", "\n"), localTask.Script())
}
