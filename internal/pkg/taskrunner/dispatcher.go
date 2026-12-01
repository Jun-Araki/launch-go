package taskrunner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/kkz6/launch-go/internal/pkg/launch/paths"

	"github.com/rs/zerolog"
)

// SimpleBroadcaster is a minimal interface for broadcasting.
// This is satisfied by broadcast.Broadcaster, broadcast.NopBroadcaster, and any
// other type that implements the Broadcast method.
// This minimal interface allows the taskrunner package to work independently
// while accepting any broadcaster from the broadcast package.
type SimpleBroadcaster interface {
	Broadcast(channel string, event string, data any)
}

// TaskDispatcher interface defines the contract for task dispatchers.
// Both Dispatcher and FakeDispatcher implement this interface.
type TaskDispatcher interface {
	Run(ctx context.Context, pt *PendingTask) (*TaskResult, error)
}

// dispatcherSSHClient captures the SSH operations used by Dispatcher. Keeping
// this boundary small makes task dispatch failure paths deterministic to test
// without changing the public SSH client API.
type dispatcherSSHClient interface {
	Run(ctx context.Context, command string) (*SSHCommandResult, error)
	Upload(ctx context.Context, content []byte, remotePath string, mode os.FileMode) error
	Download(ctx context.Context, remotePath string) ([]byte, error)
	Close() error
}

type monitorBackgroundTaskFunc func(
	ctx context.Context,
	conn *Connection,
	taskID string,
	pid string,
	taskMarkerHandler MarkerHandler,
	onUpdate func(output string, status string),
	onComplete func(result *StreamResult),
) error

// Dispatcher handles task execution
type Dispatcher struct {
	logger                *zerolog.Logger
	taskLogger            *zerolog.Logger
	ws                    SimpleBroadcaster
	streamMonitor         *StreamMonitor
	dial                  func(conn *Connection) (dispatcherSSHClient, error)
	createTemp            func(dir, pattern string) (*os.File, error)
	writeTempScript       func(file *os.File, script string) (int, error)
	commandContext        func(ctx context.Context, name string, arg ...string) *exec.Cmd
	monitorBackgroundTask monitorBackgroundTaskFunc
}

// DispatcherConfig holds configuration for the dispatcher
type DispatcherConfig struct {
	BroadcastInterval time.Duration   // How often to broadcast output updates
	TaskLogger        *zerolog.Logger // Optional file logger for task output
}

// NewDispatcher creates a new task dispatcher
func NewDispatcher(logger *zerolog.Logger, ws SimpleBroadcaster) *Dispatcher {
	return newConfiguredDispatcher(logger, ws, nil, NewStreamMonitor(logger, ws, nil))
}

// NewDispatcherWithTaskLogger creates a new task dispatcher with a file logger for task output
func NewDispatcherWithTaskLogger(logger *zerolog.Logger, ws SimpleBroadcaster, taskLogger *zerolog.Logger) *Dispatcher {
	return newConfiguredDispatcher(
		logger,
		ws,
		taskLogger,
		NewStreamMonitor(logger, ws, &StreamMonitorConfig{TaskLogger: taskLogger}),
	)
}

// NewDispatcherWithConfig creates a new dispatcher with configuration
func NewDispatcherWithConfig(logger *zerolog.Logger, ws SimpleBroadcaster, cfg *DispatcherConfig) *Dispatcher {
	var broadcastInterval time.Duration
	var taskLogger *zerolog.Logger

	if cfg != nil {
		broadcastInterval = cfg.BroadcastInterval
		taskLogger = cfg.TaskLogger
	}

	return newConfiguredDispatcher(
		logger,
		ws,
		taskLogger,
		NewStreamMonitor(logger, ws, &StreamMonitorConfig{
			BroadcastInterval: broadcastInterval,
			TaskLogger:        taskLogger,
		}),
	)
}

