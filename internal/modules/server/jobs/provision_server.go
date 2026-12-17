package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/kkz6/launch-go/internal/config"
	scriptsupport "github.com/kkz6/launch-go/internal/modules/script/support"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/tasks"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/signedurl"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

const TypeProvisionServer = "server:provision"

type ProvisionServerPayload struct {
	Attempt   int64    `json:"attempt,omitempty"`
	ServerID  string   `json:"server_id"`
	TeamID    string   `json:"team_id"`
	UserID    *string  `json:"user_id,omitempty"`
	SSHKeyIDs []string `json:"ssh_key_ids,omitempty"`
}

type ProvisionServerJob struct {
	Deps    *JobDeps
	Payload ProvisionServerPayload

	server  *models.Server
	claimed bool
}

func NewProvisionServerJob(p ProvisionServerPayload) pkgjobs.Handler {
	return &ProvisionServerJob{Deps: deps, Payload: p}
}

func (j *ProvisionServerJob) Handle(ctx context.Context) error {
	j.claimed = false
	if err := j.loadServer(ctx); err != nil || j.server == nil {
		return err
	}

	return j.start(ctx)
}

func (j *ProvisionServerJob) start(ctx context.Context) error {
	var sshKeyContents []string
	if len(j.Payload.SSHKeyIDs) > 0 {
		for _, keyID := range j.Payload.SSHKeyIDs {
			key, err := j.Deps.Repos.SSHKey().FindByID(ctx, keyID)
			if err != nil {
				j.Deps.Logger.Error().Err(err).
					Str("key_id", keyID).
					Msg("failed to find SSH key")
				continue
			}
			sshKeyContents = append(sshKeyContents, key.PublicKey)
		}
	}

	// Generate signed URL for launch-agent pulse webhook
	agentURL := generateAgentPulseURL(j.server.ID)

	serverDefaults := config.ServerDefaults()
	setupScripts := interpolateProvisioningScripts(j.server)

	var task taskrunner.Task
	if j.server.Type != nil && *j.server.Type == string(types.ServerTypeDocker) {
		dockerConfig := tasks.ProvisionDockerServerConfig{
			ProvisionAttempt: j.Payload.Attempt,
			ServerID:         j.server.ID,
			TeamID:           j.server.TeamID,
			ServerName:       j.server.Name,
			MemoryInMB:       getMemoryInMB(j.server),
			PublicIPv4:       getPublicIP(j.server),
			Provider:         string(j.server.Provider),
			PublicKey:        j.server.PublicKey.String(),
			Username:         j.server.GetUsername(),
			Password:         j.server.Password.String(),
			WorkingDirectory: getWorkingDir(j.server),
			SSHKeys:          sshKeyContents,
			SSHPort:          j.server.GetSSHPort(),
			NetworkName:      tasks.DockerNetworkName,
			RootDir:          tasks.DockerRootDir,
			TraefikVersion:   tasks.TraefikVersion,
			TraefikContainer: tasks.TraefikContainerName,
			SetupScripts:     setupScripts,
			CompletedSteps:   j.server.CompletedProvisionSteps,
		}
		task = tasks.ProvisionDockerServer(dockerConfig)
	} else {
		provisionConfig := tasks.ProvisionFreshServerConfig{
			ProvisionAttempt: j.Payload.Attempt,
			ServerID:         j.server.ID,
			TeamID:           j.server.TeamID,
			ServerName:       j.server.Name,
			MemoryInMB:       getMemoryInMB(j.server),
			PublicIPv4:       getPublicIP(j.server),
			Provider:         string(j.server.Provider),
			PublicKey:        j.server.PublicKey.String(),
			Username:         j.server.GetUsername(),
			Password:         j.server.Password.String(),
			WorkingDirectory: getWorkingDir(j.server),
			SSHKeys:          sshKeyContents,
			SSHPort:          j.server.GetSSHPort(),
			SoftwareStack:    getSoftwareStack(j.server),
			DatabasePassword: j.server.DatabasePassword.String(),
			DatabaseName:     serverDefaults.DatabaseName,
			AgentConfigPath:  "/etc/launch-agent/launch-agent.yaml",
			AgentURL:         agentURL,
			SetupScripts:     setupScripts,
			CompletedSteps:   j.server.CompletedProvisionSteps,
		}
		task = tasks.ProvisionFreshServer(provisionConfig)
	}

	// Create marker handler for real-time progress updates
	markerHandler := tasks.NewProvisionMarkerHandler(tasks.ProvisionMarkerHandlerConfig{
		DB:               j.Deps.DB,
		Broadcaster:      j.Deps.Broadcaster,
		Logger:           j.Deps.Logger,
		ProvisionAttempt: j.Payload.Attempt,
		ServerID:         j.server.ID,
		TeamID:           j.server.TeamID,
	})

	taskModel, err := j.Deps.RunTask(j.server, task).
		AsRoot().
		TrackInDB().
		WithMarkerHandler(markerHandler).
		RunInBackgroundWithClaim(ctx, j.claim)
	if errors.Is(err, errProvisionClaimLost) {
		return nil
	}
	j.claimed = taskModel != nil
	if err != nil {
		return fmt.Errorf("failed to execute provision task: %w", err)
	}

	j.Deps.Logger.Info().
		Str("server_id", j.server.ID).
		Str("server_name", j.server.Name).
		Str("task_id", taskModel.ID).
		Msg("server provisioning started")

	j.Deps.BroadcastServerEvent(j.server, "server.provisioning", map[string]any{
		"server_id": j.server.ID,
		"status":    "provisioning",
		"task_id":   taskModel.ID,
	})

	return nil
}

