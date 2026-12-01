package services

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/apperror"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/service"
	"github.com/kkz6/launch-go/tests/testutil"
)

func TestProvisioningFirewallRulesMatchTheConfiguredSources(t *testing.T) {
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "192.0.2.10,2001:db8:1::/64,192.0.2.10")
	rules, err := defaultFirewallRules(2222)
	require.NoError(t, err)
	require.Len(t, rules, 4)
	for i, src := range []string{"192.0.2.10/32", "2001:db8:1::/64"} {
		view := dto.ToFirewallRuleResponse(&rules[i])
		require.True(t, view.IsManaged)
		require.Equal(t, "SSH · Launchctl management", view.Name)
		require.Equal(t, src, *view.FromIPv4)
		require.Equal(t, "2222", *view.Port)
		require.Equal(t, "allow proto tcp from "+src+" to any port 2222", view.UfwRule)
	}
	for i, port := range []string{"80", "443"} {
		require.False(t, rules[i+2].IsManaged)
		require.Equal(t, port, rules[i+2].Port)
		require.Equal(t, "0.0.0.0", *rules[i+2].FromIPv4)
		require.Equal(t, "0", *rules[i+2].Mask)
	}
	for _, reserved := range []int{80, 443} {
		_, err := defaultFirewallRules(reserved)
		require.True(t, fiberutil.IsValidationError(err))
	}
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "")
	_, err = defaultFirewallRules(22)
	require.Error(t, err)
}

