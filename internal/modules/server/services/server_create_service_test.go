package services

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/server/contracts"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

type provisionAccounts struct {
	contracts.RepositoryRegistry
	contracts.ServerProviderRepository
	account *models.ServerProvider
}

func (r provisionAccounts) ServerProvider() contracts.ServerProviderRepository { return r }

func (r provisionAccounts) FindByID(context.Context, string) (*models.ServerProvider, error) {
	if r.account == nil {
		return nil, fiberutil.NotFound()
	}
	return r.account, nil
}

func TestCreateServerRejectsUnavailableConnectionBeforeCreatingResources(t *testing.T) {
	teamID, otherTeam := "team", "other-team"
	for name, account := range map[string]*models.ServerProvider{
		"missing":      nil,
		"other team":   {TeamID: &otherTeam, Connected: true, Provider: types.ProviderVultr},
		"wrong cloud":  {TeamID: &teamID, Connected: true, Provider: types.ProviderLinode},
		"disconnected": {TeamID: &teamID, Provider: types.ProviderVultr},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &Service{repos: provisionAccounts{account: account}}
			_, err := svc.CreateServer(context.Background(), teamID, "user", &dto.CreateServerRequest{
				Provider: "vultr", Type: "php", CredentialID: "account",
			})
			require.ErrorContains(t, err, "Select a connected account")
		})
	}
}

func TestCreateServerRollsBackUnfinishedSetup(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"server", "BEFORE INSERT ON servers"},
		{"missing SSH key", ""},
		{"software", "BEFORE INSERT ON services WHEN NEW.software = 'traefik'"},
		{"firewall", "BEFORE INSERT ON firewall_rules WHEN NEW.name = 'http'"},
		{"SSH key", "BEFORE INSERT ON server_ssh_keys"},
		{"commit", "AFTER INSERT ON servers"},
		{"inaccessible SSH key", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, teamID := initialProvisionFixture(t)
			db := svc.DB()
			account := &models.ServerProvider{Provider: types.ProviderDigitalOcean, TeamID: &teamID, Connected: true, Credentials: `{"token":"fixture"}`}
			require.NoError(t, db.Create(account).Error)
			key := &models.SSHKey{}
			key.TeamID = teamID
			require.NoError(t, db.Create(key).Error)
			noAgent := false
			req := &dto.CreateServerRequest{
				Name: "Cloud server", Provider: "digitalocean", Type: "docker", CredentialID: account.ID,
				SSHKeyIDs: []string{key.ID}, InstallAgent: &noAgent,
			}
			if tc.name == "commit" {
				require.NoError(t, db.Exec("CREATE TABLE commit_guard (server_id TEXT REFERENCES servers(id) DEFERRABLE INITIALLY DEFERRED)").Error)
				require.NoError(t, db.Exec("CREATE TRIGGER stop_setup AFTER INSERT ON servers BEGIN INSERT INTO commit_guard VALUES ('missing'); END").Error)
			} else if tc.trigger != "" {
				require.NoError(t, db.Exec("CREATE TRIGGER stop_setup "+tc.trigger+" BEGIN SELECT RAISE(ABORT, 'injected setup failure'); END").Error)
			} else if tc.name == "missing SSH key" {
				req.SSHKeyIDs = append(req.SSHKeyIDs, "missing")
			} else {
				key := &models.SSHKey{}
				key.TeamID = "another-team"
				require.NoError(t, db.Create(key).Error)
				req.SSHKeyIDs = append(req.SSHKeyIDs, key.ID)
			}
			_, err := svc.CreateServer(t.Context(), teamID, "owner", req)
			require.Error(t, err)
			if tc.trigger == "" {
				require.True(t, fiberutil.IsNotFound(err))
			} else if tc.name == "commit" {
				require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
			} else {
				require.ErrorContains(t, err, "injected setup failure")
			}
			var count int64
			require.NoError(t, db.Model(&models.Server{}).Where("name = ?", req.Name).Count(&count).Error)
			require.Zero(t, count)
			for _, table := range []string{"services", "firewall_rules", "server_ssh_keys"} {
				require.NoError(t, db.Table(table).Count(&count).Error)
				require.Zero(t, count, table)
			}
			queues, err := svc.Queue.Inspector().Queues()
			require.NoError(t, err)
			require.Empty(t, queues)
		})
	}
}

func TestInitialServerServicesPreservesProfiles(t *testing.T) {
	agentVerMu.Lock()
	cached, expires := agentVerCache, agentVerExpires
	agentVerCache, agentVerExpires = "1.2.3", time.Now().Add(time.Hour)
	agentVerMu.Unlock()
	t.Cleanup(func() {
		agentVerMu.Lock()
		defer agentVerMu.Unlock()
		agentVerCache, agentVerExpires = cached, expires
	})

	noAgent := false
	for _, tc := range []struct {
		name               string
		serverType         types.ServerType
		req                dto.CreateServerRequest
		software, defaults []string
	}{
		{"PHP defaults", types.ServerTypePhp, dto.CreateServerRequest{}, []string{"supervisor", "caddy2", "mysql80", "php83", "composer2", "launch_agent"}, []string{"php83"}},
		{"PHP selected", types.ServerTypePhp, dto.CreateServerRequest{DatabaseType: "postgresql16", PHPVersion: "php84", InstallAgent: &noAgent}, []string{"supervisor", "caddy2", "postgresql16", "php84", "composer2"}, []string{"php84"}},
		{"PHP optional components off", types.ServerTypePhp, dto.CreateServerRequest{DatabaseType: "none", PHPVersion: "none", InstallAgent: &noAgent}, []string{"supervisor", "caddy2"}, nil},
		{"database default fallback", types.ServerTypeDatabase, dto.CreateServerRequest{DatabaseType: "unknown"}, []string{"mysql80", "launch_agent"}, nil},
		{"database with no software", types.ServerTypeDatabase, dto.CreateServerRequest{DatabaseType: "none", InstallAgent: &noAgent}, nil, nil},
		{"Docker", types.ServerTypeDocker, dto.CreateServerRequest{}, []string{"docker", "traefik", "launch_agent"}, []string{"docker", "traefik"}},
		{"load balancer", types.ServerTypeLoadBalancer, dto.CreateServerRequest{InstallAgent: &noAgent}, []string{"caddy2_lb"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var software, defaults []string
			for _, svc := range initialServerServices(t.Context(), tc.serverType, &tc.req) {
				software = append(software, svc.Software)
				if svc.IsDefault {
					defaults = append(defaults, svc.Software)
				}
				require.Equal(t, types.ServiceStatusPending, svc.Status)
				if svc.Software == types.SoftwareLaunchAgent.String() {
					require.Equal(t, "1.2.3", svc.Version)
				}
			}
			require.Equal(t, tc.software, software)
			require.Equal(t, tc.defaults, defaults)
		})
	}
}
