package tasks

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/hibiken/asynq"
	"github.com/oklog/ulid/v2"
	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/broadcast"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// TaskRunnerResult holds the result of a task execution.
type TaskRunnerResult struct {
	TaskModel  *models.Task
	TaskResult *taskrunner.TaskResult
	Error      error
}

// IsSuccessful returns true if the task completed successfully.
func (r *TaskRunnerResult) IsSuccessful() bool {
	if r.TaskResult != nil {
		return r.TaskResult.IsSuccessful()
	}
	if r.TaskModel != nil {
		return r.TaskModel.IsSuccessful()
	}
	return false
}

// GetOutput returns the task output.
func (r *TaskRunnerResult) GetOutput() string {
	if r.TaskResult != nil {
		return r.TaskResult.Output
	}
	if r.TaskModel != nil && !r.TaskModel.Output.IsEmpty() {
		return r.TaskModel.Output.String()
	}
	return ""
}

// GetExitCode returns the task exit code.
func (r *TaskRunnerResult) GetExitCode() int {
	if r.TaskResult != nil {
		return r.TaskResult.ExitCode
	}
	if r.TaskModel != nil && r.TaskModel.ExitCode != nil {
		return *r.TaskModel.ExitCode
	}
	return -1
}

// TaskRunner handles task execution on servers.
// Use the builder pattern to configure and execute tasks.
type TaskRunner struct {
	server           *models.Server
	task             taskrunner.Task
	db               *gorm.DB
	queue            *queue.Client
	dispatcher       taskrunner.TaskDispatcher
	logger           *zerolog.Logger
	broadcaster      broadcast.TeamBroadcaster
	notifier         taskrunner.NotifierService
	asRoot           bool
	username         string
	trackInDB        bool
	siteID           *string
	throwOnError     bool
	completionConfig *taskrunner.CompletionConfig
	markerHandler    taskrunner.MarkerHandler
	onTaskCreated    func(taskID string)
	preparedTaskID   string
}

// NewTaskRunner creates a new TaskRunner for a server.
func NewTaskRunner(server *models.Server, task taskrunner.Task) *TaskRunner {
	return &TaskRunner{
		server: server,
		task:   task,
	}
}

// OnTaskCreated registers a callback fired as soon as the tracked task
// row is created and before the SSH command runs.
// Requires TrackInDB(). Use it to surface the task ID to the caller
// mid-flight — e.g. persist it on a deployment/backup-run row and
// broadcast so the UI can open the live log stream (ServerLogViewer
// entity="task") WHILE the task runs, instead of only after it returns.
func (r *TaskRunner) OnTaskCreated(cb func(taskID string)) *TaskRunner {
	r.onTaskCreated = cb
	return r
}

// WithDB sets the database connection for task tracking.
func (r *TaskRunner) WithDB(db *gorm.DB) *TaskRunner {
	r.db = db
	return r
}

// WithDispatcher sets the task dispatcher.
func (r *TaskRunner) WithDispatcher(dispatcher taskrunner.TaskDispatcher) *TaskRunner {
	r.dispatcher = dispatcher
	return r
}

// WithQueue sets the queue client for dispatching completion jobs.
func (r *TaskRunner) WithQueue(q *queue.Client) *TaskRunner {
	r.queue = q
	return r
}

// WithLogger sets the logger.
func (r *TaskRunner) WithLogger(logger *zerolog.Logger) *TaskRunner {
	r.logger = logger
	return r
}

// WithBroadcaster sets the broadcaster for task events.
func (r *TaskRunner) WithBroadcaster(b broadcast.TeamBroadcaster) *TaskRunner {
	r.broadcaster = b
	return r
}

// WithNotifier sets the notifier service for sending notifications.
func (r *TaskRunner) WithNotifier(n taskrunner.NotifierService) *TaskRunner {
	r.notifier = n
	return r
}

// AsRoot sets the task to run as root.
func (r *TaskRunner) AsRoot() *TaskRunner {
	r.asRoot = true
	r.username = ""
	return r
}

// AsUser sets the task to run as a specific user.
func (r *TaskRunner) AsUser(username ...string) *TaskRunner {
	r.asRoot = false
	if len(username) > 0 && username[0] != "" {
		r.username = username[0]
	} else {
		r.username = r.server.GetUsername()
	}
	return r
}

