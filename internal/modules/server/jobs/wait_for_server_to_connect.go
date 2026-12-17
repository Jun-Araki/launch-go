package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/tasks"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/retry"
)

const TypeWaitForServerToConnect = "server:wait_for_connect"

// connectionTimeout is the timeout for individual SSH connection attempts
const connectionTimeout = 15 * time.Second

type WaitForServerToConnectPayload struct {
	Attempt          int64    `json:"attempt,omitempty"`
	ServerID         string   `json:"server_id"`
	TeamID           string   `json:"team_id"`
	UserID           *string  `json:"user_id,omitempty"`
	SSHKeyIDs        []string `json:"ssh_key_ids,omitempty"`
	ServerProviderID string   `json:"server_provider_id,omitempty"`
}

// WaitForServerToConnectJob waits for a server to become accessible via SSH.
// Once connected, it dispatches the ProvisionServer job.
type WaitForServerToConnectJob struct {
	Deps    *JobDeps
	Payload WaitForServerToConnectPayload

	server *models.Server
}

func NewWaitForServerToConnectJob(p WaitForServerToConnectPayload) pkgjobs.Handler {
	return &WaitForServerToConnectJob{Deps: deps, Payload: p}
}

func (j *WaitForServerToConnectJob) Handle(ctx context.Context) error {
	err := j.loadWaitingServer(ctx)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to find waiting server: %w", err)
	}

	j.Deps.BroadcastServerEvent(j.server, "server.waiting_for_connection", map[string]any{
		"server_id": j.server.ID,
		"status":    "waiting_for_connection",
	})

	j.Deps.Logger.Info().
		Str("server_id", j.server.ID).
		Str("server_name", j.server.Name).
		Msg("Waiting for server to become accessible")

	// Wait for server to have an IP address
	if err := j.waitForIP(ctx); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return fmt.Errorf("failed to get server IP: %w", err)
	}

	attempts, err := j.attemptConnection(ctx)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("server failed to become accessible after %d attempts: %w", attempts, err)
	}

	update := j.waitingServer(ctx).Update("connected", true)
	if update.Error != nil {
		return fmt.Errorf("persist SSH connectivity: %w", update.Error)
	}
	if update.RowsAffected == 0 {
		return nil
	}

	j.Deps.Logger.Info().
		Str("server_id", j.server.ID).
		Int("attempts", attempts).
		Msg("Server is now accessible, dispatching provisioning job")

	j.Deps.BroadcastServerEvent(j.server, "server.connected", map[string]any{
		"server_id": j.server.ID,
		"status":    "connected",
		"attempts":  attempts,
	})

	// Dispatch the ProvisionServer job
	if err := j.dispatchProvisionJob(ctx); err != nil {
		return fmt.Errorf("failed to dispatch provision job: %w", err)
	}

	return nil
}

func (j *WaitForServerToConnectJob) waitingServer(ctx context.Context) *gorm.DB {
	query := j.Deps.DB.WithContext(ctx).Model(&models.Server{}).
		Where("id = ? AND team_id = ? AND provision_attempt = ? AND status = ? AND archived_at IS NULL",
			j.Payload.ServerID, j.Payload.TeamID, j.Payload.Attempt, types.ServerStatusStarting)
	if j.Payload.ServerProviderID != "" {
		query = query.Where("server_provider_id = ?", j.Payload.ServerProviderID)
	}
	return query
}

func (j *WaitForServerToConnectJob) loadWaitingServer(ctx context.Context) error {
	var server models.Server
	if err := j.waitingServer(ctx).First(&server).Error; err != nil {
		return err
	}
	j.server = &server
	return nil
}

func retryWaitingServer(err error) bool {
	return !errors.Is(err, gorm.ErrRecordNotFound)
}

var errProvisionSSHUnavailable = errors.New("SSH connection failed")

// waitForIP waits for the server to have a public IP address
func (j *WaitForServerToConnectJob) waitForIP(ctx context.Context) error {
	cfg := retry.ServerConnectionRetry
	cfg.RetryIf = retryWaitingServer
	cfg.OnRetry = func(attempt int, _ error, _ time.Duration) {
		j.Deps.Logger.Info().
			Str("server_id", j.Payload.ServerID).
			Int("attempt", attempt).
			Msg("Waiting for server IP address")
	}

	return retry.Do(ctx, cfg, func() error {
		if err := j.loadWaitingServer(ctx); err != nil {
			return err
		}

		if j.server.PublicIPv4 != nil && *j.server.PublicIPv4 != "" {
			return nil
		}

		return fmt.Errorf("server has no public IP yet")
	})
}

