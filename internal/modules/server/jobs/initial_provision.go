package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/queue"
)

func pendingInitialProvisions(db *gorm.DB) *gorm.DB {
	return db.Model(&models.Server{}).
		Where("initial_provision_pending AND archived_at IS NULL AND status = ? AND cloud_create_state = ? AND provider <> ?",
			types.ServerStatusNew, models.CloudCreateReady, types.ProviderCustom)
}

func DispatchInitialProvision(ctx context.Context, db *gorm.DB, client *queue.Client, serverID string) error {
	if client == nil {
		return errors.New("provisioning queue is unavailable")
	}
	db = db.WithContext(ctx)
	pending := pendingInitialProvisions(db).Where("id = ?", serverID).Session(&gorm.Session{})
	var server models.Server
	err := pending.Select("id", "team_id", "user_id", "server_provider_id", "provision_attempt").Take(&server).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	original := pending.Where("provision_attempt = ? AND team_id = ?", server.ProvisionAttempt, server.TeamID)
	if server.ServerProviderID == nil || *server.ServerProviderID == "" {
		return original.Where("(server_provider_id IS NULL OR server_provider_id = '')").Updates(map[string]any{
			"initial_provision_pending": false, "status": types.ServerStatusFailed,
			"provision_error": "This server needs its cloud provider connection before provisioning can resume.",
		}).Error
	}
	var keys []string
	if err := db.Model(&models.SSHKey{}).
		Joins("JOIN server_ssh_keys ON server_ssh_keys.ssh_key_id = ssh_keys.id").
		Where("server_ssh_keys.server_id = ? AND ssh_keys.team_id = ?", server.ID, server.TeamID).
		Order("ssh_keys.id").Pluck("ssh_keys.id", &keys).Error; err != nil {
		return err
	}
	enqueue := func(attempt int64) error {
		id, _ := provisionTaskID("create_on_provider", server.ID, []int64{attempt})
		return dispatchProvisioningTask(ctx, client, id, func() (*asynq.Task, error) {
			return NewCreateOnProviderTask(server.ID, server.TeamID, *server.ServerProviderID, &server.UserID, keys, attempt)
		})
	}
	if err := enqueue(server.ProvisionAttempt); !errors.Is(err, errProvisionDeliveryEnded) {
		return err
	}

	attempt := server.ProvisionAttempt + 1
	advanced := original.Where("server_provider_id = ?", *server.ServerProviderID).Update("provision_attempt", attempt)
	if advanced.Error != nil || advanced.RowsAffected == 0 {
		return advanced.Error
	}
	return enqueue(attempt)
}

func ReconcileInitialProvisioning(ctx context.Context, db *gorm.DB, client *queue.Client) error {
	var firstError error
	var servers []models.Server
	scan := pendingInitialProvisions(db.WithContext(ctx)).Select("id").FindInBatches(&servers, 100, func(_ *gorm.DB, _ int) error {
		for _, server := range servers {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := DispatchInitialProvision(ctx, db, client, server.ID); err != nil && firstError == nil {
				firstError = fmt.Errorf("dispatch initial provisioning for server %s: %w", server.ID, err)
			}
		}
		return nil
	})
	return errors.Join(firstError, scan.Error)
}