// ForSite scopes the tracked task to a site as well as its server. Active
// Actions uses this to target the site rather than the server.
func (r *TaskRunner) ForSite(siteID string) *TaskRunner {
	if siteID != "" {
		r.siteID = &siteID
	}
	return r
}

// TrackInDB enables database tracking for the task.
func (r *TaskRunner) TrackInDB() *TaskRunner {
	r.trackInDB = true
	return r
}

// UsePreparedTask resumes a task row that was created before the queue job was
// dispatched. This keeps queued work visible in Active Actions and gives
// queue/preflight failures a durable log target.
func (r *TaskRunner) UsePreparedTask(taskID string) *TaskRunner {
	if taskID != "" {
		r.preparedTaskID = taskID
		r.trackInDB = true
	}
	return r
}

// Prepare creates and broadcasts a pending tracked task without starting the
// remote command. The returned ID should be carried in the queue payload and
// later supplied to UsePreparedTask.
func (r *TaskRunner) Prepare(ctx context.Context) (*models.Task, error) {
	if r.db == nil {
		return nil, fmt.Errorf("database required to prepare task")
	}
	if r.preparedTaskID != "" {
		return nil, fmt.Errorf("task %s is already prepared", r.preparedTaskID)
	}

	r.trackInDB = true
	taskModel, err := r.newTaskModel()
	if err != nil {
		return nil, fmt.Errorf("failed to create task model: %w", err)
	}
	if err := r.db.WithContext(ctx).Create(taskModel).Error; err != nil {
		return nil, fmt.Errorf("failed to create task model: %w", err)
	}
	r.broadcastTaskEvent("task.created", taskModel, "")
	r.preparedTaskID = taskModel.ID
	if r.onTaskCreated != nil {
		r.onTaskCreated(taskModel.ID)
	}
	return taskModel, nil
}

// WithoutTracking disables database tracking for internal probes that should
// not appear as user-facing actions.
func (r *TaskRunner) WithoutTracking() *TaskRunner {
	r.trackInDB = false
	return r
}

// ThrowOnError enables throwing errors on task failure.
func (r *TaskRunner) ThrowOnError() *TaskRunner {
	r.throwOnError = true
	return r
}

// Throw is an alias for ThrowOnError.
func (r *TaskRunner) Throw() *TaskRunner {
	return r.ThrowOnError()
}

// WithMarkerHandler sets a handler for processing output markers during task execution.
// Markers are structured output lines (e.g., ::LAUNCH::progress::50) that communicate
// task progress back to the application.
func (r *TaskRunner) WithMarkerHandler(handler taskrunner.MarkerHandler) *TaskRunner {
	r.markerHandler = handler
	return r
}

// OnComplete sets a job to dispatch when the task completes successfully.
func (r *TaskRunner) OnComplete(jobType string, payload any) *TaskRunner {
	jobRef, err := taskrunner.NewJobRef(jobType, payload)
	if err != nil {
		if r.logger != nil {
			r.logger.Error().Err(err).Msg("Failed to create job ref for OnComplete")
		}
		return r
	}

	if r.completionConfig == nil {
		r.completionConfig = &taskrunner.CompletionConfig{}
	}
	r.completionConfig.OnFinished = jobRef
	return r
}

// OnFailed sets a job to dispatch when the task fails.
func (r *TaskRunner) OnFailed(jobType string, payload any) *TaskRunner {
	jobRef, err := taskrunner.NewJobRef(jobType, payload)
	if err != nil {
		if r.logger != nil {
			r.logger.Error().Err(err).Msg("Failed to create job ref for OnFailed")
		}
		return r
	}

	if r.completionConfig == nil {
		r.completionConfig = &taskrunner.CompletionConfig{}
	}
	r.completionConfig.OnFailed = jobRef
	return r
}

// OnTimeout sets a job to dispatch when the task times out.
func (r *TaskRunner) OnTimeout(jobType string, payload any) *TaskRunner {
	jobRef, err := taskrunner.NewJobRef(jobType, payload)
	if err != nil {
		if r.logger != nil {
			r.logger.Error().Err(err).Msg("Failed to create job ref for OnTimeout")
		}
		return r
	}

	if r.completionConfig == nil {
		r.completionConfig = &taskrunner.CompletionConfig{}
	}
	r.completionConfig.OnTimeout = jobRef
	return r
}

