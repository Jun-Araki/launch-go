package services

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/modules/site/dto"
	"github.com/kkz6/launch-go/internal/modules/site/jobs"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/stretchr/testify/require"
)

func TestFeatureReservationProtectsConflictingOperations(t *testing.T) {
	ctx := context.Background()
	siteSvc, db := siteDeleteFixture(t)
	require.NoError(t, db.AutoMigrate(&models.Queue{}, &servermodels.Cron{}, &servermodels.Daemon{}))
	attachSiteDeleteQueue(t, siteSvc)
	svc := NewFeatureService(siteSvc.ServiceDeps())
	svc.Queue = siteSvc.Queue
	server := &servermodels.Server{Services: []servermodels.InstalledService{{Type: servertypes.ServiceTypeRedis}}}
	server.ID, server.TeamID = "server", "team"
	svc.SetServerReader(&phpUpdateServerReader{server: server})
	repo := svc.Repos().Site()
	require.NoError(t, repo.UpdateFields(ctx, "site", map[string]any{"type": sitetypes.SiteTypeLaravel}))
	require.NoError(t, repo.UpdateLaravelFeatures(ctx, "site", func(site *models.Site) error {
		site.AddEnabledFeature(models.EnabledFeature{Name: jobs.FeatureQueue})
		return nil
	}))
	enable := func(replace bool) error {
		return svc.EnableFeature(ctx, "site", "server", "team", nil, jobs.FeatureHorizon, EnableFeatureOptions{DeleteQueues: replace})
	}
	require.ErrorContains(t, enable(false), "disable")
	require.NoError(t, enable(true))
	require.ErrorIs(t, enable(true), ErrFeaturePending)
	require.ErrorIs(t, svc.DisableFeature(ctx, "site", "server", "team", nil, jobs.FeatureQueue), ErrFeaturePending)
	require.ErrorIs(t, svc.reserveFeature(ctx, "site", sitetypes.LaravelFeatureHorizon, true, true), ErrFeaturePending)
	require.ErrorContains(t, svc.reserveFeature(ctx, "site", sitetypes.LaravelFeatureQueue, true, false), "requested state")
	_, err := NewQueueService(siteSvc.ServiceDeps()).Create(ctx, "site", "server", "team", "user", &dto.CreateQueueRequest{})
	require.ErrorIs(t, err, ErrFeaturePending)
	tasks, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	var payload jobs.EnableLaravelHorizonPayload
	require.NoError(t, json.Unmarshal(tasks[0].Payload, &payload))
	require.True(t, payload.ReplaceQueues)
	require.Equal(t, "site", payload.SiteID)
	require.NoError(t, repo.UpdateLaravelFeatures(ctx, "site", func(site *models.Site) error {
		site.RemovePendingFeature(jobs.FeatureHorizon)
		site.AddPendingFeature(jobs.FeatureQueue)
		return nil
	}))
	require.ErrorIs(t, enable(true), ErrFeaturePending)
}

func TestFeatureDispatchFailureReleasesReservation(t *testing.T) {
	ctx := context.Background()
	siteSvc, db := siteDeleteFixture(t)
	svc := NewFeatureService(siteSvc.ServiceDeps())
	redis := attachSiteDeleteQueue(t, siteSvc)
	svc.Queue = siteSvc.Queue
	redis.SetError("ERR enqueue unavailable")
	repo := svc.Repos().Site()
	require.NoError(t, repo.UpdateFields(ctx, "site", map[string]any{"type": sitetypes.SiteTypeLaravel}))
	require.NoError(t, db.AutoMigrate(&models.Queue{}, &servermodels.Cron{}, &servermodels.Daemon{}))
	for _, name := range []string{jobs.FeatureReverb, jobs.FeatureScheduler} {
		require.ErrorContains(t, svc.EnableFeature(ctx, "site", "server", "team", nil, name, EnableFeatureOptions{}), "enqueue unavailable")
		site, err := repo.FindByID(ctx, "site")
		require.NoError(t, err)
		require.Empty(t, site.PendingFeatures)
	}
	require.NoError(t, db.Migrator().DropTable(&servermodels.Cron{}))
	require.ErrorContains(t, svc.reserveFeature(ctx, "site", sitetypes.LaravelFeatureQueue, true, false), "check existing Laravel configuration")
	site, err := repo.FindByID(ctx, "site")
	require.NoError(t, err)
	require.Nil(t, siteSvc.GetManualLaravelResources(ctx, site))
}

