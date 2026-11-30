package services

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLaravelLogPagesPreserveMultilineEntries(t *testing.T) {
	dir, run := laravelLogFixture(t)
	name := "laravel-2026-11-30.log"
	path := filepath.Join(dir, name)
	var content strings.Builder
	for i := 0; i < 53; i++ {
		fmt.Fprintf(&content, "[2026-11-30 13:28:%02d] production.INFO: entry %d\n", i, i)
	}
	header := "[2026-11-30 13:29:00] production.ERROR: Failure {\"request_at\":\"2026-11-30 13:28:59\"}\n\n[stacktrace]\n"
	stack := strings.Repeat("#1 Framework.php:42\n", 4000)
	latest := header + stack[:64*1024+10-len(header)]
	content.WriteString(latest)
	require.NoError(t, os.WriteFile(path, []byte(content.String()), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.log"), []byte("ignored"), 0600))

	page := requireLaravelLogPage(t, run("read", "", "", "", 0))
	require.Equal(t, []string{name}, page.Files)
	require.Equal(t, name, page.File)
	require.Len(t, page.Entries, 50)
	require.Equal(t, latest, page.Entries[0].Raw)
	require.Contains(t, page.Entries[1].Raw, "entry 52\n")
	require.Contains(t, page.Entries[49].Raw, "entry 4\n")
	require.NotEmpty(t, page.NextCursor)
	require.NotEmpty(t, page.Revision)
	unchanged := requireLaravelLogPage(t, run("read", "", "", page.Revision, 0))
	require.True(t, unchanged.Unchanged)
	require.Empty(t, unchanged.Entries)

	content.WriteString("\n[2026-11-30 13:29:01] production.NOTICE: a newer entry\n")
	require.NoError(t, os.WriteFile(path, []byte(content.String()), 0600))
	older := requireLaravelLogPage(t, run("read", name, page.NextCursor, "", 0))
	require.Len(t, older.Entries, 4)
	require.Contains(t, older.Entries[0].Raw, "entry 3\n")
	require.Contains(t, older.Entries[3].Raw, "entry 0\n")
	require.Empty(t, older.NextCursor)
	changed := requireLaravelLogPage(t, run("read", "", "", page.Revision, 0))
	require.False(t, changed.Unchanged)
	require.Contains(t, changed.Entries[0].Raw, "a newer entry")

	run("clear", name, "", "", 0)
	run("read", name, page.NextCursor, "", 49)
}

func TestLaravelLogClearKeepsFileAndRejectsOtherTargets(t *testing.T) {
	dir, run := laravelLogFixture(t)
	name := "laravel.log"
	path := filepath.Join(dir, name)
	other := filepath.Join(dir, "laravel-2026-11-29.log")
	require.NoError(t, os.WriteFile(path, []byte("selected log"), 0640))
	require.NoError(t, os.WriteFile(other, []byte("other log"), 0600))
	require.NoError(t, os.Symlink(other, filepath.Join(dir, "laravel-2026-11-28.log")))
	writer, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	defer writer.Close()
	before, err := writer.Stat()
	require.NoError(t, err)

	run("clear", "laravel-2026-11-28.log", "", "", 44)
	run("clear", "laravel-2026-11-27.log", "", "", 44)
	run("clear", "../laravel.log", "", "", 44)
	run("clear", name, "", "", 0)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, int64(0), after.Size())
	require.True(t, os.SameFile(before, after))
	require.Equal(t, before.Mode(), after.Mode())
	_, err = writer.WriteString("new entry\n")
	require.NoError(t, err)

	page := requireLaravelLogPage(t, run("read", name, "", "", 0))
	require.ElementsMatch(t, []string{name, filepath.Base(other)}, page.Files)
	require.Len(t, page.Entries, 1)
	require.Equal(t, "new entry\n", page.Entries[0].Raw)
	untouched, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "other log", string(untouched))
}

func laravelLogFixture(t *testing.T) (string, func(string, string, string, string, int) []byte) {
	t.Helper()
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("PHP CLI is required to verify the remote Laravel log reader")
	}
	dir := filepath.Join(t.TempDir(), "site's folder", "repository", "storage", "logs")
	require.NoError(t, os.MkdirAll(dir, 0700))
	return dir, func(action, name, cursor, revision string, exitCode int) []byte {
		t.Helper()
		command := buildLaravelLogCommand(php, dir, action, name, cursor, revision)
		output, err := exec.Command("sh", "-c", command).CombinedOutput()
		if exitCode == 0 {
			require.NoError(t, err, "%s", output)
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, exitCode, exit.ExitCode(), "%s", output)
		}
		return output
	}
}

func requireLaravelLogPage(t *testing.T, output []byte) *LaravelLogPage {
	t.Helper()
	page, err := decodeLaravelLogPage(output)
	require.NoError(t, err)
	return page
}