// Run executes the task synchronously and returns the result.
func (r *TaskRunner) Run(ctx context.Context) (*TaskRunnerResult, error) {
	if r.dispatcher == nil {
		return nil, fmt.Errorf("no dispatcher set: call WithDispatcher() first")
	}

	var taskModel *models.Task
	var err error
	if r.trackInDB && r.db != nil {
		if r.preparedTaskID != "" {
			taskModel, err = r.claimPreparedTask(ctx)
			if err != nil {
				runErr := fmt.Errorf("failed to claim prepared task: %w", err)
				return &TaskRunnerResult{Error: runErr}, runErr
			}
		} else {
			taskModel, err = r.createTaskModel()
			if err != nil {
				return nil, fmt.Errorf("failed to create task model: %w", err)
			}
			if r.onTaskCreated != nil {
				r.onTaskCreated(taskModel.ID)
			}
			err = r.db.Model(taskModel).
				Where("status = ?", string(servertypes.TaskStatusPending)).
				Update("status", string(servertypes.TaskStatusRunning)).Error
		}
		if err != nil {
			runErr := fmt.Errorf("failed to mark task running: %w", err)
			if taskModel != nil {
				r.failTrackedTask(ctx, taskModel, runErr)
			}
			return &TaskRunnerResult{
				TaskModel: taskModel,
				Error:     runErr,
			}, runErr
		}
		taskModel.Status = string(servertypes.TaskStatusRunning)
		r.broadcastTaskRunning(taskModel)
	}

	conn, err := r.getConnection()
	if err != nil {
		if taskModel == nil {
			return nil, err
		}

		r.failTrackedTask(ctx, taskModel, err)
		return &TaskRunnerResult{
			TaskModel: taskModel,
			Error:     err,
		}, err
	}

	pendingTask := taskrunner.NewPendingTask(r.task)
	pendingTask.OnConnection(conn)

	if taskModel != nil {
		pendingTask.As(taskModel.ID)
	} else {
		pendingTask.As(ulid.Make().String())
	}

	taskResult, execErr := r.dispatcher.Run(ctx, pendingTask)

	result := &TaskRunnerResult{
		TaskModel:  taskModel,
		TaskResult: taskResult,
		Error:      execErr,
	}

	if taskModel != nil {
		if taskResult != nil {
			if err := r.updateTaskModel(taskModel, taskResult); err != nil && r.logger != nil {
				r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to persist task result")
			}
		} else if execErr != nil {
			// A transport/dispatcher error has no TaskResult, but it still
			// must terminate the persisted task. Leaving it as "running"
			// otherwise makes the UI appear stuck and hides its error output.
			taskModel.Status = string(servertypes.TaskStatusFailed)
			taskModel.Output = dbtype.EncryptedString(execErr.Error())
			if err := r.db.Save(taskModel).Error; err != nil {
				if r.logger != nil {
					r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to persist task error")
				}
			} else {
				r.broadcastTaskEvent("task.updated", taskModel, execErr.Error())
			}
		}
	}

	// Always invoke task callbacks regardless of execution mode
	if taskModel != nil {
		r.handleTaskCompletion(ctx, taskModel, taskResult, execErr)
	}

	if execErr != nil && r.throwOnError {
		return result, execErr
	}

	if taskResult != nil && !taskResult.IsSuccessful() && r.throwOnError {
		return result, fmt.Errorf("task '%s' failed with exit code %d: %s",
			r.task.Name(), taskResult.ExitCode, taskResult.Output)
	}

	return result, nil
}

// Dispatch is an alias for Run (for compatibility).
func (r *TaskRunner) Dispatch(ctx context.Context) (*TaskRunnerResult, error) {
	return r.Run(ctx)
}