// attemptConnection tries to connect to the server with exponential backoff
func (j *WaitForServerToConnectJob) attemptConnection(ctx context.Context) (int, error) {
	cfg := retry.ServerConnectionRetry
	cfg.RetryIf = retryWaitingServer
	cfg.OnRetry = func(attempt int, _ error, delay time.Duration) {
		// Reload server for event broadcast
		if err := j.loadWaitingServer(ctx); err != nil {
			return
		}
		server := j.server

		j.Deps.Logger.Info().
			Str("server_id", server.ID).
			Int("attempt", attempt).
			Int("max_attempts", cfg.MaxAttempts).
			Str("next_delay", delay.String()).
			Msg("SSH connection attempt failed, retrying...")

		j.Deps.BroadcastServerEvent(server, "server.connection_attempt", map[string]any{
			"server_id":    server.ID,
			"attempt":      attempt,
			"max_attempts": cfg.MaxAttempts,
			"status":       "retrying",
		})
	}

	return retry.DoWithAttempts(ctx, cfg, func() error {
		// Reload server to get latest data (including keys)
		if err := j.loadWaitingServer(ctx); err != nil {
			return fmt.Errorf("failed to reload server: %w", err)
		}
		server := j.server

		// Skip if no private key yet
		if server.PrivateKey.IsEmpty() {
			j.Deps.Logger.Info().
				Str("server_id", server.ID).
				Msg("Server has no private key yet, waiting...")
			return fmt.Errorf("server has no private key")
		}

		// Skip if no IP yet
		if server.PublicIPv4 == nil || *server.PublicIPv4 == "" {
			j.Deps.Logger.Info().
				Str("server_id", server.ID).
				Msg("Server has no IP address yet, waiting...")
			return fmt.Errorf("server has no IP address")
		}

		// Try to connect using whoami task
		task := tasks.Whoami()

		connCtx, cancel := context.WithTimeout(ctx, connectionTimeout)
		result, connErr := j.Deps.RunTask(server, task).
			WithoutTracking().
			AsRoot().
			Dispatch(connCtx)
		cancel()

		if connErr != nil || result == nil || !result.IsSuccessful() {
			return errProvisionSSHUnavailable
		}

		j.Deps.Logger.Info().
			Str("server_id", server.ID).
			Str("output", result.GetOutput()).
			Msg("SSH connection successful")
		return nil
	})
}

// dispatchProvisionJob dispatches the ProvisionServer job
func (j *WaitForServerToConnectJob) dispatchProvisionJob(ctx context.Context) error {
	taskID, _ := provisionTaskID("provision", j.Payload.ServerID, []int64{j.Payload.Attempt})
	return withProvisioningLock(j.waitingServer(ctx), func(_ *gorm.DB, _ *models.Server) error {
		return dispatchProvisioningTask(ctx, j.Deps.Queue, taskID, func() (*asynq.Task, error) {
			return NewProvisionServerTask(j.Payload.ServerID, j.Payload.TeamID, j.Payload.UserID, j.Payload.SSHKeyIDs, j.Payload.Attempt)
		})
	})
}

func (j *WaitForServerToConnectJob) Failed(ctx context.Context, err error) {
	j.Deps.Logger.Error().Err(err).
		Str("server_id", j.Payload.ServerID).
		Msg("Failed to wait for server connection")

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	unreachable := errors.Is(err, errProvisionSSHUnavailable)
	cleanup := unreachable && j.Payload.Attempt == 0 && j.Deps.Queue != nil
	failed := false
	updateErr := withProvisioningLock(j.waitingServer(ctx), func(tx *gorm.DB, current *models.Server) error {
		if unreachable && current.Connected {
			return nil
		}
		if j.Deps.Queue != nil {
			queued, inspectErr := queuedProvisioningStep(j.Deps.Queue.Inspector(), current.ID, current.ProvisionAttempt, "provision")
			cleanup = cleanup && inspectErr == nil
			if queued {
				return nil
			}
		}
		update := tx.Model(current).Update("status", types.ServerStatusFailed)
		failed = update.RowsAffected == 1
		j.server = current
		return update.Error
	})
	if updateErr != nil {
		j.Deps.Logger.Error().Err(updateErr).Msg("Failed to update server after connection check")
		return
	}
	if !failed {
		return
	}
	j.Deps.BroadcastServerEvent(j.server, "server.connection_failed", map[string]any{
		"server_id": j.Payload.ServerID,
		"error":     err.Error(),
	})
	if cleanup {
		j.dispatchCleanupJob(err.Error())
	}
}

// dispatchCleanupJob dispatches the cleanup job for failed provisioning
func (j *WaitForServerToConnectJob) dispatchCleanupJob(reason string) {
	if j.Deps.Queue == nil {
		j.Deps.Logger.Error().Msg("Queue not available, cannot dispatch cleanup job")
		return
	}

	task, err := NewCleanupFailedProvisioningTask(
		j.Payload.ServerID,
		j.Payload.TeamID,
		j.Payload.ServerProviderID,
		j.Payload.UserID,
		"Connection failed: "+reason,
		false, // Don't delete the record, keep it for debugging
		j.Payload.Attempt,
	)
	if err != nil {
		j.Deps.Logger.Error().Err(err).Msg("Failed to create cleanup task")
		return
	}

	if err := j.Deps.DispatchTask(task); err != nil {
		return // Error already logged by DispatchTask
	}

	j.Deps.Logger.Info().
		Str("server_id", j.Payload.ServerID).
		Msg("CleanupFailedProvisioning job dispatched")
}

// NewWaitForServerToConnectTask creates an asynq task for waiting for server connection
// Uses TaskID for deduplication to prevent duplicate wait jobs
func NewWaitForServerToConnectTask(serverID, teamID string, serverProviderID string, userID *string, sshKeyIDs []string, attempt ...int64) (*asynq.Task, error) {
	taskID, generation := provisionTaskID("wait_connect", serverID, attempt)
	return pkgjobs.TaskWithID(TypeWaitForServerToConnect,
		WaitForServerToConnectPayload{
			Attempt:          generation,
			ServerID:         serverID,
			TeamID:           teamID,
			ServerProviderID: serverProviderID,
			UserID:           userID,
			SSHKeyIDs:        sshKeyIDs,
		},
		taskID,
	)
}
