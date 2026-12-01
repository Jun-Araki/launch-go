package jobs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hibiken/asynq"

	"github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/modules/script/support"
	"github.com/kkz6/launch-go/internal/modules/script/tasks"
	scripttypes "github.com/kkz6/launch-go/internal/modules/script/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// TypeExecuteScript is the task type for executing a script
const TypeExecuteScript = "script:execute"

// ExecuteScriptPayload represents the payload for executing a script
type ExecuteScriptPayload struct {
	ExecutionID uint64  `json:"execution_id"`
	ScriptID    string  `json:"script_id"`
	ServerID    string  `json:"server_id"`
	TeamID      string  `json:"team_id"`
	Content     *string `json:"content,omitempty"`
	Name        string  `json:"name,omitempty"`
}

// ExecuteScriptJob handles script execution on a server
type ExecuteScriptJob struct {
	Deps    *JobDeps
	Payload ExecuteScriptPayload

	// Model fields for Failed() callback
	execution *models.ScriptExecution
	script    *models.Script
	server    *servermodels.Server
}

func NewExecuteScriptJob(p ExecuteScriptPayload) pkgjobs.Handler {
	return &ExecuteScriptJob{Deps: deps, Payload: p}
}

// Handle runs only in the worker. Browsers observe persisted output and never start SSH.
func (j *ExecuteScriptJob) Handle(ctx context.Context) error {
	var err error
	j.execution, err = j.Deps.Repos.Execution().FindByID(ctx, j.Payload.ExecutionID)
	if err != nil {
		return fmt.Errorf("find execution: %w", err)
	}
	if j.execution.ScriptID != j.Payload.ScriptID || j.execution.ServerID != j.Payload.ServerID {
		return fmt.Errorf("execution target does not match job")
	}
	if j.execution.Status != models.ExecutionStatusPending {
		return nil
	}
	j.server, err = j.Deps.ServerRepos.Server().FindByID(ctx, j.Payload.ServerID)
	if err != nil {
		return fmt.Errorf("find server: %w", err)
	}
	if j.server.TeamID != j.Payload.TeamID {
		return fmt.Errorf("server is no longer accessible")
	}
	if !j.server.IsProvisioned() || !j.server.Connected || j.server.Status != servertypes.ServerStatusRunning {
		return fmt.Errorf("server must be connected and provisioned before running scripts")
	}
	content, name := "", j.Payload.Name
	if j.Payload.Content != nil {
		content = *j.Payload.Content
	} else {
		j.script, err = j.Deps.Repos.Script().FindByID(ctx, j.Payload.ScriptID)
		if err != nil {
			return fmt.Errorf("find script: %w", err)
		}
		content, name = j.script.Content, j.script.Name
	}
	if j.Deps.Dispatcher == nil {
		return fmt.Errorf("script dispatcher is unavailable")
	}
	claimed, err := j.Deps.Repos.Execution().Claim(ctx, j.execution.ID)
	if err != nil {
		return fmt.Errorf("claim execution: %w", err)
	}
	if !claimed {
		return nil
	}
	j.Deps.BroadcastToTeam(j.Payload.TeamID, "script.execution.started", map[string]any{
		"execution_id": j.execution.ID, "batch_id": j.execution.BatchID,
		"server_id": j.server.ID, "script_id": j.Payload.ScriptID,
	})
	runAsUser := resolveRunAsUser(j.execution.RunAs, j.server)
	runAsRoot := j.execution.RunAs == nil || *j.execution.RunAs == scripttypes.RunAsUserRoot
	task := tasks.RunScript(tasks.RunScriptConfig{
		ElevatePrivileges: runAsRoot && runAsUser != "root",
		Name:              "Run " + name, Content: support.InterpolateVariables(content, j.server),
	})
	runCtx, cancel := context.WithTimeout(ctx, task.Timeout()+time.Minute)
	defer cancel()
	var outputMu sync.Mutex
	latestOutput := ""
	pending := taskrunner.NewPendingTask(task).
		OnConnection(j.server.ConnectionAsUser(runAsUser)).
		InForeground().
		OnOutput(func(output string) {
			outputMu.Lock()
			defer outputMu.Unlock()
			latestOutput = boundedOutput(output)
			// Callback receives accumulated output; conditional writes prevent late
			// monitor updates from replacing a terminal result.
			if err := j.Deps.DB.WithContext(runCtx).Model(&models.ScriptExecution{}).
				Where("id = ? AND status = ?", j.execution.ID, models.ExecutionStatusRunning).
				Update("output", latestOutput).Error; err != nil {
				j.Deps.Logger.Error().Err(err).Msg("Failed to persist script output")
			}
		})
	result, runErr := j.Deps.Dispatcher.Run(runCtx, pending)

	outputMu.Lock()
	output := latestOutput
	outputMu.Unlock()
	status, exitCode := models.ExecutionStatusFailed, 1
	if result != nil {
		output, exitCode = result.Output, result.ExitCode
		if result.IsSuccessful() && runErr == nil {
			status = models.ExecutionStatusFinished
		}
		if result.Error != nil && runErr == nil {
			runErr = result.Error
		}
	}
	if result == nil && runErr == nil {
		runErr = fmt.Errorf("script monitor returned no result")
	}
	if runErr != nil {
		status = models.ExecutionStatusFailed
		if exitCode == 0 {
			exitCode = 1
		}
		if output != "" {
			output += "\n"
		}
		output += runErr.Error()
	}
	output = boundedOutput(output)
	if err := j.Deps.Repos.Execution().UpdateFields(context.WithoutCancel(ctx), j.execution.ID, map[string]any{
		"status": status, "exit_code": exitCode, "output": output, "finished_at": time.Now(),
	}); err != nil {
		return fmt.Errorf("persist script result: %w", err)
	}
	j.Deps.BroadcastToTeam(j.Payload.TeamID, "script.execution.completed", map[string]any{
		"execution_id": j.execution.ID, "batch_id": j.execution.BatchID,
		"server_id": j.server.ID, "script_id": j.Payload.ScriptID,
		"status": string(status), "exit_code": exitCode,
	})
	// A script is arbitrary and need not be idempotent. A failed command is a
	// completed execution, not a reason for the queue to run it again.
	return nil
}

