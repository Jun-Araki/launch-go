package services

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

func TestSettingsEditPreservesConcurrentCloudProvisionClaim(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderDigitalOcean)
	require.NoError(t, db.Model(server).Updates(map[string]any{
		"initial_provision_pending": true, "cloud_create_state": models.CloudCreateReady,
		"status": types.ServerStatusNew, "auto_update": true, "monitoring_enabled": true,
	}).Error)
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:claim_vm", func(tx *gorm.DB) {
		require.NoError(t, tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE servers SET initial_provision_pending = false, cloud_create_state = ?, status = ? WHERE id = ?",
			models.CloudCreatePending, types.ServerStatusStarting, server.ID).Error)
	}))

	name, description, disabled, port := "renamed", "", false, 2222
	response, err := svc.UpdateServer(t.Context(), server.ID, server.TeamID, "owner", &dto.UpdateServerRequest{
		Name: &name, Description: &description, MonitoringEnabled: &disabled, AutoUpdate: &disabled, SSHPort: &port,
	})
	require.NoError(t, err)
	require.Equal(t, name, response.Name)
	require.Equal(t, string(types.ServerStatusStarting), response.Status)
	require.Equal(t, port, response.SSHPort)
	require.False(t, response.AutoUpdate)
	require.False(t, response.MonitoringEnabled)
	var saved models.Server
	require.NoError(t, db.First(&saved, "id = ?", server.ID).Error)
	require.NotNil(t, saved.Description)
	require.Equal(t, description, *saved.Description)
	require.Equal(t, models.CloudCreatePending, saved.CloudCreateState)
	require.False(t, saved.InitialProvisionPending)
}

func TestSettingsEditKeepsTeamScopeAndHandlesEmptyPatch(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderDigitalOcean)
	response, err := svc.UpdateServer(t.Context(), server.ID, server.TeamID, "owner", &dto.UpdateServerRequest{})
	require.NoError(t, err)
	require.Equal(t, server.Name, response.Name)
	name := "other"
	_, err = svc.UpdateServer(t.Context(), server.ID, "other-team", "owner", &dto.UpdateServerRequest{Name: &name})
	require.True(t, fiberutil.IsNotFound(err))
	require.NoError(t, db.Migrator().DropTable(&models.Server{}))
	_, err = svc.UpdateServer(t.Context(), server.ID, server.TeamID, "owner", &dto.UpdateServerRequest{Name: &name})
	require.Error(t, err)
}
