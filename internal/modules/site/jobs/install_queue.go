package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hibiken/asynq"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertasks "github.com/kkz6/launch-go/internal/modules/server/tasks"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/tasks"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/launch/status"
)

const TypeInstallQueue = "site:install_queue"

// InstallQueuePayload holds data for queue worker installation
type InstallQueuePayload struct {
	DeploymentID string  `json:"deployment_id,omitempty"`
	SiteID       string  `json:"site_id"`
	QueueID      string  `json:"queue_id"`
	UserID       *string `json:"user_id,omitempty"`
}

// InstallQueueJob handles queue worker installation
type InstallQueueJob struct {
	Deps    *JobDeps
	Payload InstallQueuePayload

	// Model fields for Failed() callback
	site   *models.Site
	server *servermodels.Server
	queue  *models.Queue
}

// NewInstallQueueJob creates a new InstallQueueJob with the given payload
func NewInstallQueueJob(p InstallQueuePayload) pkgjobs.Handler {
	return &InstallQueueJob{Deps: deps, Payload: p}
}

// Handle executes the install queue job
func (j *InstallQueueJob) Handle(ctx context.Context) error {
	// Get queue
	queue, err := j.Deps.Repos.Queue().FindByID(ctx, j.Payload.QueueID)
	if err != nil {
		return fmt.Errorf("failed to find queue: %w", err)
	}
	j.queue = queue

	// Get site
	site, err := j.Deps.Repos.Site().FindByID(ctx, j.Payload.SiteID)
	if err != nil {
		return fmt.Errorf("failed to find site: %w", err)
	}
	j.site = site
	if queue.SiteID != site.ID || queue.TeamID != site.TeamID {
		return fmt.Errorf("queue does not belong to deployment site")
	}
	deploymentGuard, err := newPostDeploymentCheck(ctx, j.Deps, site, j.Payload.DeploymentID)
	if err != nil {
		return err
	}

	// Get server
	server, err := j.Deps.ServerRepos.Server().FindByID(ctx, site.ServerID)
	if err != nil {
		return fmt.Errorf("failed to find server: %w", err)
	}
	j.server = server

	j.Deps.Logger.Info().
		Str("queue_id", queue.ID).
		Str("site_id", site.ID).
		Str("command", queue.Command).
		Msg("Installing queue worker")

	// Get server username
	serverUsername := "launch"
	if server.Username != nil {
		serverUsername = *server.Username
	}

	// Build supervisor config
	configContent := tasks.BuildQueueSupervisorConfig(queue, serverUsername)
	configPath := queue.GetPath()

	// Upload the config
	uploadTask := tasks.UploadQueueConfig(tasks.UploadQueueConfigParams{
		Path:         configPath,
		Contents:     configContent,
		LogPath:      queue.GetLogPath(),
		ErrorLogPath: queue.GetErrorLogPath(),
		User:         queue.User,
	})

	if err := deploymentGuard.attach(uploadTask); err != nil {
		return err
	}
	result, err := j.Deps.RunTask(server, uploadTask).AsRoot().Dispatch(ctx)
	if err != nil {
		j.Deps.Logger.Error().Err(err).Str("queue_id", queue.ID).Msg("Failed to upload queue config")
		return err
	}

	if !result.IsSuccessful() {
		return fmt.Errorf("failed to upload queue config: exit code %d", result.GetExitCode())
	}

	// Reload supervisor
	reloadTask := servertasks.ReloadSupervisor()
	if err := deploymentGuard.attach(reloadTask); err != nil {
		return err
	}
	result, err = j.Deps.RunTask(server, reloadTask).AsRoot().Dispatch(ctx)
	if err != nil {
		j.Deps.Logger.Error().Err(err).Str("queue_id", queue.ID).Msg("Failed to reload supervisor")
		return err
	}

	if !result.IsSuccessful() {
		return fmt.Errorf("failed to reload supervisor: exit code %d", result.GetExitCode())
	}

	startupTask := status.CheckDaemonStartup(queue.ID, queue.NumProcs)
	if err := deploymentGuard.attach(startupTask); err != nil {
		return err
	}
	result, err = j.Deps.RunTask(server, startupTask).AsRoot().Dispatch(ctx)
	if err != nil {
		return fmt.Errorf("check queue startup: %w", err)
	}
	if err := validateDaemonStatusResult(result, startupTask.Timeout()); err != nil {
		return fmt.Errorf("check queue startup: %w", err)
	}
	var processes []tasks.DaemonStatus
	for _, process := range tasks.ParseDaemonStatusOutput(result.GetOutput()) {
		if process.DaemonID == queue.ID {
			processes = append(processes, process)
		}
	}
	if len(processes) == 0 {
		return fmt.Errorf("queue %s did not appear in supervisor", queue.ID)
	}
	info := queueDaemonStatus(processes, queue.NumProcs)
	infoJSON, _ := json.Marshal(info)

	if err := deploymentGuard.validate(ctx); err != nil {
		return err
	}
	now := time.Now()
	if err := j.Deps.Repos.Queue().UpdateFields(ctx, queue.ID, map[string]any{
		"installed_at": &now, "installation_failed_at": nil,
		"running": info.State == "RUNNING", "last_status_check": &now, "info": string(infoJSON),
	}); err != nil {
		return fmt.Errorf("update installed queue status: %w", err)
	}
	if info.State == "STARTING" {
		sync, err := NewQueueStartupSyncTask(site.ID, server.ID)
		if err == nil {
			err = j.Deps.DispatchTaskIn(sync, 5*time.Second)
		}
		if err != nil {
			j.Deps.Logger.Warn().Err(err).Str("queue_id", queue.ID).Msg("Could not schedule queue status follow-up")
		}
	}

	// Broadcast success
	j.Deps.BroadcastServerEvent(server, "queue.installed", map[string]interface{}{
		"site_id":  site.ID,
		"queue_id": queue.ID,
	})

	j.Deps.Logger.Info().Str("queue_id", queue.ID).Msg("Queue worker installed successfully")

	return nil
}

