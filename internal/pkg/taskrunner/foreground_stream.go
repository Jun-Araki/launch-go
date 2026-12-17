package taskrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kkz6/launch-go/internal/pkg/launch/paths"
)

// Foreground streaming is owned by the worker, never by an observing browser.
// The SSH exit status is authoritative: arbitrary stdout is not a control protocol.
type foregroundOutputClient interface {
	RunWithOutput(context.Context, string, io.Writer) error
}

const maxForegroundOutput = 10 << 20

type foregroundOutput struct {
	mu         sync.Mutex
	buffer     strings.Builder
	truncated  bool
	lastUpdate time.Time
	callback   func(string)
}

func (w *foregroundOutput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	size := len(data)
	remaining := maxForegroundOutput - w.buffer.Len()
	if len(data) > remaining {
		data = data[:remaining]
		w.truncated = true
	}
	_, _ = w.buffer.Write(data)
	if w.callback != nil && time.Since(w.lastUpdate) >= time.Second {
		w.callback(w.snapshot())
		w.lastUpdate = time.Now()
	}
	return size, nil
}

// Exclude a partial trailing UTF-8 character until its next chunk arrives, so
// incremental JSON output cannot replace part of an already emitted character.
func (w *foregroundOutput) snapshot() string {
	output := w.buffer.String()
	end := len(output)
	for start := end - 1; start >= 0 && start >= end-utf8.UTFMax; start-- {
		if utf8.RuneStart(output[start]) {
			if !utf8.FullRuneInString(output[start:]) {
				output = output[:start]
			}
			break
		}
	}
	output = strings.ToValidUTF8(output, "�")
	if w.truncated {
		output += "\n[Output truncated at 10 MiB]\n"
	}
	return output
}

func (w *foregroundOutput) finish() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	output := w.snapshot()
	if w.callback != nil {
		w.callback(output)
	}
	return output
}

func (d *Dispatcher) runRemoteForegroundStream(ctx context.Context, client foregroundOutputClient, pt *PendingTask, taskPaths paths.TaskPaths, started time.Time) (*TaskResult, error) {
	// Keep the remote timeout as well as a context deadline, so a lost worker
	// cannot leave the command running indefinitely on the server.
	runCtx, cancel := context.WithTimeout(ctx, pt.Task.Timeout()+time.Minute)
	defer cancel()
	inner := fmt.Sprintf("timeout %ds bash %s 2>&1 | tee %s; exit ${PIPESTATUS[0]}",
		int(pt.Task.Timeout().Seconds()), ShellQuote(taskPaths.Script), ShellQuote(taskPaths.Output))
	output := &foregroundOutput{callback: pt.GetOnOutput()}
	err := client.RunWithOutput(runCtx, "bash -c "+ShellQuote(inner), output)
	result := &TaskResult{TaskID: pt.TaskID, Output: output.finish(), Duration: time.Since(started), FinishedAt: time.Now()}
	if err != nil {
		var exit interface{ ExitStatus() int }
		if errors.As(err, &exit) {
			result.ExitCode = exit.ExitStatus()
		} else {
			result.Error = err
			result.ExitCode = 1
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || result.ExitCode == 124 {
		result.TimedOut = true
		result.ExitCode = 124
	}
	d.logTaskOutput(pt.TaskID, pt.Connection.Host, result.Output)
	if result.TimedOut {
		pt.Task.OnTimeout(ctx, result)
	} else if result.IsSuccessful() {
		pt.Task.OnFinished(ctx, result)
	} else {
		pt.Task.OnFailed(ctx, result)
	}
	return result, nil
}