func TestAutoDeploymentRequiresConnectedRepository(t *testing.T) {
	ctx := context.Background()
	svc, _ := siteDeleteFixture(t)
	dep := NewDeploymentService(svc.ServiceDeps())
	require.ErrorIs(t, dep.EnableAutoDeployment(ctx, "site", "server", "team"), ErrSourceControlNotConnected)
	require.NoError(t, svc.Repos().Site().UpdateFields(ctx, "site", map[string]any{"source_control_id": "sc", "source_control_repositories_id": 42}))
	require.NoError(t, dep.EnableAutoDeployment(ctx, "site", "server", "team"))
}

func TestManualResourceDetectionFailsClosedAndScopesCommands(t *testing.T) {
	ctx := context.Background()
	svc, db := siteDeleteFixture(t)
	repo := svc.Repos().Site()
	site, err := repo.FindByID(ctx, "site")
	require.NoError(t, err)
	site.Type = sitetypes.SiteTypeGeneric
	resources, err := repo.ManualLaravelResources(ctx, site)
	require.NoError(t, err)
	require.Empty(t, resources)
	site.Type = sitetypes.SiteTypeLaravel
	_, err = repo.ManualLaravelResources(ctx, site)
	require.Error(t, err)
	require.NoError(t, db.AutoMigrate(&models.Queue{}, &servermodels.Cron{}))
	_, err = repo.ManualLaravelResources(ctx, site)
	require.Error(t, err)
	require.NoError(t, db.AutoMigrate(&servermodels.Daemon{}))
	for _, command := range []string{"php artisan schedule:work", "php artisan migrate"} {
		daemon := servermodels.Daemon{Command: command, StopSignal: "TERM"}
		daemon.ServerID = site.ServerID
		require.NoError(t, db.Create(&daemon).Error)
	}
	resources, err = repo.ManualLaravelResources(ctx, site)
	require.NoError(t, err)
	require.Empty(t, resources)
	resources[jobs.FeatureQueue] = "queues"
	require.ErrorContains(t, resources.CheckEnable(sitetypes.LaravelFeatureHorizon), "already configured")
	sentinel := errors.New("cancel feature update")
	require.ErrorIs(t, repo.UpdateLaravelFeatures(ctx, site.ID, func(s *models.Site) error { s.AddPendingFeature(jobs.FeatureQueue); return sentinel }), sentinel)
	site, err = repo.FindByID(ctx, site.ID)
	require.NoError(t, err)
	require.Empty(t, site.PendingFeatures)
	require.Error(t, repo.UpdateLaravelFeatures(ctx, "missing", func(*models.Site) error { t.Fatal("missing site must skip the callback"); return nil }))
}

func TestQueueStatusRemainsReadableDuringQueueOutage(t *testing.T) {
	ctx := context.Background()
	siteSvc, db := siteDeleteFixture(t)
	redis := attachSiteDeleteQueue(t, siteSvc)
	svc := NewQueueService(siteSvc.ServiceDeps())
	svc.Queue = siteSvc.Queue
	require.NoError(t, db.AutoMigrate(&models.Queue{}))
	require.NoError(t, svc.Repos().Site().UpdateFields(ctx, "site", map[string]any{"type": sitetypes.SiteTypeGeneric}))
	worker, err := svc.Create(ctx, "site", "server", "team", "user", &dto.CreateQueueRequest{Queue: "default"})
	require.NoError(t, err)
	require.NoError(t, svc.Repos().Queue().UpdateFields(ctx, worker.ID, map[string]any{"installed_at": time.Now()}))
	redis.SetError("ERR scheduling unavailable")
	workers, err := svc.List(ctx, "site", "server", "team")
	require.NoError(t, err)
	require.Len(t, workers, 1)
	require.Equal(t, worker.ID, workers[0].ID)
}