// Failed handles job failure
func (j *InstallQueueJob) Failed(ctx context.Context, err error) {
	j.Deps.Logger.Error().Err(err).
		Str("site_id", j.Payload.SiteID).
		Str("queue_id", j.Payload.QueueID).
		Msg("Install queue job failed")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	// Mark installation as failed
	queue, findErr := j.Deps.Repos.Queue().FindByID(ctx, j.Payload.QueueID)
	if findErr != nil {
		return
	}

	if j.Payload.DeploymentID != "" {
		site, err := j.Deps.Repos.Site().FindByID(ctx, j.Payload.SiteID)
		if err != nil {
			return
		}
		if _, err := newPostDeploymentCheck(ctx, j.Deps, site, j.Payload.DeploymentID); err != nil {
			return
		}
	}
	now := time.Now()
	if updateErr := j.Deps.Repos.Queue().UpdateFields(ctx, queue.ID, map[string]any{
		"installed_at": nil, "installation_failed_at": &now, "running": false,
		"last_status_check": nil, "info": nil,
	}); updateErr != nil {
		j.Deps.Logger.Error().Err(updateErr).Str("queue_id", queue.ID).Msg("Failed to persist queue installation failure")
		return
	}
	j.Deps.BroadcastToTeam(queue.TeamID, "queue.installation_failed", map[string]any{
		"site_id": queue.SiteID, "server_id": queue.ServerID, "queue_id": queue.ID,
	})
}

// NewInstallQueueTask creates an install queue job
func NewInstallQueueTask(siteID, queueID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeInstallQueue, InstallQueuePayload{
		SiteID:  siteID,
		QueueID: queueID,
		UserID:  userID,
	})
}