// RunAsync executes the task asynchronously in a goroutine.
func (r *TaskRunner) RunAsync(ctx context.Context) (*models.Task, error) {
	r.trackInDB = true

	if r.dispatcher == nil {
		return nil, fmt.Errorf("no dispatcher set")
	}

	if r.db == nil {
		return nil, fmt.Errorf("database required for async tasks")
	}

	taskModel, err := r.createTaskModel()
	if err != nil {
		return nil, fmt.Errorf("failed to create task model: %w", err)
	}
	if r.onTaskCreated != nil {
		r.onTaskCreated(taskModel.ID)
	}

	conn, err := r.getConnection()
	if err != nil {
		r.failTrackedTask(ctx, taskModel, err)
		return taskModel, err
	}

	go func() {
		if err := r.db.Model(taskModel).Update("status", string(servertypes.TaskStatusRunning)).Error; err != nil {
			if r.logger != nil {
				r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to mark async task running")
			}
			r.failTrackedTask(
				context.WithoutCancel(ctx),
				taskModel,
				fmt.Errorf("failed to mark async task running: %w", err),
			)
			return
		}
		r.broadcastTaskRunning(taskModel)

		pendingTask := taskrunner.NewPendingTask(r.task)
		pendingTask.OnConnection(conn)
		pendingTask.As(taskModel.ID)

		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.task.Timeout()+time.Minute)
		defer cancel()
		taskResult, execErr := r.dispatcher.Run(bgCtx, pendingTask)

		if execErr != nil && r.logger != nil {
			r.logger.Error().Err(execErr).
				Str("task_id", taskModel.ID).
				Str("task_name", taskModel.Name).
				Msg("Async task execution failed")
		}

		if taskResult != nil {
			if err := r.updateTaskModel(taskModel, taskResult); err != nil && r.logger != nil {
				r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to persist async task result")
			}
		} else if execErr != nil {
			r.failTrackedTask(bgCtx, taskModel, execErr)
			return
		}

		// Always invoke task callbacks
		r.handleTaskCompletion(bgCtx, taskModel, taskResult, execErr)
	}()

	return taskModel, nil
}

// RunInBackground executes the task in the background using a long-running SSH connection.
// Progress is communicated via output markers (e.g., ::LAUNCH::progress::50).
func (r *TaskRunner) RunInBackground(ctx context.Context) (*models.Task, error) {
	return r.RunInBackgroundWithClaim(ctx, nil)
}

func (r *TaskRunner) RunInBackgroundWithClaim(ctx context.Context, claim func(*gorm.DB) error) (*models.Task, error) {
	r.trackInDB = true

	if r.dispatcher == nil {
		return nil, fmt.Errorf("no dispatcher set")
	}

	if r.db == nil {
		return nil, fmt.Errorf("database required for background tasks")
	}

	taskModel, err := r.createTaskModelWith(ctx, claim)
	if err != nil {
		return nil, fmt.Errorf("failed to create task model: %w", err)
	}
	if r.onTaskCreated != nil {
		r.onTaskCreated(taskModel.ID)
	}

	conn, err := r.getConnection()
	if err != nil {
		r.failTrackedTask(ctx, taskModel, err)
		return taskModel, err
	}

	if r.logger != nil {
		r.logger.Info().
			Str("task_id", taskModel.ID).
			Str("task_name", taskModel.Name).
			Bool("has_marker_handler", r.markerHandler != nil).
			Msg("Task started with nohup + SSH monitor")
	}

	go func() {
		if claim == nil {
			if err := r.db.Model(taskModel).Update("status", string(servertypes.TaskStatusRunning)).Error; err != nil {
				if r.logger != nil {
					r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to mark background task running")
				}
				r.failTrackedTask(
					context.WithoutCancel(ctx),
					taskModel,
					fmt.Errorf("failed to mark background task running: %w", err),
				)
				return
			}
		}
		r.broadcastTaskRunning(taskModel)

		pendingTask := taskrunner.NewPendingTask(r.task)
		pendingTask.OnConnection(conn)
		pendingTask.As(taskModel.ID)
		pendingTask.InBackground()

		// Set per-task marker handler for real-time processing during monitoring.
		// The monitor calls this for each marker detected via tail -f, enabling
		// real-time DB updates and WebSocket broadcasts as the script executes.
		if r.markerHandler != nil {
			pendingTask.WithMarkerHandler(r.markerHandler)
		}

		// Set up completion channel to receive result from the background monitor.
		// The dispatcher starts the script with nohup (survives SSH disconnects),
		// then monitors via tail -f on a separate SSH connection. When the
		// exit_code marker is detected, the result is sent here.
		completionChan := make(chan *taskrunner.TaskResult, 1)
		pendingTask.WithCompletionChannel(completionChan)

		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.task.Timeout()+time.Minute)
		defer cancel()

		if r.logger != nil {
			r.logger.Info().
				Str("task_id", taskModel.ID).
				Bool("has_marker_handler", r.markerHandler != nil).
				Msg("runLongRunning: dispatching background task with nohup + monitor")
		}

		// Dispatch the task in background mode:
		// 1. Uploads script to server via SCP
		// 2. Starts with nohup (detached from SSH session, survives disconnects)
		// 3. Spawns MonitorBackgroundTask goroutine on a new SSH connection
		// 4. Monitor uses tail -f to stream output and detect markers in real-time
		// 5. Returns immediately (nil result) — actual result comes via completionChan
		_, execErr := r.dispatcher.Run(bgCtx, pendingTask)
		if execErr != nil {
			if r.logger != nil {
				r.logger.Error().Err(execErr).
					Str("task_id", taskModel.ID).
					Str("task_name", taskModel.Name).
					Msg("Failed to start background task")
			}
			r.failTrackedTask(bgCtx, taskModel, execErr)
			return
		}

		// Wait for the background monitor to complete without allowing a
		// missing terminal marker to leave the persisted action running.
		var taskResult *taskrunner.TaskResult
		select {
		case taskResult = <-completionChan:
		case <-bgCtx.Done():
			r.failTrackedTask(
				context.WithoutCancel(bgCtx),
				taskModel,
				fmt.Errorf("background task monitor: %w", bgCtx.Err()),
			)
			return
		}
		if taskResult == nil {
			r.failTrackedTask(
				bgCtx,
				taskModel,
				fmt.Errorf("background task monitor returned no result"),
			)
			return
		}

		if r.logger != nil {
			status := "unknown"
			if taskResult != nil {
				if taskResult.IsSuccessful() {
					status = "finished"
				} else if taskResult.TimedOut {
					status = "timeout"
				} else {
					status = "failed"
				}
			}
			r.logger.Info().
				Str("task_id", taskModel.ID).
				Str("task_name", taskModel.Name).
				Str("status", status).
				Msg("Background task completed")
		}

		if err := r.updateTaskModel(taskModel, taskResult); err != nil && r.logger != nil {
			r.logger.Error().Err(err).Str("task_id", taskModel.ID).Msg("Failed to persist background task result")
		}

		// Handle task completion - invokes callbacks and dispatches completion jobs
		r.handleTaskCompletion(bgCtx, taskModel, taskResult, nil)
	}()

	return taskModel, nil
}