func newConfiguredDispatcher(
	logger *zerolog.Logger,
	ws SimpleBroadcaster,
	taskLogger *zerolog.Logger,
	streamMonitor *StreamMonitor,
) *Dispatcher {
	dispatcher := &Dispatcher{
		logger:          logger,
		taskLogger:      taskLogger,
		ws:              ws,
		streamMonitor:   streamMonitor,
		createTemp:      os.CreateTemp,
		writeTempScript: func(file *os.File, script string) (int, error) { return file.WriteString(script) },
		commandContext:  exec.CommandContext,
		dial: func(conn *Connection) (dispatcherSSHClient, error) {
			return conn.Dial()
		},
	}
	if streamMonitor != nil {
		dispatcher.monitorBackgroundTask = streamMonitor.MonitorBackgroundTask
	}
	return dispatcher
}

// GetStreamMonitor returns the stream monitor
func (d *Dispatcher) GetStreamMonitor() *StreamMonitor {
	return d.streamMonitor
}

// Run executes a pending task
func (d *Dispatcher) Run(ctx context.Context, pt *PendingTask) (*TaskResult, error) {
	if pt == nil || pt.Task == nil {
		return nil, fmt.Errorf("task is required")
	}

	pt.ensureTaskID()

	if pt.Connection != nil {
		return d.runRemote(ctx, pt)
	}
	return d.runLocal(ctx, pt)
}

// runLocal executes task on local machine
func (d *Dispatcher) runLocal(ctx context.Context, pt *PendingTask) (*TaskResult, error) {
	if err := validateTaskExecution(ctx, pt.Task); err != nil {
		return nil, err
	}
	script := pt.Task.Script()
	script, cleanupSecrets, err := prepareLocalSecrets(pt.Task, script)
	if err != nil {
		return nil, err
	}
	defer cleanupSecrets()

	// Create temp script file
	tmpFile, err := d.createTemp("", "task-*.sh")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpFile.Name())
	}()

	if _, err := d.writeTempScript(tmpFile, script); err != nil {
		return nil, fmt.Errorf("failed to write script: %w", err)
	}
	_ = tmpFile.Close()

	// Create context with timeout
	timeout := pt.Task.Timeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	startTime := time.Now()

	cmd := d.commandContext(ctx, "bash", tmpFile.Name())
	if err := validateTaskExecution(ctx, pt.Task); err != nil {
		return nil, err
	}
	output, err := cmd.CombinedOutput()

	result := &TaskResult{
		TaskID:     pt.TaskID,
		Output:     string(output),
		Duration:   time.Since(startTime),
		FinishedAt: time.Now(),
	}

	d.logTaskOutput(pt.TaskID, "local", result.Output)

	if ctx.Err() == context.DeadlineExceeded {
		result.TimedOut = true
		result.ExitCode = 124
		d.logTaskEvent(pt.TaskID, "local", "timeout")
		pt.Task.OnTimeout(ctx, result)
		return result, nil
	}

	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.Error = err
			result.ExitCode = 1
		}
		d.logTaskEvent(pt.TaskID, "local", fmt.Sprintf("failed (exit_code=%d)", result.ExitCode))
		pt.Task.OnFailed(ctx, result)
		return result, nil
	}

	d.logTaskEvent(pt.TaskID, "local", "finished")
	pt.Task.OnFinished(ctx, result)
	return result, nil
}

