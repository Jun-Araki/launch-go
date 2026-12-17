package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/providers"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/launch/sshkey"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/service"
)

func serverDeleteFixture(t *testing.T, provider types.ServerProvider) (*Service, *gorm.DB, models.Server) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&models.Server{}, &models.InstalledService{}))
	require.NoError(t, db.Exec("PRAGMA foreign_keys = ON").Error)
	require.NoError(t, db.Exec("CREATE TABLE sites (id text PRIMARY KEY, server_id text REFERENCES servers(id) ON DELETE CASCADE, uninstallation_requested_at timestamp)").Error)
	require.NoError(t, db.Exec("CREATE TABLE docker_projects (id text PRIMARY KEY, server_id text REFERENCES servers(id) ON DELETE CASCADE, deleted_at timestamp)").Error)
	server := models.Server{BaseModel: basemodels.BaseModel{ID: "server-delete"}, TeamScoped: basemodels.TeamScoped{TeamID: "customer-team"}, Name: "Customer server", Provider: provider, Status: types.ServerStatusRunning}
	require.NoError(t, db.Create(&server).Error)
	log := zerolog.Nop()
	svc := NewService(ServiceDeps{Dependencies: service.Dependencies{DB: db, Logger: &log}, Repos: repositories.NewRegistry(db)})
	return svc, db, server
}

func TestDeleteServerChecksResourcesAndScopeBeforeMutation(t *testing.T) {
	for _, tc := range []struct{ name, setup, team string }{
		{"sites", "INSERT INTO sites (id, server_id) VALUES ('site', 'server-delete')", "customer-team"},
		{"projects", "INSERT INTO docker_projects (id, server_id) VALUES ('project', 'server-delete')", "customer-team"},
		{"wrong team", "", "other-team"},
		{"provisioning", "UPDATE servers SET status = 'provisioning'", "customer-team"},
		{"starting", "UPDATE servers SET status = 'starting'", "customer-team"},
		{"already deleting", "UPDATE servers SET status = 'deleting'", "customer-team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, server := serverDeleteFixture(t, types.ProviderCustom)
			if tc.setup != "" {
				require.NoError(t, db.Exec(tc.setup).Error)
			}
			var before models.Server
			require.NoError(t, db.First(&before, "id = ?", server.ID).Error)
			require.Error(t, svc.DeleteServer(context.Background(), server.ID, tc.team, "admin"))
			var after models.Server
			require.NoError(t, db.First(&after, "id = ?", server.ID).Error)
			require.Equal(t, before.Status, after.Status)
		})
	}
}

func TestDeleteCustomServerOnlyRemovesRequestedRecord(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.Exec("INSERT INTO docker_projects VALUES ('old-project', 'server-delete', CURRENT_TIMESTAMP)").Error)
	other := server
	other.ID = "other-server"
	require.NoError(t, db.Create(&other).Error)
	require.NoError(t, svc.DeleteServer(context.Background(), server.ID, server.TeamID, "admin"))
	var count int64
	require.NoError(t, db.Model(&models.Server{}).Where("id = ?", server.ID).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, db.First(&models.Server{}, "id = ?", other.ID).Error)
}

func TestCloudServerDeleteQueuesActorAndRejectsDuplicate(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderHetzner)
	attachTestQueue(t, svc)
	require.NoError(t, svc.DeleteServer(context.Background(), server.ID, server.TeamID, "staff-admin"))
	require.Error(t, svc.DeleteServer(context.Background(), server.ID, server.TeamID, "staff-admin"))
	tasks, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	var payload jobs.DeleteServerPayload
	require.NoError(t, json.Unmarshal(tasks[0].Payload, &payload))
	require.Equal(t, server.TeamID, payload.TeamID)
	require.NotNil(t, payload.UserID)
	require.Equal(t, "staff-admin", *payload.UserID)
	var stored models.Server
	require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusDeleting, stored.Status)
}

func TestCloudServerQueueFailurePreservesRecordAndStatus(t *testing.T) {
	for _, configured := range []bool{false, true} {
		svc, db, server := serverDeleteFixture(t, types.ProviderHetzner)
		if configured {
			redis := miniredis.RunT(t)
			redis.SetError("ERR queue unavailable")
			svc.Queue = queue.NewClient(config.RedisConfig{Address: redis.Addr()})
			t.Cleanup(func() { require.NoError(t, svc.Queue.Close()) })
		}
		require.Error(t, svc.DeleteServer(context.Background(), server.ID, server.TeamID, "admin"))
		var stored models.Server
		require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
		require.Equal(t, types.ServerStatusRunning, stored.Status)
	}
}