func (r *TaskRunner) failTrackedTask(ctx context.Context, taskModel *models.Task, taskErr error) {
	taskModel.Status = string(servertypes.TaskStatusFailed)
	taskModel.Output = dbtype.EncryptedString(taskErr.Error())

	if err := r.db.Save(taskModel).Error; err != nil {
		if r.logger != nil {
			r.logger.Error().Err(err).
				Str("task_id", taskModel.ID).
				Msg("Failed to persist task preflight error")
		}
	} else {
		r.broadcastTaskEvent("task.updated", taskModel, taskErr.Error())
	}

	r.handleTaskCompletion(ctx, taskModel, nil, taskErr)
}

// handleTaskCompletion handles task completion.
// It tries both approaches:
// 1. CallbackPayload: Calls OnSuccess/OnFailure/OnExpired on the task itself
// 2. CompletionConfig: Dispatches asynq jobs
func (r *TaskRunner) handleTaskCompletion(ctx context.Context, taskModel *models.Task, result *taskrunner.TaskResult, execErr error) {
	// First, try to invoke task callback methods directly (CallbackPayload approach)
	r.invokeTaskCallbacks(ctx, taskModel, result, execErr)

	// Then, dispatch completion jobs if configured (CompletionConfig approach)
	r.dispatchCompletionJobs(result, execErr)
}

// invokeTaskCallbacks calls the task's callback methods if it implements CallbackPayload.
// This is used in local mode where we don't have HTTP callbacks.
func (r *TaskRunner) invokeTaskCallbacks(ctx context.Context, taskModel *models.Task, result *taskrunner.TaskResult, execErr error) {
	// Check if task implements CallbackPayload
	callbackTask, ok := r.task.(taskrunner.CallbackPayload)
	if !ok {
		return
	}

	// Create callback context with dependencies
	cbCtx := &taskrunner.CallbackContext{
		DB:       r.db,
		Queue:    r.queue,
		Logger:   r.logger,
		Notifier: r.notifier,
	}
	cbCtx.SetBroadcaster(r.broadcaster)

	var err error
	if result != nil {
		if result.IsSuccessful() {
			err = callbackTask.OnSuccess(ctx, cbCtx, taskModel.ID)
		} else if result.TimedOut {
			err = callbackTask.OnExpired(ctx, cbCtx, taskModel.ID)
		} else {
			err = callbackTask.OnFailure(ctx, cbCtx, taskModel.ID, result.ExitCode)
		}
	} else if execErr != nil {
		err = callbackTask.OnFailure(ctx, cbCtx, taskModel.ID, 1)
	}

	if err != nil && r.logger != nil {
		r.logger.Error().Err(err).
			Str("task_id", taskModel.ID).
			Str("task_name", taskModel.Name).
			Msg("Task callback handler failed")
	}
}

