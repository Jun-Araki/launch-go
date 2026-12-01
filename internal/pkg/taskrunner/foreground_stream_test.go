package taskrunner

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type foregroundFakeExit int

func (e foregroundFakeExit) Error() string   { return "remote command failed" }
func (e foregroundFakeExit) ExitStatus() int { return int(e) }

type foregroundFakeClient struct {
	dispatcherFakeSSHClient
	chunks    []string
	streamErr error
	command   string
}

func (c *foregroundFakeClient) RunWithOutput(_ context.Context, command string, output io.Writer) error {
	c.command = command
	for _, chunk := range c.chunks {
		if _, err := io.WriteString(output, chunk); err != nil {
			return err
		}
	}
	return c.streamErr
}

func TestForegroundStreamTreatsAllOutputAsData(t *testing.T) {
	for _, exitCode := range []int{0, 7, 124} {
		t.Run(strconv.Itoa(exitCode), func(t *testing.T) {
			client := &foregroundFakeClient{chunks: []string{"{\"type\":\"completed\"}\n", "::LAUNCH::exit_code::0\n", "no trailing newline"}}
			if exitCode != 0 {
				client.streamErr = foregroundFakeExit(exitCode)
			}
			var updates []string
			pending := NewPendingTask(dispatcherCoverageTask()).
				OnConnection(&Connection{Host: "example.test", User: "root", ScriptPath: "/tmp/launch scripts"}).
				OnOutput(func(output string) { updates = append(updates, output) })
			result, err := newDispatcherCoverageHarness(client).Run(context.Background(), pending)
			require.NoError(t, err)
			require.Equal(t, strings.Join(client.chunks, ""), result.Output)
			require.Equal(t, exitCode, result.ExitCode)
			require.Equal(t, exitCode == 124, result.TimedOut)
			require.Equal(t, result.Output, updates[len(updates)-1])
			require.Contains(t, client.command, "PIPESTATUS[0]")
			require.NotContains(t, client.command, "::LAUNCH::")
			require.Equal(t, 1, client.closeCount)
		})
	}
}

func TestForegroundStreamPreservesOutputOnConnectionFailure(t *testing.T) {
	client := &foregroundFakeClient{chunks: []string{"partial output"}, streamErr: errors.New("connection dropped")}
	pending := NewPendingTask(dispatcherCoverageTask()).OnConnection(&Connection{Host: "example.test"}).OnOutput(func(string) {})
	result, err := newDispatcherCoverageHarness(client).Run(context.Background(), pending)
	require.NoError(t, err)
	require.Equal(t, "partial output", result.Output)
	require.Equal(t, 1, result.ExitCode)
	require.ErrorContains(t, result.Error, "connection dropped")
}

func TestForegroundOutputBoundsMemoryAndKeepsSplitUTF8(t *testing.T) {
	output := &foregroundOutput{}
	_, err := output.Write([]byte("hello \xe2"))
	require.NoError(t, err)
	require.Equal(t, "hello ", output.snapshot())
	_, err = output.Write([]byte("\x9c\x93"))
	require.NoError(t, err)
	require.Equal(t, "hello ✓", output.finish())
	_, err = output.Write([]byte(strings.Repeat("a", maxForegroundOutput+10)))
	require.NoError(t, err)
	require.Equal(t, maxForegroundOutput, output.buffer.Len())
	require.Contains(t, output.finish(), "Output truncated")
}