func TestRemoveCloudServerRecordNeedsNeitherConnectionCredentialsNorQueue(t *testing.T) {
	for _, configuredQueue := range []bool{false, true} {
		svc, db, server := serverDeleteFixture(t, types.ProviderDigitalOcean)
		require.False(t, server.Connected)
		require.Nil(t, server.ServerProviderID)
		if configuredQueue {
			attachTestQueue(t, svc)
		}
		other := server
		other.ID = "other-server"
		require.NoError(t, db.Create(&other).Error)
		require.NoError(t, svc.RemoveServerRecord(context.Background(), server.ID, server.TeamID, "staff-admin"))
		var count int64
		require.NoError(t, db.Model(&models.Server{}).Where("id = ?", server.ID).Count(&count).Error)
		require.Zero(t, count)
		require.NoError(t, db.First(&models.Server{}, "id = ?", other.ID).Error)
		if configuredQueue {
			queues, err := svc.Queue.Inspector().Queues()
			require.NoError(t, err)
			require.Empty(t, queues, "local removal must never enqueue provider deletion")
		}
	}
}

func TestRemoveServerRecordPreservesResourceLifecycleAndTeamGuards(t *testing.T) {
	for _, tc := range []struct{ name, setup, team string }{
		{"pending site uninstall", "INSERT INTO sites VALUES ('site', 'server-delete', CURRENT_TIMESTAMP)", "customer-team"},
		{"wrong team", "", "other-team"},
		{"provisioning", "UPDATE servers SET status = 'provisioning'", "customer-team"},
		{"starting", "UPDATE servers SET status = 'starting'", "customer-team"},
		{"already deleting", "UPDATE servers SET status = 'deleting'", "customer-team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, server := serverDeleteFixture(t, types.ProviderDigitalOcean)
			if tc.setup != "" {
				require.NoError(t, db.Exec(tc.setup).Error)
			}
			var before models.Server
			require.NoError(t, db.First(&before, "id = ?", server.ID).Error)
			require.Error(t, svc.RemoveServerRecord(context.Background(), server.ID, tc.team, "admin"))
			var after models.Server
			require.NoError(t, db.First(&after, "id = ?", server.ID).Error)
			require.Equal(t, before.Status, after.Status)
		})
	}
}

func TestAdminServerRemovalCascadesWithoutProviderDeletion(t *testing.T) {
	for _, uninstall := range []bool{false, true} {
		svc, db, server := serverDeleteFixture(t, types.ProviderHetzner)
		require.NoError(t, db.Exec("INSERT INTO sites (id, server_id) VALUES ('site', ?)", server.ID).Error)
		require.NoError(t, db.Exec("INSERT INTO docker_projects (id, server_id) VALUES ('project', ?)", server.ID).Error)
		ctx := context.Background()
		if uninstall {
			offline, err := svc.UninstallServer(ctx, server.ID, server.TeamID, "admin")
			require.NoError(t, err)
			require.True(t, offline)
		} else {
			require.NoError(t, svc.RemoveServerRecord(ctx, server.ID, server.TeamID, "admin"))
		}
		for _, table := range []string{"servers", "sites", "docker_projects"} {
			var count int64
			require.NoError(t, db.Table(table).Count(&count).Error)
			require.Zero(t, count)
		}
	}
}