func (r *TaskRunner) dispatchCompletionJobs(result *taskrunner.TaskResult, execErr error) {
	config := r.completionConfig
	if config == nil {
		if extracted, err := taskrunner.ExtractCompletionConfig(r.task); err == nil {
			config = extracted
		}
	}

	if config == nil {
		return
	}

	if r.queue == nil {
		if r.logger != nil {
			r.logger.Warn().Msg("Queue client not available, cannot dispatch completion job")
		}
		return
	}

	var jobRef *taskrunner.JobRef
	if result != nil {
		if result.IsSuccessful() {
			jobRef = config.OnFinished
		} else if result.TimedOut {
			jobRef = config.OnTimeout
		} else {
			jobRef = config.OnFailed
		}
	} else if execErr != nil {
		jobRef = config.OnFailed
	}

	if jobRef == nil || jobRef.Type == "" {
		return
	}

	asynqTask := asynq.NewTask(jobRef.Type, jobRef.Payload)
	if _, err := r.queue.Enqueue(asynqTask); err != nil {
		if r.logger != nil {
			r.logger.Error().Err(err).
				Str("job_type", jobRef.Type).
				Msg("Failed to dispatch completion job")
		}
	} else if r.logger != nil {
		r.logger.Info().
			Str("job_type", jobRef.Type).
			Msg("Dispatched completion job")
	}
}

func (r *TaskRunner) getConnection() (*taskrunner.Connection, error) {
	if r.server.PublicIPv4 == nil || *r.server.PublicIPv4 == "" {
		return nil, fmt.Errorf("server has no public IP address")
	}

	if r.server.PrivateKey.IsEmpty() {
		return nil, fmt.Errorf("server has no private key")
	}

	if r.asRoot {
		return r.server.ConnectionAsRoot(), nil
	}

	if r.username != "" {
		return r.server.ConnectionAsUser(r.username), nil
	}

	return r.server.ConnectionAsUser(), nil
}

func (r *TaskRunner) claimPreparedTask(ctx context.Context) (*models.Task, error) {
	prepared := &models.Task{}
	if err := r.db.WithContext(ctx).
		Where("id = ? AND server_id = ?", r.preparedTaskID, r.server.ID).
		First(prepared).Error; err != nil {
		return nil, fmt.Errorf("find prepared task: %w", err)
	}
	if prepared.Status != string(servertypes.TaskStatusPending) {
		return nil, fmt.Errorf("prepared task is %s, expected pending", prepared.Status)
	}
	if (prepared.SiteID == nil) != (r.siteID == nil) ||
		(prepared.SiteID != nil && r.siteID != nil && *prepared.SiteID != *r.siteID) {
		return nil, fmt.Errorf("prepared task target does not match execution target")
	}

	actual, err := r.newTaskModel()
	if err != nil {
		return nil, err
	}
	updates := map[string]any{
		"name":      actual.Name,
		"user":      actual.User,
		"type":      actual.Type,
		"instance":  actual.Instance,
		"script":    actual.Script,
		"timeout":   actual.Timeout,
		"site_id":   actual.SiteID,
		"status":    string(servertypes.TaskStatusRunning),
		"output":    dbtype.EncryptedString(""),
		"exit_code": nil,
	}
	result := r.db.WithContext(ctx).
		Model(&models.Task{}).
		Where(
			"id = ? AND server_id = ? AND status = ?",
			prepared.ID,
			r.server.ID,
			string(servertypes.TaskStatusPending),
		).
		Updates(updates)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != 1 {
		return nil, fmt.Errorf("prepared task was claimed concurrently")
	}

	prepared.Name = actual.Name
	prepared.User = actual.User
	prepared.Type = actual.Type
	prepared.Instance = actual.Instance
	prepared.Script = actual.Script
	prepared.Timeout = actual.Timeout
	prepared.SiteID = actual.SiteID
	prepared.Status = string(servertypes.TaskStatusRunning)
	prepared.Output = ""
	prepared.ExitCode = nil
	return prepared, nil
}