// runRemote executes task on remote server via SSH
func (d *Dispatcher) runRemote(ctx context.Context, pt *PendingTask) (*TaskResult, error) {
	script := pt.Task.Script()

	conn := pt.Connection

	d.logger.Debug().
		Str("task_id", pt.TaskID).
		Str("host", conn.Host).
		Msg("runRemote: connecting via SSH")

	// Create SSH client
	sshClient, err := d.dial(conn)
	if err != nil {
		return nil, fmt.Errorf("failed to connect: %w", err)
	}

	d.logger.Debug().
		Str("task_id", pt.TaskID).
		Msg("runRemote: SSH connected, creating script directory")

	taskDir := conn.GetScriptPath()
	taskPaths := paths.GetTaskPaths(taskDir, pt.TaskID)

	// Ensure script directory exists
	if _, err := sshClient.Run(ctx, fmt.Sprintf("mkdir -p %s", ShellQuote(taskDir))); err != nil {
		_ = sshClient.Close()
		return nil, fmt.Errorf("failed to create script directory: %w", err)
	}

	d.logger.Debug().
		Str("task_id", pt.TaskID).
		Str("script_path", taskPaths.Script).
		Msg("runRemote: uploading script")

	// Upload script
	if err := validateTaskExecution(ctx, pt.Task); err != nil {
		_ = sshClient.Close()
		return nil, err
	}
	script, cleanupSecrets, err := prepareRemoteSecrets(ctx, sshClient, pt.Task, taskDir, script)
	if err != nil {
		_ = sshClient.Close()
		return nil, err
	}
	if err := sshClient.Upload(ctx, []byte(script), taskPaths.Script, 0700); err != nil {
		cleanupSecrets()
		_ = sshClient.Close()
		return nil, fmt.Errorf("failed to upload script: %w", err)
	}
	if err := validateTaskExecution(ctx, pt.Task); err != nil {
		cleanupSecrets()
		_ = sshClient.Close()
		return nil, err
	}

	d.logger.Debug().
		Str("task_id", pt.TaskID).
		Bool("background", pt.Background).
		Msg("runRemote: script uploaded, starting execution")

	d.logTaskEvent(pt.TaskID, conn.Host, fmt.Sprintf("started task=%s background=%v", pt.Task.Name(), pt.Background))

	startTime := time.Now()

	if pt.Background {
		// For background tasks, the SSH client will be closed by runRemoteBackground
		// after starting the background process. A NEW connection will be created
		// by MonitorBackgroundTask for monitoring.
		result, err := d.runRemoteBackground(ctx, sshClient, pt, taskPaths, startTime)
		if err != nil {
			cleanupSecrets()
		}
		return result, err
	}

	// For foreground tasks, close SSH client when done
	defer sshClient.Close()
	defer cleanupSecrets()
	return d.runRemoteForeground(ctx, sshClient, pt, taskPaths, startTime)
}

func (d *Dispatcher) runRemoteForeground(
	ctx context.Context,
	client dispatcherSSHClient,
	pt *PendingTask,
	taskPaths paths.TaskPaths,
	startTime time.Time,
) (*TaskResult, error) {
	if client, ok := client.(foregroundOutputClient); ok && pt.GetOnOutput() != nil {
		return d.runRemoteForegroundStream(ctx, client, pt, taskPaths, startTime)
	}
	timeout := int(pt.Task.Timeout().Seconds())

	// Run with timeout and tee output
	command := fmt.Sprintf("timeout %ds bash %s 2>&1 | tee %s; exit ${PIPESTATUS[0]}",
		timeout, ShellQuote(taskPaths.Script), ShellQuote(taskPaths.Output))

	cmdResult, err := client.Run(ctx, command)

	result := &TaskResult{
		TaskID:     pt.TaskID,
		Duration:   time.Since(startTime),
		FinishedAt: time.Now(),
	}

	if cmdResult != nil {
		result.Output = cmdResult.Stdout + cmdResult.Stderr
		result.ExitCode = cmdResult.ExitCode
	}

	if err != nil {
		result.Error = err
	}

	d.logTaskOutput(pt.TaskID, pt.Connection.Host, result.Output)

	// Exit code 124 means timeout
	if result.ExitCode == 124 {
		result.TimedOut = true
		d.logTaskEvent(pt.TaskID, pt.Connection.Host, "timeout")
		pt.Task.OnTimeout(ctx, result)
		return result, nil
	}

	if result.ExitCode != 0 || result.Error != nil {
		d.logTaskEvent(pt.TaskID, pt.Connection.Host, fmt.Sprintf("failed (exit_code=%d)", result.ExitCode))
		pt.Task.OnFailed(ctx, result)
		return result, nil
	}

	d.logTaskEvent(pt.TaskID, pt.Connection.Host, "finished")
	pt.Task.OnFinished(ctx, result)
	return result, nil
}

