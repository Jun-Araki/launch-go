package jobs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	sitemodels "github.com/kkz6/launch-go/internal/modules/site/models"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

func TestLaravelSchedulerAndQueueSettleAfterInstallation(t *testing.T) {
	ctx := context.Background()
	deps, dispatcher, db := restartQueueJobFixture(t)
	var events uninstallEvents
	deps.Broadcaster = &events
	require.NoError(t, db.AutoMigrate(&servermodels.Cron{}))
	require.NoError(t, deps.Repos.Site().UpdateFields(ctx, "site-1", map[string]any{
		"type": sitetypes.SiteTypeLaravel, "installed_at": time.Now(),
	}))
	require.NoError(t, deps.Repos.Site().UpdateLaravelFeatures(ctx, "site-1", func(site *sitemodels.Site) error {
		site.AddPendingFeature(FeatureScheduler)
		site.AddPendingFeature(FeatureQueue)
		return nil
	}))
	helpers := FeatureJobHelpers{Deps: deps}
	scheduler := &EnableLaravelSchedulerJob{
		Deps: deps, FeatureJobHelpers: helpers,
		Payload: EnableLaravelSchedulerPayload{SiteID: "site-1", ServerID: "server-1"},
	}
	require.NoError(t, scheduler.Handle(ctx))
	site, err := deps.Repos.Site().FindByID(ctx, "site-1")
	require.NoError(t, err)
	require.True(t, site.HasEnabledFeature(FeatureScheduler))
	require.True(t, site.HasPendingFeature(FeatureQueue))
	cronID := *site.GetEnabledFeature(FeatureScheduler).CronID
	cron, err := deps.ServerRepos.Cron().FindByID(ctx, cronID)
	require.NoError(t, err)
	require.True(t, cron.IsInstalled())

	queueID := featureResourceID(site.ID, FeatureQueue)
	dispatcher.SetResult("Check Worker Startup", &taskrunner.TaskResult{
		Output: fmt.Sprintf(`{"daemon_id":%q,"status":"RUNNING","pid":"42","uptime_seconds":2}`, queueID),
	})
	worker := &EnableLaravelQueueJob{
		Deps: deps, FeatureJobHelpers: helpers,
		Payload: EnableLaravelQueuePayload{SiteID: site.ID, ServerID: site.ServerID},
	}
	require.NoError(t, worker.Handle(ctx))
	site, err = deps.Repos.Site().FindByID(ctx, site.ID)
	require.NoError(t, err)
	require.True(t, site.HasEnabledFeature(FeatureScheduler))
	require.Equal(t, queueID, *site.GetEnabledFeature(FeatureQueue).QueueID)
	require.Empty(t, site.PendingFeatures)
	queue, err := deps.Repos.Queue().FindByID(ctx, queueID)
	require.NoError(t, err)
	require.Equal(t, site.TeamID, queue.TeamID)
	require.True(t, queue.IsInstalled())
	require.True(t, queue.Running)
	require.NotNil(t, queue.LastStatusCheck)
	require.Contains(t, events.events, "site.scheduler_enabled")
	require.Contains(t, events.events, "site.queue_enabled")

	disable := &DisableLaravelSchedulerJob{
		Deps: deps, FeatureJobHelpers: helpers,
		Payload: DisableLaravelSchedulerPayload{SiteID: site.ID, ServerID: site.ServerID},
	}
	require.NoError(t, disable.Handle(ctx))
	_, err = deps.ServerRepos.Cron().FindByID(ctx, cronID)
	require.Error(t, err)
	site, err = deps.Repos.Site().FindByID(ctx, site.ID)
	require.NoError(t, err)
	require.False(t, site.HasEnabledFeature(FeatureScheduler))
	require.True(t, site.HasEnabledFeature(FeatureQueue))
}

func TestInstallQueuePersistsSupervisorStartupResult(t *testing.T) {
	for _, tc := range []struct {
		name, output, state string
		running             bool
	}{
		{"all processes started", `{"daemon_id":"queue-1","status":"RUNNING"}` + "\n" + `{"daemon_id":"queue-1","status":"RUNNING"}`, "RUNNING", true},
		{"one process failed", `{"daemon_id":"queue-1","status":"FATAL","error":"exited too quickly"}` + "\n" + `{"daemon_id":"queue-1","status":"RUNNING"}`, "FATAL", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			deps, dispatcher, db := restartQueueJobFixture(t)
			createRestartQueue(t, db, "queue-1", false, false)
			require.NoError(t, deps.Repos.Queue().UpdateFields(ctx, "queue-1", map[string]any{"numprocs": 2}))
			dispatcher.SetResult("Check Worker Startup", &taskrunner.TaskResult{Output: tc.output})
			job := InstallQueueJob{Deps: deps, Payload: InstallQueuePayload{SiteID: "site-1", QueueID: "queue-1"}}
			require.NoError(t, job.Handle(ctx))
			queue, err := deps.Repos.Queue().FindByID(ctx, "queue-1")
			require.NoError(t, err)
			require.True(t, queue.IsInstalled())
			require.NotNil(t, queue.LastStatusCheck)
			require.Equal(t, tc.running, queue.Running)
			require.Contains(t, *queue.Info, `"state":"`+tc.state+`"`)
		})
	}
}