func TestDeletePendingCloudServerDuringQueueOutage(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprintf("initial delivery queued %t", queued), func(t *testing.T) {
			ctx := t.Context()
			svc, redis, teamID := initialProvisionFixture(t)
			account := models.ServerProvider{Provider: types.ProviderLinode, TeamID: &teamID, Connected: true, Credentials: `{"token":"test"}`}
			require.NoError(t, svc.DB().Create(&account).Error)
			if !queued {
				redis.SetError("ERR unavailable")
			}
			noAgent := false
			response, err := svc.CreateServer(ctx, teamID, "owner", &dto.CreateServerRequest{
				Name: "Pending VM", Provider: string(account.Provider), Type: "docker", CredentialID: account.ID, InstallAgent: &noAgent,
			})
			require.NoError(t, err)
			redis.SetError("ERR unavailable")
			require.NoError(t, svc.DeleteServer(ctx, response.ID, teamID, "owner"))
			require.ErrorIs(t, svc.DB().First(&models.Server{}, "id = ?", response.ID).Error, gorm.ErrRecordNotFound)
			redis.SetError("")
			require.NoError(t, jobs.ReconcileInitialProvisioning(ctx, svc.DB(), svc.Queue))
			inspector := svc.Queue.Inspector()
			if !queued {
				queues, err := inspector.Queues()
				require.NoError(t, err)
				require.Empty(t, queues)
				return
			}

			deliveries, err := inspector.ListPendingTasks(queue.QueueDefault)
			require.NoError(t, err)
			require.Len(t, deliveries, 1)
			require.Equal(t, jobs.TypeCreateOnProvider, deliveries[0].Type)
			var payload jobs.CreateOnProviderPayload
			require.NoError(t, json.Unmarshal(deliveries[0].Payload, &payload))
			require.Equal(t, response.ID, payload.ServerID)
			calls := 0
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = initialCloudTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("unexpected provider request")
			})
			deps := jobs.NewJobDepsWithParams(svc.DB(), svc.Repos(), svc.Logger, nil, nil, providers.NewFactory(sshkey.NewGenerator()), svc.Queue)
			job := jobs.CreateOnProviderJob{Deps: deps, Payload: payload}
			require.NoError(t, job.Handle(ctx))
			require.Zero(t, calls)
			require.NoError(t, inspector.DeleteTask(queue.QueueDefault, deliveries[0].ID))
			require.NoError(t, jobs.ReconcileInitialProvisioning(ctx, svc.DB(), svc.Queue))
			deliveries, err = inspector.ListPendingTasks(queue.QueueDefault)
			require.NoError(t, err)
			require.Empty(t, deliveries)
		})
	}
}

func TestDeleteCloudServerRequiresProofCreationHasNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider types.ServerProvider
		status   types.ServerStatus
		pending  bool
		state    string
		identity dbtype.JSONMap
	}{
		{"existing shared ID", types.ProviderLinode, types.ServerStatusNew, true, models.CloudCreateReady, dbtype.JSONMap{"provider_server_id": "42"}},
		{"existing legacy ID", types.ProviderLinode, types.ServerStatusNew, true, models.CloudCreateReady, dbtype.JSONMap{"linode_id": 42}},
		{"malformed ID", types.ProviderLinode, types.ServerStatusNew, true, models.CloudCreateReady, dbtype.JSONMap{"linode_id": nil}},
		{"conflicting IDs", types.ProviderLinode, types.ServerStatusNew, true, models.CloudCreateReady, dbtype.JSONMap{"provider_server_id": "42", "linode_id": 43}},
		{"legacy server", types.ProviderLinode, types.ServerStatusNew, false, "", nil},
		{"already claimed", types.ProviderLinode, types.ServerStatusNew, false, models.CloudCreateReady, nil},
		{"uncertain creation", types.ProviderLinode, types.ServerStatusNew, true, models.CloudCreatePending, nil},
		{"unsupported provider", types.ProviderAWS, types.ServerStatusNew, true, models.CloudCreateReady, nil},
		{"failed server", types.ProviderLinode, types.ServerStatusFailed, true, models.CloudCreateReady, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, server := serverDeleteFixture(t, tc.provider)
			server.Status, server.InitialProvisionPending, server.CloudCreateState, server.ProviderData = tc.status, tc.pending, tc.state, tc.identity
			require.NoError(t, db.Save(&server).Error)
			require.ErrorIs(t, svc.DeleteServer(t.Context(), server.ID, server.TeamID, "owner"), ErrQueueNotConfigured)
			var stored models.Server
			require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
			require.Equal(t, tc.status, stored.Status)
		})
	}
}

func TestDeleteUnclaimedCloudServerPreservesTeamAndWorkloadGuards(t *testing.T) {
	svc, db, server := serverDeleteFixture(t, types.ProviderDigitalOcean)
	server.Status, server.InitialProvisionPending, server.CloudCreateState = types.ServerStatusNew, true, models.CloudCreateReady
	require.NoError(t, db.Save(&server).Error)
	require.True(t, fiberutil.IsNotFound(svc.DeleteServer(t.Context(), server.ID, "other-team", "owner")))
	require.NoError(t, db.Exec("INSERT INTO sites VALUES ('site', ?, NULL)", server.ID).Error)
	require.ErrorContains(t, svc.DeleteServer(t.Context(), server.ID, server.TeamID, "owner"), "Remove every site")
	require.NoError(t, db.Exec("DELETE FROM sites").Error)
	require.NoError(t, db.Exec("INSERT INTO docker_projects VALUES ('project', ?, NULL)", server.ID).Error)
	require.ErrorContains(t, svc.DeleteServer(t.Context(), server.ID, server.TeamID, "owner"), "Remove every project")
	var stored models.Server
	require.NoError(t, db.First(&stored, "id = ?", server.ID).Error)
	require.True(t, stored.InitialProvisionPending)
}