func (d *Dispatcher) runRemoteBackground(
	ctx context.Context,
	client dispatcherSSHClient,
	pt *PendingTask,
	taskPaths paths.TaskPaths,
	startTime time.Time,
) (*TaskResult, error) {
	timeout := int(pt.Task.Timeout().Seconds())

	// Background execution with nohup
	// Write exit code to both a file AND append as marker to output for real-time streaming detection
	// Use stdbuf -oL for line buffering so markers are immediately visible to tail -f
	// Without this, stdout is fully buffered when redirected to a file, causing markers
	// to only appear when the buffer is full or the script completes.
	//
	// IMPORTANT: The outer "> /dev/null 2>&1" redirects nohup's own stdout/stderr to /dev/null.
	// Without this, the SSH session holds open waiting for the nohup child's inherited file
	// descriptors to close — which only happens when the script finishes. This causes
	// client.Run() to block for the entire script duration, delaying the monitor goroutine
	// and preventing real-time marker processing.
	// The script's actual output is already captured inside the bash -c via "> taskPaths.Output 2>&1".
	innerCommand := fmt.Sprintf(
		"stdbuf -oL timeout %ds bash %s > %s 2>&1; EXIT_CODE=$?; echo $EXIT_CODE > %s; echo \"::LAUNCH::exit_code::$EXIT_CODE\" >> %s",
		timeout, ShellQuote(taskPaths.Script), ShellQuote(taskPaths.Output), ShellQuote(taskPaths.ExitCode), ShellQuote(taskPaths.Output),
	)
	command := fmt.Sprintf("nohup bash -c %s > /dev/null 2>&1 & echo $!", ShellQuote(innerCommand))

	d.logger.Debug().
		Str("task_id", pt.TaskID).
		Str("command", command).
		Msg("runRemoteBackground: executing nohup command")

	cmdResult, err := client.Run(ctx, command)

	// Close the SSH client - we're done with it after starting the background process.
	// MonitorBackgroundTask will create its own NEW connection for monitoring.
	_ = client.Close()

	if err != nil {
		return nil, fmt.Errorf("failed to start background task: %w", err)
	}
	if cmdResult == nil {
		return nil, fmt.Errorf("failed to start background task: empty SSH response")
	}

	pid, err := normalizePID(cmdResult.Stdout)
	if err != nil {
		return nil, fmt.Errorf("failed to start background task: %w", err)
	}

	d.logger.Info().
		Str("task_id", pt.TaskID).
		Str("pid", pid).
		Str("output_file", taskPaths.Output).
		Msg("Background task started")

	// Start SSH streaming to monitor the task
	if d.streamMonitor == nil {
		// If no stream monitor, send immediate result to completion channel
		// to prevent the caller from blocking forever
		if ch := pt.GetCompletionChannel(); ch != nil {
			ch <- &TaskResult{
				TaskID:     pt.TaskID,
				Output:     fmt.Sprintf("Background task started with PID: %s (no monitoring)", pid),
				Duration:   time.Since(startTime),
				FinishedAt: time.Now(),
			}
		}
		return nil, nil
	}

	go func() {
		// Create a new context for streaming (don't use the original which may be cancelled)
		streamCtx, cancel := context.WithTimeout(context.Background(), pt.Task.Timeout()+time.Minute)
		defer cancel()

		d.logger.Info().
			Str("task_id", pt.TaskID).
			Str("pid", pid).
			Bool("has_OnOutput", pt.GetOnOutput() != nil).
			Msg("runRemoteBackground: starting MonitorBackgroundTask goroutine")

		err := d.monitorBackgroundTask(
			streamCtx,
			pt.Connection,
			pt.TaskID,
			pid,
			pt.GetMarkerHandler(),
			func(output string, status string) {
				if callback := pt.GetOnOutput(); callback != nil {
					callback(output)
				}
				pt.Task.OnOutput(output)
			},
			func(result *StreamResult) {
				taskResult := result.ToTaskResult()
				taskResult.Duration = time.Since(startTime)
				d.completeBackgroundTask(streamCtx, pt, taskResult)
			},
		)

		if err != nil {
			d.logger.Error().Err(err).Str("task_id", pt.TaskID).Msg("SSH streaming error")

			d.completeBackgroundTask(streamCtx, pt, &TaskResult{
				TaskID:     pt.TaskID,
				ExitCode:   1,
				Output:     fmt.Sprintf("SSH monitoring failed: %s", err),
				Duration:   time.Since(startTime),
				FinishedAt: time.Now(),
				Error:      err,
			})
		}
	}()

	// Return immediately - task will complete asynchronously
	// Return nil result to indicate the task is still running.
	// The actual result will be provided by MonitorBackgroundTask when the task completes.
	return nil, nil
}

