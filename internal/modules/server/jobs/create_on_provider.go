package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/providers"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/retry"
)

const TypeCreateOnProvider = "server:create_on_provider"

type CreateOnProviderPayload struct {
	Attempt          int64    `json:"attempt,omitempty"`
	ServerID         string   `json:"server_id"`
	TeamID           string   `json:"team_id"`
	UserID           *string  `json:"user_id,omitempty"`
	SSHKeyIDs        []string `json:"ssh_key_ids,omitempty"`
	ServerProviderID string   `json:"server_provider_id,omitempty"`
}

// CreateOnProviderJob creates a server on the cloud provider.
// This job handles the API call to create the server instance.
type CreateOnProviderJob struct {
	Deps    *JobDeps
	Payload CreateOnProviderPayload

	server *models.Server
}

func NewCreateOnProviderJob(p CreateOnProviderPayload) pkgjobs.Handler {
	return &CreateOnProviderJob{Deps: deps, Payload: p}
}

var errLoadCloudServer = errors.New("find server for provisioning")
var errCloudCreateUnconfirmed = errors.New("could not confirm cloud server creation")
var errCloudInstanceMissing = errors.New("saved instance no longer exists at the provider")
var errCloudDeletionIncomplete = errors.New("provider has not finished removing the previous instance")

func (j *CreateOnProviderJob) Handle(ctx context.Context) error {
	j.server = nil
	var server models.Server
	err := j.Deps.DB.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND team_id = ?", j.Payload.ServerID, j.Payload.TeamID).First(&server).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errLoadCloudServer, err)
	}
	if server.ProvisionAttempt != j.Payload.Attempt || server.ArchivedAt != nil || server.Provider == types.ProviderCustom ||
		(server.Status != types.ServerStatusNew && server.Status != types.ServerStatusStarting) {
		return nil
	}
	if j.Payload.ServerProviderID == "" || server.ServerProviderID == nil || *server.ServerProviderID != j.Payload.ServerProviderID {
		return errors.New("cloud provider connection does not match server")
	}
	j.server = &server
	if server.CloudCreateState == models.CloudCreatePending {
		return errCloudCreateUnconfirmed
	}

	account, err := j.Deps.Repos.ServerProvider().FindByID(ctx, j.Payload.ServerProviderID)
	if err != nil {
		return fmt.Errorf("find cloud provider connection: %w", err)
	}
	if !account.CanProvision(server.TeamID, server.Provider) {
		return errors.New("cloud provider connection is unavailable")
	}
	var credentials map[string]any
	if json.Unmarshal([]byte(account.Credentials.String()), &credentials) != nil || len(credentials) == 0 {
		return errors.New("cloud provider credentials are invalid")
	}
	provider, err := j.Deps.ProviderFactory.Create(server.Provider)
	if err != nil {
		return err
	}
	id, err := providers.ProvisionInstanceID(&server)
	if err != nil {
		return err
	}
	if id != "" {
		ip, lookupErr := provider.GetPublicIPv4(ctx, &server, credentials)
		if server.CloudCreateState == models.CloudCreateDeleted {
			if lookupErr == nil {
				return errCloudDeletionIncomplete
			}
			if !providers.IsInstanceNotFound(lookupErr) {
				return fmt.Errorf("verify removal of previous instance: %w", lookupErr)
			}
			return j.createInstance(ctx, provider, credentials)
		}
		if providers.IsInstanceNotFound(lookupErr) {
			return fmt.Errorf("%w: %w", errCloudInstanceMissing, lookupErr)
		}
		if lookupErr != nil {
			return fmt.Errorf("verify saved instance: %w", lookupErr)
		}
		return j.continueSetup(ctx, provider, credentials, ip)
	}
	if server.CloudCreateState != models.CloudCreateReady &&
		!(server.CloudCreateState == "" && server.Status == types.ServerStatusNew && j.Payload.Attempt == 0) {
		return errCloudCreateUnconfirmed
	}
	return j.createInstance(ctx, provider, credentials)
}

func (j *CreateOnProviderJob) scope(db *gorm.DB) *gorm.DB {
	return db.Model(&models.Server{}).
		Where("id = ? AND team_id = ? AND server_provider_id = ? AND provision_attempt = ? AND archived_at IS NULL",
			j.Payload.ServerID, j.Payload.TeamID, j.Payload.ServerProviderID, j.Payload.Attempt)
}