func (r *TaskRunner) createTaskModel() (*models.Task, error) {
	return r.createTaskModelWith(context.Background(), nil)
}

func (r *TaskRunner) createTaskModelWith(ctx context.Context, claim func(*gorm.DB) error) (*models.Task, error) {
	taskModel, err := r.newTaskModel()
	if err != nil {
		return nil, err
	}

	if claim == nil {
		err = r.db.Create(taskModel).Error
	} else {
		taskModel.Status = string(servertypes.TaskStatusRunning)
		err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := claim(tx); err != nil {
				return err
			}
			return tx.Create(taskModel).Error
		})
	}
	if err != nil {
		return nil, err
	}

	// Broadcast task created event
	r.broadcastTaskEvent("task.created", taskModel, "")

	return taskModel, nil
}

func (r *TaskRunner) newTaskModel() (*models.Task, error) {
	script := r.task.Script()
	taskType := getTaskTypeName(r.task)

	user := r.server.GetUsername()
	if r.asRoot {
		user = r.server.RootUsername()
	} else if r.username != "" {
		user = r.username
	}

	taskModel := &models.Task{
		ServerScoped: basemodels.ServerScoped{ServerID: r.server.ID},
		Name:         r.task.Name(),
		User:         user,
		Type:         taskType,
		Script:       dbtype.EncryptedString(script),
		Timeout:      int(r.task.Timeout().Seconds()),
		Status:       string(servertypes.TaskStatusPending),
		SiteID:       r.siteID,
	}

	completionConfig := r.completionConfig

	if completionConfig == nil {
		if extracted, err := taskrunner.ExtractCompletionConfig(r.task); err == nil && extracted != nil {
			completionConfig = extracted
		}
	}

	if completionConfig != nil {
		instance, err := taskrunner.MarshalCompletionConfig(completionConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal completion config: %w", err)
		}
		taskModel.Instance = dbtype.EncryptedString(instance)
	} else if callbackTask, ok := r.task.(taskrunner.CallbackPayload); ok {
		instance, err := taskrunner.MarshalInstance(callbackTask)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal callback payload: %w", err)
		}
		taskModel.Instance = dbtype.EncryptedString(instance)
	}

	return taskModel, nil
}

func (r *TaskRunner) updateTaskModel(taskModel *models.Task, result *taskrunner.TaskResult) error {
	// Update model fields directly to ensure EncryptedString Valuer is used
	taskModel.Output = dbtype.EncryptedString(result.Output)
	taskModel.ExitCode = &result.ExitCode

	if result.TimedOut {
		taskModel.Status = string(servertypes.TaskStatusTimeout)
	} else if result.IsSuccessful() {
		taskModel.Status = string(servertypes.TaskStatusFinished)
	} else {
		taskModel.Status = string(servertypes.TaskStatusFailed)
	}

	if err := r.db.Save(taskModel).Error; err != nil {
		return err
	}

	// Broadcast task updated event with output
	r.broadcastTaskEvent("task.updated", taskModel, result.Output)
	return nil
}

// broadcastTaskEvent broadcasts a task event to the server's team channel.
func (r *TaskRunner) broadcastTaskEvent(event string, taskModel *models.Task, output string) {
	if r.broadcaster == nil || r.server == nil {
		return
	}
	r.broadcaster.BroadcastToTeam(r.server.TeamID, event, taskModel.BroadcastData(output))
}

// broadcastTaskRunning broadcasts that a task has started running.
func (r *TaskRunner) broadcastTaskRunning(taskModel *models.Task) {
	if r.broadcaster == nil || r.server == nil {
		return
	}

	r.broadcaster.BroadcastToTeam(r.server.TeamID, "task.running", map[string]interface{}{
		"task_id":   taskModel.ID,
		"server_id": taskModel.ServerID,
		"name":      taskModel.Name,
		"status":    string(servertypes.TaskStatusRunning),
	})
}

func getTaskTypeName(task taskrunner.Task) string {
	t := reflect.TypeOf(task)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() + "." + t.Name()
}