const maxStoredScriptOutput = 10 << 20

func boundedOutput(output string) string {
	// PostgreSQL text cannot store NUL or malformed UTF-8 from a command.
	output = strings.ReplaceAll(strings.ToValidUTF8(output, "�"), "\x00", "␀")
	if len(output) <= maxStoredScriptOutput {
		return output
	}
	end := maxStoredScriptOutput
	for end > 0 && !utf8.RuneStart(output[end]) {
		end--
	}
	return output[:end] + "\n[Output truncated at 10 MiB]\n"
}

// Failed handles preflight failures without replacing completed command output.
func (j *ExecuteScriptJob) Failed(ctx context.Context, err error) {
	persistCtx := context.WithoutCancel(ctx)
	execution, findErr := j.Deps.Repos.Execution().FindByID(persistCtx, j.Payload.ExecutionID)
	if findErr != nil || execution.IsComplete() {
		return
	}
	output := err.Error()
	if execution.Output != nil && *execution.Output != "" {
		output = *execution.Output + "\n" + output
	}
	update := j.Deps.DB.WithContext(persistCtx).Model(&models.ScriptExecution{}).
		Where("id = ? AND status IN ?", j.Payload.ExecutionID, []models.ExecutionStatus{models.ExecutionStatusPending, models.ExecutionStatusRunning}).
		Updates(map[string]any{"status": models.ExecutionStatusFailed, "output": boundedOutput(output), "exit_code": 1, "finished_at": time.Now()})
	if update.Error != nil {
		j.Deps.Logger.Error().Err(update.Error).Msg("Failed to persist script failure")
		return
	}
	if update.RowsAffected == 0 {
		return
	}
	j.Deps.BroadcastToTeam(j.Payload.TeamID, "script.execution.completed", map[string]any{
		"execution_id": j.Payload.ExecutionID, "server_id": j.Payload.ServerID,
		"script_id": j.Payload.ScriptID, "status": string(models.ExecutionStatusFailed), "error": err.Error(),
	})
}

// NewExecuteScriptTask creates an asynq task for executing a script
func NewExecuteScriptTask(executionID uint64, scriptID, serverID, teamID string, snapshots ...*models.Script) (*asynq.Task, error) {
	payload := ExecuteScriptPayload{ExecutionID: executionID, ScriptID: scriptID, ServerID: serverID, TeamID: teamID}
	if len(snapshots) > 0 && snapshots[0] != nil {
		content := snapshots[0].Content
		payload.Content, payload.Name = &content, snapshots[0].Name
	}
	return pkgjobs.TaskWithID(TypeExecuteScript, payload,
		pkgjobs.Dedup("script-exec", fmt.Sprintf("%d", executionID)), asynq.Timeout(65*time.Minute))
}

// resolveRunAsUser resolves the run-as type to the actual username from the server
// - "root" -> server.RootUsername() (e.g., "root" or provider-specific root user)
// - "local" -> server.GetUsername() (e.g., "launch" or custom username)
func resolveRunAsUser(runAs *scripttypes.RunAsUser, server *servermodels.Server) string {
	if runAs == nil {
		return server.RootUsername()
	}

	switch *runAs {
	case scripttypes.RunAsUserLocal:
		return server.GetUsername()
	case scripttypes.RunAsUserRoot:
		return server.RootUsername()
	default:
		return server.RootUsername()
	}
}