func (j *CreateOnProviderJob) createInstance(ctx context.Context, provider providers.Provider, credentials map[string]any) error {
	claim := j.scope(j.Deps.DB.WithContext(ctx)).Where("status = ? AND cloud_create_state = ?", j.server.Status, j.server.CloudCreateState).
		Updates(map[string]any{
			"status": types.ServerStatusStarting, "cloud_create_state": models.CloudCreatePending,
			"initial_provision_pending": false,
		})
	if claim.Error != nil || claim.RowsAffected == 0 {
		return claim.Error
	}
	result, err := provider.Create(ctx, j.server, credentials)
	if err != nil {
		if !providers.IsDefinitiveCreateRejection(err) {
			return fmt.Errorf("%w: %w", errCloudCreateUnconfirmed, err)
		}
		retryState := models.CloudCreateReady
		if j.server.CloudCreateState == models.CloudCreateDeleted {
			retryState = models.CloudCreateDeleted
		}
		if restoreErr := j.scope(j.Deps.DB.WithContext(ctx)).Where("cloud_create_state = ?", models.CloudCreatePending).
			Update("cloud_create_state", retryState).Error; restoreErr != nil {
			return fmt.Errorf("record rejected create: %w", errors.Join(err, restoreErr))
		}
		return fmt.Errorf("create cloud server: %w", err)
	}
	if result == nil || result.ProviderServerID == "" {
		return errCloudCreateUnconfirmed
	}

	providerData := j.server.ProviderData
	if providerData == nil {
		providerData = make(map[string]any)
	}
	if result.SSHKeyID != "" {
		providerData["ssh_key_id"] = result.SSHKeyID
	}
	for k, v := range result.ProviderData {
		providerData[k] = v
	}
	providerData["provider_server_id"] = result.ProviderServerID
	j.server.ProviderData = providerData
	if _, err := providers.ProvisionInstanceID(j.server); err != nil {
		return fmt.Errorf("%w: %w", errCloudCreateUnconfirmed, err)
	}
	j.server.Connected = false

	updates := map[string]any{
		"provider_data":      providerData,
		"connected":          false,
		"public_ipv4":        nil,
		"private_ipv4":       nil,
		"host_key":           "",
		"cloud_create_state": models.CloudCreateCreated,
		"status":             types.ServerStatusStarting,
		"provision_error":    nil,
		// A new VM needs every setup script, even if a removed host completed
		// some of them before a previous provisioning failure.
		"completed_provision_steps": dbtype.JSONStringSlice{},
	}

	if result.PublicKey != "" {
		updates["public_key"] = dbtype.EncryptedString(result.PublicKey)
	}
	if result.PrivateKey != "" {
		updates["private_key"] = dbtype.EncryptedString(result.PrivateKey)
	}
	if result.CPUCores > 0 {
		updates["cpu_cores"] = result.CPUCores
	}
	if result.MemoryMB > 0 {
		updates["memory_in_mb"] = result.MemoryMB
	}
	if result.DiskGB > 0 {
		updates["storage_in_gb"] = result.DiskGB
	}

	if result.PublicIPv4 != "" {
		updates["public_ipv4"] = result.PublicIPv4
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	save := j.scope(j.Deps.DB.WithContext(saveCtx)).Where("cloud_create_state = ? AND status IN ?", models.CloudCreatePending,
		[]types.ServerStatus{types.ServerStatusStarting, types.ServerStatusFailed}).Updates(updates)
	if save.Error != nil {
		return fmt.Errorf("%w: persist cloud instance: %w", errCloudCreateUnconfirmed, save.Error)
	}
	if save.RowsAffected == 0 {
		return fmt.Errorf("server changed before saving cloud instance %s", result.ProviderServerID)
	}
	j.Deps.BroadcastServerEvent(j.server, "server.created_on_provider", map[string]any{
		"provider_server_id": result.ProviderServerID, "public_ipv4": result.PublicIPv4,
	})
	return j.continueSetup(ctx, provider, credentials, result.PublicIPv4)
}

func (j *CreateOnProviderJob) continueSetup(ctx context.Context, provider providers.Provider, credentials map[string]any, ip string) error {
	if ip == "" {
		var err error
		ip, err = retry.WithBackoff(ctx, retry.ServerConnectionRetry, func() (string, error) {
			ip, err := provider.GetPublicIPv4(ctx, j.server, credentials)
			if err == nil && ip == "" {
				err = errors.New("no public IP available yet")
			}
			return ip, err
		})
		if err != nil {
			return fmt.Errorf("get cloud server address: %w", err)
		}
	}
	prefix := "wait_connect"
	build := func() (*asynq.Task, error) {
		return NewWaitForServerToConnectTask(j.Payload.ServerID, j.Payload.TeamID, j.Payload.ServerProviderID, j.Payload.UserID, j.Payload.SSHKeyIDs, j.Payload.Attempt)
	}
	if j.server.Connected {
		prefix = "provision"
		build = func() (*asynq.Task, error) {
			return NewProvisionServerTask(j.Payload.ServerID, j.Payload.TeamID, j.Payload.UserID, j.Payload.SSHKeyIDs, j.Payload.Attempt)
		}
	}
	id, _ := provisionTaskID(prefix, j.Payload.ServerID, []int64{j.Payload.Attempt})
	active := func(db *gorm.DB) *gorm.DB {
		return j.scope(db).Where("status IN ?", []types.ServerStatus{types.ServerStatusStarting, types.ServerStatusNew})
	}
	updated := active(j.Deps.DB.WithContext(ctx)).Updates(map[string]any{
		"status": types.ServerStatusStarting, "public_ipv4": ip, "cloud_create_state": models.CloudCreateCreated,
	})
	if updated.Error != nil || updated.RowsAffected == 0 {
		return updated.Error
	}
	return withProvisioningLock(active(j.Deps.DB.WithContext(ctx)), func(_ *gorm.DB, _ *models.Server) error {
		return dispatchProvisioningTask(ctx, j.Deps.Queue, id, build)
	})
}

func (j *CreateOnProviderJob) Failed(ctx context.Context, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if j.server == nil && (!errors.Is(err, errLoadCloudServer) || errors.Is(err, gorm.ErrRecordNotFound)) {
		return
	}
	j.Deps.Logger.Error().Err(err).Str("server_id", j.Payload.ServerID).Msg("cloud provisioning failed")
	var friendly string
	failed := false
	active := j.scope(j.Deps.DB.WithContext(ctx)).Where("status IN ?", []types.ServerStatus{types.ServerStatusNew, types.ServerStatusStarting})
	updateErr := withProvisioningLock(active, func(tx *gorm.DB, current *models.Server) error {
		if j.server != nil && j.server.CloudCreateState == models.CloudCreatePending && current.CloudCreateState != models.CloudCreatePending {
			return nil
		}
		if j.Deps.Queue != nil {
			queued, _ := queuedProvisioningStep(j.Deps.Queue.Inspector(), current.ID, current.ProvisionAttempt, "wait_connect", "provision")
			if queued {
				return nil
			}
		}
		j.server = current
		friendly = providers.FriendlyError(current.Provider, err)
		switch {
		case errors.Is(err, errCloudCreateUnconfirmed):
			friendly = providers.UnconfirmedCreateMessage
		case errors.Is(err, errCloudInstanceMissing):
			friendly = "The saved server could not be found at the provider. Check the connected provider account and contact support before creating a replacement."
		case errors.Is(err, errCloudDeletionIncomplete):
			friendly = "The previous server is still present at the provider. Retry after its removal is complete."
		}
		updated := tx.Model(current).Updates(map[string]any{
			"status": types.ServerStatusFailed, "provision_error": friendly, "initial_provision_pending": false,
		})
		failed = updated.RowsAffected == 1
		return updated.Error
	})
	if updateErr != nil {
		j.Deps.Logger.Error().Err(updateErr).Msg("persist cloud provisioning failure")
	} else if failed {
		j.Deps.BroadcastServerEvent(j.server, "server.create_failed", map[string]any{"error": friendly, "friendly_error": friendly})
	}
}

// NewCreateOnProviderTask creates an asynq task for creating a server on the provider
// Uses TaskID for deduplication to prevent duplicate server creation
func NewCreateOnProviderTask(serverID, teamID string, serverProviderID string, userID *string, sshKeyIDs []string, attempt ...int64) (*asynq.Task, error) {
	id, generation := provisionTaskID("create_on_provider", serverID, attempt)
	return pkgjobs.Task(TypeCreateOnProvider, CreateOnProviderPayload{
		Attempt:          generation,
		ServerID:         serverID,
		TeamID:           teamID,
		ServerProviderID: serverProviderID,
		UserID:           userID,
		SSHKeyIDs:        sshKeyIDs,
	}, asynq.TaskID(id))
}