// TaskRunnerDeps holds dependencies for creating TaskRunners.
type TaskRunnerDeps struct {
	DB          *gorm.DB
	Queue       *queue.Client
	Dispatcher  taskrunner.TaskDispatcher
	Logger      *zerolog.Logger
	Broadcaster broadcast.TeamBroadcaster
	Notifier    taskrunner.NotifierService
}

// NewRunner creates a new TaskRunner with dependencies pre-configured.
func (d *TaskRunnerDeps) NewRunner(server *models.Server, task taskrunner.Task) *TaskRunner {
	return NewTaskRunner(server, task).
		WithDB(d.DB).
		WithQueue(d.Queue).
		WithDispatcher(d.Dispatcher).
		WithLogger(d.Logger).
		WithBroadcaster(d.Broadcaster).
		WithNotifier(d.Notifier)
}

// FailPreparedTask terminates a queued/preflight action that never reached the
// remote TaskRunner. Terminal tasks are left unchanged so a later job failure
// callback cannot overwrite the real SSH result.
func (d *TaskRunnerDeps) FailPreparedTask(ctx context.Context, taskID string, taskErr error) error {
	if taskID == "" || d.DB == nil || taskErr == nil {
		return nil
	}

	var taskModel models.Task
	if err := d.DB.WithContext(ctx).First(&taskModel, "id = ?", taskID).Error; err != nil {
		return err
	}
	if taskModel.Status != string(servertypes.TaskStatusPending) &&
		taskModel.Status != string(servertypes.TaskStatusRunning) {
		return nil
	}

	exitCode := 1
	result := d.DB.WithContext(ctx).
		Model(&models.Task{}).
		Where("id = ? AND status IN ?", taskID, []string{
			string(servertypes.TaskStatusPending),
			string(servertypes.TaskStatusRunning),
		}).
		Updates(map[string]any{
			"status":    string(servertypes.TaskStatusFailed),
			"output":    dbtype.EncryptedString(taskErr.Error()),
			"exit_code": exitCode,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return nil
	}

	taskModel.Status = string(servertypes.TaskStatusFailed)
	taskModel.Output = dbtype.EncryptedString(taskErr.Error())
	taskModel.ExitCode = &exitCode
	if d.Broadcaster != nil {
		var server models.Server
		if err := d.DB.WithContext(ctx).First(&server, "id = ?", taskModel.ServerID).Error; err == nil {
			d.Broadcaster.BroadcastToTeam(
				server.TeamID,
				"task.updated",
				taskModel.BroadcastData(taskErr.Error()),
			)
		}
	}
	return nil
}

// FinishPreparedTask completes a prepared action when the requested state was
// already reached before remote execution began.
func (d *TaskRunnerDeps) FinishPreparedTask(ctx context.Context, taskID, output string) error {
	if taskID == "" || d.DB == nil {
		return nil
	}

	exitCode := 0
	result := d.DB.WithContext(ctx).
		Model(&models.Task{}).
		Where("id = ? AND status IN ?", taskID, []string{
			string(servertypes.TaskStatusPending),
			string(servertypes.TaskStatusRunning),
		}).
		Updates(map[string]any{
			"status":    string(servertypes.TaskStatusFinished),
			"output":    dbtype.EncryptedString(output),
			"exit_code": exitCode,
		})
	if result.Error != nil || result.RowsAffected == 0 {
		return result.Error
	}

	if d.Broadcaster != nil {
		var taskModel models.Task
		if err := d.DB.WithContext(ctx).First(&taskModel, "id = ?", taskID).Error; err == nil {
			var server models.Server
			if err := d.DB.WithContext(ctx).First(&server, "id = ?", taskModel.ServerID).Error; err == nil {
				d.Broadcaster.BroadcastToTeam(
					server.TeamID,
					"task.updated",
					taskModel.BroadcastData(output),
				)
			}
		}
	}
	return nil
}

// RunTask is a convenience function to run a task on a server synchronously.
func (d *TaskRunnerDeps) RunTask(ctx context.Context, server *models.Server, task taskrunner.Task, asRoot bool) (*TaskRunnerResult, error) {
	runner := d.NewRunner(server, task)
	if asRoot {
		runner.AsRoot()
	} else {
		runner.AsUser()
	}
	return runner.Run(ctx)
}
