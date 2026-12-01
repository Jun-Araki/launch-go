package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kkz6/launch-go/internal/database/serializers"
	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
	scripttypes "github.com/kkz6/launch-go/internal/modules/script/types"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/stretchr/testify/require"
)

func TestCreateServerPersistsSetupScriptsBeforeConnection(t *testing.T) {
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	provisionTestSigner(t)
	svc, db, existing := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.AutoMigrate(&scriptmodels.Script{}, &models.FirewallRule{}))
	script := scriptmodels.Script{
		BaseModel: basemodels.BaseModel{ID: "saved-setup"},
		UserID:    "creator", Name: "Install extras", RunAs: scripttypes.RunAsUserRoot,
		Content: "echo original",
	}
	require.NoError(t, db.Create(&script).Error)
	response, err := svc.CreateServer(context.Background(), existing.TeamID, "creator", &dto.CreateServerRequest{
		Name: "New server", Provider: types.ProviderCustom.String(), Type: "php",
		IP: "192.0.2.10", PHPVersion: "none", DatabaseType: "none",
		ProvisioningScripts: []dto.ProvisioningScriptRequest{
			{ScriptID: script.ID},
			{Name: "Prepare app", RunAs: "local", Content: "mkdir -p ~/apps"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, string(types.ServerStatusAwaitingConnection), response.Status)
	var stored models.Server
	require.NoError(t, db.First(&stored, "id = ?", response.ID).Error)
	require.Len(t, stored.ProvisioningScripts, 2)
	require.Equal(t, "echo original", stored.ProvisioningScripts[0].Content)
	require.Equal(t, "local", stored.ProvisioningScripts[1].RunAs)
	require.Equal(t, "setup_script_2", stored.ProvisioningScripts[1].StepID)
	// The server response must not expose embedded script content or secrets.
	body, err := json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(body), "echo original")
	require.NotContains(t, string(body), "mkdir -p")
}

func TestCreateServerRejectsSetupScriptsBeforeCreatingResources(t *testing.T) {
	for name, steps := range map[string][]dto.ProvisioningScriptRequest{
		"inaccessible saved script": {{ScriptID: "missing-script"}},
		"conflicting sources":       {{ScriptID: "saved", Content: "echo inline"}},
		"empty inline script":       {{Name: "Empty", Content: " \n "}},
	} {
		t.Run(name, func(t *testing.T) {
			svc, db, existing := serverDeleteFixture(t, types.ProviderCustom)
			require.NoError(t, db.AutoMigrate(&scriptmodels.Script{}, &models.FirewallRule{}))
			_, err := svc.CreateServer(context.Background(), existing.TeamID, "creator", &dto.CreateServerRequest{
				Name: "Rejected server", Provider: types.ProviderCustom.String(), Type: "php",
				IP: "192.0.2.10", ProvisioningScripts: steps,
			})
			require.Error(t, err)
			var servers, services, rules int64
			require.NoError(t, db.Model(&models.Server{}).Count(&servers).Error)
			require.NoError(t, db.Model(&models.InstalledService{}).Count(&services).Error)
			require.NoError(t, db.Model(&models.FirewallRule{}).Count(&rules).Error)
			require.EqualValues(t, 1, servers)
			require.Zero(t, services)
			require.Zero(t, rules)
		})
	}
}

func TestProvisioningScriptsSnapshotContentAndOrder(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.AutoMigrate(&scriptmodels.Script{}))
	script := scriptmodels.Script{
		BaseModel: basemodels.BaseModel{ID: "saved-script"},
		UserID:    "another-user", TeamID: &server.TeamID,
		Name: "Team setup", RunAs: scripttypes.RunAsUserLocal, Content: "echo original",
	}
	require.NoError(t, db.Create(&script).Error)
	snapshot, err := svc.snapshotProvisioningScripts(context.Background(), server.TeamID, "creator", []dto.ProvisioningScriptRequest{
		{ScriptID: script.ID},
		{Name: "Inline", Content: "echo inline\r\n"},
	})
	require.NoError(t, err)
	require.Len(t, snapshot, 2)
	require.Equal(t, "setup_script_1", snapshot[0].StepID)
	require.Equal(t, "local", snapshot[0].RunAs)
	require.Equal(t, "root", snapshot[1].RunAs)
	require.Equal(t, "echo inline\n", snapshot[1].Content)
	server.ProvisioningScripts = snapshot
	require.NoError(t, db.Save(&server).Error)
	require.NoError(t, db.Model(&script).Update("content", "echo changed").Error)
	require.NoError(t, db.Delete(&script).Error)
	var stored models.Server
	require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
	require.Equal(t, snapshot, stored.ProvisioningScripts)
	require.Equal(t, "echo original", stored.ProvisioningScripts[0].Content)
}

func TestProvisioningScriptAccessIsScoped(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.AutoMigrate(&scriptmodels.Script{}))
	otherTeam := "other-team"
	for _, tc := range []struct {
		id, owner string
		team      *string
		allowed   bool
	}{
		{"own-personal", "creator", nil, true},
		{"someone-personal", "other", nil, false},
		{"current-team", "other", &server.TeamID, true},
		{"other-team", "other", &otherTeam, false},
		{"own-other-team", "creator", &otherTeam, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			script := scriptmodels.Script{BaseModel: basemodels.BaseModel{ID: tc.id}, UserID: tc.owner, TeamID: tc.team, Name: "Setup", RunAs: scripttypes.RunAsUserRoot, Content: "true"}
			require.NoError(t, db.Create(&script).Error)
			_, err := svc.snapshotProvisioningScripts(context.Background(), server.TeamID, "creator", []dto.ProvisioningScriptRequest{{ScriptID: tc.id}})
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "unavailable")
			}
		})
	}
}

func TestProvisioningScriptValidation(t *testing.T) {
	svc := &Service{}
	for name, requests := range map[string][]dto.ProvisioningScriptRequest{
		"empty":          {{}},
		"whitespace":     {{Content: " \n "}},
		"both sources":   {{ScriptID: "saved", Content: "echo inline"}},
		"invalid user":   {{Content: "true", RunAs: "root; false"}},
		"multiline name": {{Content: "true", Name: "two\nlines"}},
		"null byte":      {{Content: "true\x00"}},
		"large script":   {{Content: strings.Repeat("a", 262145)}},
		"too many":       make([]dto.ProvisioningScriptRequest, 21),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.snapshotProvisioningScripts(context.Background(), "team", "user", requests)
			require.Error(t, err)
		})
	}
}