func (j *ProvisionServerJob) loadServer(ctx context.Context) error {
	j.server = nil
	var server models.Server
	err := j.Deps.DB.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).Preload("Services").
		Where("id = ? AND team_id = ?", j.Payload.ServerID, j.Payload.TeamID).First(&server).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if server.ProvisionAttempt == j.Payload.Attempt && server.Status == types.ServerStatusStarting && server.ArchivedAt == nil {
		j.server = &server
	}
	return nil
}

var errProvisionClaimLost = errors.New("provisioning attempt is no longer starting")

func (j *ProvisionServerJob) claim(tx *gorm.DB) error {
	update := tx.Model(&models.Server{}).
		Where("id = ? AND team_id = ? AND provision_attempt = ? AND status = ? AND archived_at IS NULL",
			j.Payload.ServerID, j.Payload.TeamID, j.Payload.Attempt, types.ServerStatusStarting).
		Update("status", types.ServerStatusProvisioning)
	if update.Error != nil {
		return update.Error
	}
	if update.RowsAffected == 0 {
		return errProvisionClaimLost
	}
	return nil
}

// Expand variables after the provider assigned the host's IP, without changing
// the immutable request snapshot used by subsequent retries.
func interpolateProvisioningScripts(server *models.Server) []models.ProvisioningScript {
	scripts := make([]models.ProvisioningScript, len(server.ProvisioningScripts))
	copy(scripts, server.ProvisioningScripts)
	for i := range scripts {
		scripts[i].Content = scriptsupport.InterpolateVariables(scripts[i].Content, server)
	}
	return scripts
}

func (j *ProvisionServerJob) Failed(ctx context.Context, err error) {
	j.Deps.Logger.Error().Err(err).
		Str("server_id", j.Payload.ServerID).
		Msg("failed to provision server")

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	status := types.ServerStatusStarting
	if j.claimed {
		status = types.ServerStatusProvisioning
	}
	update := j.Deps.DB.WithContext(ctx).Model(&models.Server{}).
		Where("id = ? AND team_id = ? AND provision_attempt = ? AND status = ? AND archived_at IS NULL",
			j.Payload.ServerID, j.Payload.TeamID, j.Payload.Attempt, status).
		Update("status", types.ServerStatusFailed)
	if update.Error != nil {
		j.Deps.Logger.Error().Err(update.Error).Msg("failed to update server status to failed")
		return
	}
	if update.RowsAffected != 0 && j.server != nil {
		j.Deps.BroadcastServerEvent(j.server, "server.provision_failed", map[string]any{
			"server_id": j.Payload.ServerID,
			"error":     err.Error(),
		})
	}
}

func getMemoryInMB(server *models.Server) int {
	if server.MemoryInMB != nil {
		return *server.MemoryInMB
	}
	return 1024
}

func getPublicIP(server *models.Server) string {
	if server.PublicIPv4 != nil {
		return *server.PublicIPv4
	}
	return ""
}

func getWorkingDir(server *models.Server) string {
	if server.WorkingDirectory != nil {
		return *server.WorkingDirectory
	}
	return ".launch"
}

// getSoftwareStack returns the software stack to install based on server's services.
// This mirrors Laravel's behavior of reading from server.services.
// The stack is sorted by installation order to ensure dependencies are met
// (e.g., PHP is installed before Composer).
func getSoftwareStack(server *models.Server) []types.Software {
	var stack []types.Software

	// Read from server.Services relationship (must be preloaded)
	for _, service := range server.Services {
		software := types.Software(service.Software)
		if software.IsValid() {
			stack = append(stack, software)
		}
	}

	// If no services found (e.g., not preloaded), fall back to defaults
	// Note: These match createPhpServerServices() - Supervisor, Caddy, PHP, Composer, MySQL
	// Redis is NOT included by default (matches Laravel PhpServerType behavior)
	if len(stack) == 0 {
		stack = []types.Software{
			types.SoftwareSupervisor,
			types.SoftwareCaddy2,
			types.SoftwarePhp83,
			types.SoftwareComposer2,
			types.SoftwareMySQL80,
		}
	}

	// Sort by installation order and filter out software with unmet dependencies
	return types.SortSoftwareStack(stack)
}

// NewProvisionServerTask creates an asynq task for provisioning a server.
// Uses TaskID for deduplication to prevent duplicate provisioning
func NewProvisionServerTask(serverID, teamID string, userID *string, sshKeyIDs []string, attempt ...int64) (*asynq.Task, error) {
	taskID, generation := provisionTaskID("provision", serverID, attempt)
	return pkgjobs.TaskWithID(TypeProvisionServer,
		ProvisionServerPayload{
			Attempt:   generation,
			ServerID:  serverID,
			TeamID:    teamID,
			UserID:    userID,
			SSHKeyIDs: sshKeyIDs,
		},
		taskID,
	)
}

// generateAgentPulseURL creates a permanent signed URL for the launch-agent pulse webhook
func generateAgentPulseURL(serverID string) string {
	path := fmt.Sprintf("/webhooks/servers/%s/pulse", serverID)
	return signedurl.PermanentSign(path, nil)
}