func (d *Dispatcher) completeBackgroundTask(ctx context.Context, pt *PendingTask, result *TaskResult) {
	if ch := pt.GetCompletionChannel(); ch != nil {
		select {
		case ch <- result:
		default:
			// A completed monitor has already delivered the result.
		}
	}

	if result.TimedOut {
		pt.Task.OnTimeout(ctx, result)
		return
	}
	if result.IsSuccessful() {
		pt.Task.OnFinished(ctx, result)
		return
	}
	pt.Task.OnFailed(ctx, result)
}

// GetTaskOutput fetches output from a remote task
func (d *Dispatcher) GetTaskOutput(ctx context.Context, conn *Connection, taskID string) (string, error) {
	sshClient, err := d.dial(conn)
	if err != nil {
		return "", err
	}
	defer sshClient.Close()

	taskPaths := paths.GetTaskPaths(conn.GetScriptPath(), taskID)
	output, err := sshClient.Download(ctx, taskPaths.Output)
	if err != nil {
		return "", err
	}

	return string(output), nil
}

// CheckTaskStatus checks if a background task is still running
func (d *Dispatcher) CheckTaskStatus(ctx context.Context, conn *Connection, pid string) (bool, int, error) {
	pid, err := normalizePID(pid)
	if err != nil {
		return false, 0, err
	}

	sshClient, err := d.dial(conn)
	if err != nil {
		return false, 0, err
	}
	defer sshClient.Close()

	// Check if process is running
	result, err := sshClient.Run(ctx, fmt.Sprintf("ps -p %s -o pid= 2>/dev/null", pid))
	if err != nil || result == nil {
		return false, 0, err
	}
	isRunning := strings.TrimSpace(result.Stdout) != ""

	if isRunning {
		return true, 0, nil
	}

	// Process finished - try to get exit code from wait
	// This is tricky for background processes, typically need to store in file
	return false, 0, nil
}

func normalizePID(raw string) (string, error) {
	pid := strings.TrimSpace(raw)
	value, err := strconv.ParseUint(pid, 10, 64)
	if err != nil || value == 0 {
		return "", fmt.Errorf("invalid process ID %q", pid)
	}
	return pid, nil
}

// logTaskOutput writes task output lines to the file logger
func (d *Dispatcher) logTaskOutput(taskID, host, output string) {
	if d.taskLogger == nil {
		return
	}

	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		d.taskLogger.Debug().
			Str("task_id", taskID).
			Str("host", host).
			Msg(line)
	}
}

// logTaskEvent writes a task lifecycle event to the file logger
func (d *Dispatcher) logTaskEvent(taskID, host, event string) {
	if d.taskLogger == nil {
		return
	}

	d.taskLogger.Info().
		Str("task_id", taskID).
		Str("host", host).
		Msg(event)
}