func TestManageFirewallRulesProtectsOnlyLaunchctlAccess(t *testing.T) {
	ctx := context.Background()
	db := testutil.SQLite(t, &models.Server{}, &models.InstalledService{}, &models.FirewallRule{})
	logger := zerolog.Nop()
	svc := NewService(ServiceDeps{Dependencies: service.Dependencies{DB: db, Logger: &logger}, Repos: repositories.NewRegistry(db)})
	sshPort := 2222
	server := &models.Server{Name: "example", Provider: types.ProviderCustom, SSHPort: &sshPort}
	server.TeamID = "team"
	require.NoError(t, db.Create(server).Error)
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "192.0.2.10,2001:db8:1::/64")
	rules, err := defaultFirewallRules(sshPort)
	require.NoError(t, err)
	for i := range rules {
		rules[i].ServerID = server.ID
	}
	require.NoError(t, db.Create(&rules).Error)
	otherPort := 22
	_, err = svc.UpdateServer(ctx, server.ID, server.TeamID, "", &dto.UpdateServerRequest{SSHPort: &otherPort})
	require.True(t, fiberutil.IsConflict(err), "%v", err)
	req := &dto.UpdateFirewallRuleRequest{Name: strPtr("new name")}
	_, err = svc.UpdateFirewallRule(ctx, rules[0].ID, server.ID, server.TeamID, "", req)
	require.True(t, fiberutil.IsConflict(err), "%v", err)
	err = svc.DeleteFirewallRule(ctx, rules[0].ID, server.ID, server.TeamID, "")
	require.True(t, fiberutil.IsConflict(err), "%v", err)
	for _, tc := range []struct {
		action, port, from string
	}{
		{"allow", "2222", "192.0.2.10"},
		{"allow", "2222/tcp", "2001:0db8:1::/64"},
		{"deny", "2222", ""},
		{"reject", "2221:2223", "192.0.2.0/24"},
		{"deny", "443,2222", "2001:db8:1::23"},
		{"reject", "2222-2223", "2001:db8:1::23"},
		{"reject", "any", "2001:db8:1::23"},
	} {
		_, err := svc.CreateFirewallRule(ctx, server.ID, server.TeamID, "", &dto.CreateFirewallRuleRequest{
			Name: "overlaps management", Action: tc.action, Port: tc.port, FromIPv4: strPtr(tc.from),
		})
		require.Truef(t, fiberutil.IsConflict(err), "rule %v: %v", tc, err)
	}
	for _, tc := range []struct {
		action, port, from string
	}{
		{"allow", "2222", "198.51.100.0/24"},
		{"deny", "2222", "2001:db8:2::1"},
		{"deny", "3306", "192.0.2.10"},
		{"deny", "2222/udp", "192.0.2.10"},
	} {
		res, err := svc.CreateFirewallRule(ctx, server.ID, server.TeamID, "", &dto.CreateFirewallRuleRequest{
			Name: "custom rule", Action: tc.action, Port: tc.port, FromIPv4: strPtr(tc.from),
		})
		require.NoError(t, err)
		require.False(t, res.IsManaged)
		_, err = svc.UpdateFirewallRule(ctx, res.ID, server.ID, server.TeamID, "", req)
		require.NoError(t, err)
		require.NoError(t, svc.DeleteFirewallRule(ctx, res.ID, server.ID, server.TeamID, ""))
	}
	for _, req := range []*dto.CreateFirewallRuleRequest{
		{Name: "invalid range", Action: "deny", Port: "80:53"},
		{Name: "invalid source", Action: "deny", Port: "2222", FromIPv4: strPtr("invalid")},
	} {
		_, err := svc.CreateFirewallRule(ctx, server.ID, server.TeamID, "", req)
		require.True(t, fiberutil.IsValidationError(err), "%v", err)
	}
	// A legacy SSH rule follows the same user-editable path as before.
	old := models.Server{Name: "legacy", Provider: types.ProviderCustom}
	old.TeamID = server.TeamID
	require.NoError(t, db.Create(&old).Error)
	res, err := svc.CreateFirewallRule(ctx, old.ID, old.TeamID, "", &dto.CreateFirewallRuleRequest{
		Name: "ssh", Port: "22", Action: "allow", FromIPv4: strPtr("192.0.2.10"),
	})
	require.NoError(t, err)
	require.NoError(t, svc.DeleteFirewallRule(ctx, res.ID, old.ID, old.TeamID, ""))
	t.Run("surface an unreadable management policy", func(t *testing.T) {
		req := &dto.CreateFirewallRuleRequest{Name: "ssh", Action: "allow", Port: "2222", FromIPv4: strPtr("198.51.100.4")}
		require.NoError(t, db.Model(&rules[0]).Update("from_ipv4", "invalid-cidr").Error)
		_, err := svc.CreateFirewallRule(ctx, server.ID, server.TeamID, "", req)
		require.Error(t, err)
		require.NoError(t, db.Migrator().DropTable(&models.FirewallRule{}))
		_, err = svc.CreateFirewallRule(ctx, server.ID, server.TeamID, "", req)
		require.Error(t, err)
		_, err = svc.UpdateServer(ctx, server.ID, server.TeamID, "", &dto.UpdateServerRequest{SSHPort: &otherPort})
		require.Error(t, err)
	})
}

func TestCreateWithFirewallRulesRollsBackServerOnInsertFailure(t *testing.T) {
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db := testutil.SQLite(t, &models.Server{}, &models.FirewallRule{})
	require.NoError(t, db.Migrator().DropTable(&models.FirewallRule{}))
	logger := zerolog.Nop()
	svc := NewService(ServiceDeps{Dependencies: service.Dependencies{DB: db, Logger: &logger}, Repos: repositories.NewRegistry(db)})
	req := &dto.CreateServerRequest{Name: "new", Provider: types.ProviderCustom.String(), Type: "docker", IP: "192.0.2.200"}
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "")
	_, err := svc.CreateServer(context.Background(), "team", "user", req)
	require.ErrorIs(t, err, apperror.ErrServiceUnavailable)
	t.Setenv("LAUNCHCTL_SSH_MANAGEMENT_CIDRS", "192.0.2.10")
	_, err = svc.CreateServer(context.Background(), "team", "user", req)
	require.ErrorContains(t, err, "firewall_rules")
	var count int64
	require.NoError(t, db.Model(&models.Server{}).Count(&count).Error)
	require.Zero(t, count)
}
