package jobs

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	servertemplates "github.com/kkz6/launch-go/internal/modules/server/tasks/templates"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/signedurl"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/templates"
	"github.com/kkz6/launch-go/tests/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

func TestProvisionSSHPolicyUsesEnrollmentSnapshot(t *testing.T) {
	host, subnet, anywhere, zero := "192.0.2.12/32", "2001:db8::/64", "0.0.0.0", "0"
	managed := models.FirewallRule{IsManaged: true, Action: types.RuleActionAllow, Port: "2222", FromIPv4: &host}
	second := managed
	second.FromIPv4 = &subnet
	legacy := models.FirewallRule{Name: "ssh", Action: types.RuleActionAllow, Port: "2222", FromIPv4: &anywhere, Mask: &zero}
	customer := models.FirewallRule{Name: "VPN", Action: types.RuleActionAllow, Port: "2222", FromIPv4: &subnet}
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "203.0.113.10")
	sources, err := provisionSSHSources([]models.FirewallRule{managed, second, customer}, 2222)
	require.NoError(t, err)
	require.Equal(t, []string{host, subnet}, sources)
	sources, err = provisionSSHSources([]models.FirewallRule{legacy}, 2222)
	require.NoError(t, err)
	require.Nil(t, sources)
	for _, rules := range [][]models.FirewallRule{
		nil, {customer},
		{{IsManaged: true, Port: "22", Action: types.RuleActionAllow, FromIPv4: &host}},
		{{IsManaged: true, Port: "2222", Action: types.RuleActionDeny, FromIPv4: &host}},
		{{IsManaged: true, Port: "2222", Action: types.RuleActionAllow}},
		{{IsManaged: true, Port: "2222", Action: types.RuleActionAllow, FromIPv4: &anywhere}, legacy},
	} {
		_, err := provisionSSHSources(rules, 2222)
		require.Error(t, err)
	}
}

func TestProvisionJobBuildsTaskWithStoredManagementSources(t *testing.T) {
	if !templates.Has("server", "provision/configure_firewall.sh") {
		require.NoError(t, templates.Register("server", servertemplates.FS, nil))
	}
	previous := signedurl.GetDefaultSigner()
	signedurl.SetDefaultSigner(signedurl.NewSigner("test-key"))
	t.Cleanup(func() { signedurl.SetDefaultSigner(previous) })
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	for _, kind := range []string{"php", "docker"} {
		t.Run(kind, func(t *testing.T) {
			db := testutil.SQLite(t, &models.Server{}, &models.InstalledService{}, &models.FirewallRule{}, &models.Task{})
			logger := zerolog.Nop()
			server := models.Server{Name: "fixture", Type: &kind}
			require.NoError(t, db.Create(&server).Error)
			client := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = client.Close() })
			job := ProvisionServerJob{
				Deps:    NewJobDepsWithParams(db, repositories.NewRegistry(db), &logger, nil, &taskrunner.Dispatcher{}, nil, client),
				Payload: ProvisionServerPayload{ServerID: server.ID},
			}
			ctx := context.Background()
			// Missing rules must stop before a script is saved or dispatched.
			require.ErrorContains(t, job.Handle(ctx), "SSH")
			source := "192.0.2.17/32"
			rule := models.FirewallRule{IsManaged: true, Port: "22", Action: types.RuleActionAllow, FromIPv4: &source}
			rule.ServerID = server.ID
			require.NoError(t, db.Create(&rule).Error)
			// The fixture has no SSH endpoint. Inspect the persisted script at the dispatch boundary.
			require.ErrorContains(t, job.Handle(ctx), "no public IP")
			var task models.Task
			require.NoError(t, db.Where("server_id = ?", server.ID).First(&task).Error)
			require.Contains(t, task.Script.String(), "apply 22 "+source)
			require.NotContains(t, task.Script.String(), "sudo ufw allow 22")
			require.NoError(t, db.Migrator().DropTable(&models.FirewallRule{}))
			require.ErrorContains(t, job.Handle(ctx), "load provision firewall rules")
		})
	}
}