func TestInstallQueueReportsReloadFailure(t *testing.T) {
	ctx := context.Background()
	deps, dispatcher, db := restartQueueJobFixture(t)
	createRestartQueue(t, db, "queue-1", false, false)
	var events uninstallEvents
	deps.Broadcaster = &events
	dispatcher.SetResult("Reload Supervisor", &taskrunner.TaskResult{ExitCode: 1})
	job := InstallQueueJob{Deps: deps, Payload: InstallQueuePayload{SiteID: "site-1", QueueID: "queue-1"}}
	err := job.Handle(ctx)
	require.ErrorContains(t, err, "failed to reload supervisor")
	require.Empty(t, events.events)
	job.Failed(ctx, err)
	queue, err := deps.Repos.Queue().FindByID(ctx, "queue-1")
	require.NoError(t, err)
	require.True(t, queue.IsFailed())
	require.Equal(t, []string{"queue.installation_failed"}, events.events)
}

func TestHorizonReplacementRemovesStandardWorkersAndPreservesInertia(t *testing.T) {
	ctx := context.Background()
	deps, dispatcher, db := restartQueueJobFixture(t)
	createRestartQueue(t, db, "standard", true, false)
	createRestartQueue(t, db, "inertia", true, false)
	require.NoError(t, deps.Repos.Queue().UpdateFields(ctx, "inertia", map[string]any{"command": "node /app/bootstrap/ssr/ssr.js"}))
	require.NoError(t, deps.Repos.Site().UpdateFields(ctx, "site-1", map[string]any{
		"type": sitetypes.SiteTypeLaravel, "installed_at": time.Now(),
	}))
	standardID, inertiaID := "standard", "inertia"
	require.NoError(t, deps.Repos.Site().UpdateLaravelFeatures(ctx, "site-1", func(site *sitemodels.Site) error {
		site.AddEnabledFeature(sitemodels.EnabledFeature{Name: FeatureQueue, QueueID: &standardID})
		site.AddEnabledFeature(sitemodels.EnabledFeature{Name: FeatureInertia, QueueID: &inertiaID})
		site.AddPendingFeature(FeatureHorizon)
		return nil
	}))
	horizonID := featureResourceID("site-1", FeatureHorizon)
	dispatcher.SetResult("Check Worker Startup", &taskrunner.TaskResult{
		Output: fmt.Sprintf(`{"daemon_id":%q,"status":"RUNNING"}`, horizonID),
	})
	job := &EnableLaravelHorizonJob{Deps: deps, FeatureJobHelpers: FeatureJobHelpers{Deps: deps}, Payload: EnableLaravelHorizonPayload{
		SiteID: "site-1", ServerID: "server-1",
	}}
	require.ErrorContains(t, job.Handle(ctx), "cannot enable Horizon")
	require.Zero(t, dispatcher.ExecutionCount())
	job.Payload.ReplaceQueues = true
	require.NoError(t, job.Handle(ctx))
	require.Contains(t, dispatcher.GetExecution(0).Script, "daemon-standard.conf")
	_, err := deps.Repos.Queue().FindByID(ctx, standardID)
	require.Error(t, err)
	_, err = deps.Repos.Queue().FindByID(ctx, inertiaID)
	require.NoError(t, err)
	site, err := deps.Repos.Site().FindByID(ctx, "site-1")
	require.NoError(t, err)
	require.False(t, site.HasEnabledFeature(FeatureQueue))
	require.True(t, site.HasEnabledFeature(FeatureInertia))
	require.True(t, site.HasEnabledFeature(FeatureHorizon))
	require.False(t, site.HasPendingFeature(FeatureHorizon))
}

func TestFeatureJobsRecognizeExistingManualLaravelConfiguration(t *testing.T) {
	ctx := context.Background()
	deps, dispatcher, db := restartQueueJobFixture(t)
	require.NoError(t, deps.Repos.Site().UpdateFields(ctx, "site-1", map[string]any{"type": sitetypes.SiteTypeLaravel}))
	site, err := deps.Repos.Site().FindByID(ctx, "site-1")
	require.NoError(t, err)

	createRestartQueue(t, db, "manual-worker", false, false)
	cron := &servermodels.Cron{
		Expression: "* * * * *",
		Command:    dbtype.EncryptedString("cd '" + site.GetApplicationDirectory() + "' && php artisan schedule:run >/dev/null"),
		User:       site.User,
	}
	cron.ServerID = site.ServerID
	require.NoError(t, db.Create(cron).Error)
	for _, command := range []string{"horizon", "inertia:start-ssr", "reverb:start", "octane:start"} {
		directory := site.GetApplicationDirectory()
		daemon := &servermodels.Daemon{Directory: &directory, Command: "php8.4 artisan " + command, StopSignal: "TERM"}
		daemon.ServerID = site.ServerID
		require.NoError(t, db.Create(daemon).Error)
	}
	otherDirectory := site.Path + "-other/repository"
	other := &servermodels.Daemon{Directory: &otherDirectory, Command: "php artisan schedule:work", StopSignal: "TERM"}
	other.ServerID = site.ServerID
	require.NoError(t, db.Create(other).Error)

	resources, err := deps.Repos.Site().ManualLaravelResources(ctx, site)
	require.NoError(t, err)
	require.Equal(t, "queues", resources[FeatureQueue])
	require.Equal(t, "scheduler", resources[FeatureScheduler])
	for _, feature := range []string{FeatureHorizon, FeatureInertia, FeatureReverb, FeatureOctane} {
		require.Equal(t, "daemons", resources[feature])
	}
	helpers := FeatureJobHelpers{Deps: deps}
	for feature := range resources {
		_, err := helpers.LoadAndValidate(ctx, site.ID, site.ServerID, feature)
		require.ErrorContains(t, err, "already configured")
	}
	require.Zero(t, dispatcher.ExecutionCount())
	require.NoError(t, db.Delete(cron).Error)
	resources, err = deps.Repos.Site().ManualLaravelResources(ctx, site)
	require.NoError(t, err)
	require.NotContains(t, resources, FeatureScheduler, "another site's daemon must not match")
}
