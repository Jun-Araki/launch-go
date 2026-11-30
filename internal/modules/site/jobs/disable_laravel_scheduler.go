package jobs

import (
	"context"
	"fmt"

	"github.com/hibiken/asynq"

	serverjobs "github.com/kkz6/launch-go/internal/modules/server/jobs"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

const TypeDisableLaravelScheduler = "site:disable_laravel_scheduler"

// DisableLaravelSchedulerPayload holds data for disabling Laravel scheduler
type DisableLaravelSchedulerPayload struct {
	SiteID   string  `json:"site_id"`
	ServerID string  `json:"server_id"`
	UserID   *string `json:"user_id,omitempty"`
}

// DisableLaravelSchedulerJob disables the Laravel scheduler cron for a site
type DisableLaravelSchedulerJob struct {
	Deps    *JobDeps
	Payload DisableLaravelSchedulerPayload
	FeatureJobHelpers

	// Model fields for Failed() callback
	site   *models.Site
	server *servermodels.Server
}

// NewDisableLaravelSchedulerJob creates a new DisableLaravelSchedulerJob
func NewDisableLaravelSchedulerJob(p DisableLaravelSchedulerPayload) pkgjobs.Handler {
	return &DisableLaravelSchedulerJob{Deps: deps, Payload: p, FeatureJobHelpers: FeatureJobHelpers{Deps: deps}}
}

// Handle executes the disable scheduler job
func (j *DisableLaravelSchedulerJob) Handle(ctx context.Context) error {
	// Get site
	site, err := j.Deps.Repos.Site().FindByID(ctx, j.Payload.SiteID)
	if err != nil {
		return fmt.Errorf("failed to find site: %w", err)
	}
	j.site = site

	// Check if scheduler is enabled
	feature := site.GetEnabledFeature("scheduler")
	if feature == nil || feature.CronID == nil {
		return j.disableFeature(ctx, site.ID, FeatureScheduler)
	}

	cronID := *feature.CronID

	// Get server
	server, err := j.Deps.ServerRepos.Server().FindByID(ctx, j.Payload.ServerID)
	if err != nil {
		return fmt.Errorf("failed to find server: %w", err)
	}
	j.server = server

	j.Deps.Logger.Info().
		Str("site_id", site.ID).
		Str("server_id", server.ID).
		Str("cron_id", cronID).
		Msg("Disabling Laravel scheduler")

	cron, err := j.Deps.ServerRepos.Cron().FindByIDAndServer(ctx, cronID, server.ID)
	if err == nil {
		if cron.SiteID == nil || *cron.SiteID != site.ID {
			return fmt.Errorf("scheduler does not belong to site %s", site.ID)
		}
		uninstall := serverjobs.UninstallCronJob{Deps: j.serverJobDeps(), Payload: serverjobs.UninstallCronPayload{
			ServerID: server.ID, CronID: cronID, UserID: j.Payload.UserID,
		}}
		if err := uninstall.Handle(ctx); err != nil {
			return fmt.Errorf("uninstall Laravel scheduler: %w", err)
		}
	} else if !fiberutil.IsNotFound(err) {
		return err
	}
	if err := j.disableFeature(ctx, site.ID, FeatureScheduler); err != nil {
		return err
	}

	// Broadcast success
	j.Deps.BroadcastServerEvent(server, "site.scheduler_disabled", map[string]interface{}{
		"site_id": site.ID,
	})

	j.Deps.Logger.Info().Str("site_id", site.ID).Msg("Laravel scheduler disabled successfully")

	return nil
}

// Failed handles job failure
func (j *DisableLaravelSchedulerJob) Failed(ctx context.Context, err error) {
	j.HandleFailure(ctx, err, j.Payload.SiteID, FeatureScheduler, "Failed to disable Laravel scheduler")
}

// NewDisableLaravelSchedulerTask creates a disable scheduler task
func NewDisableLaravelSchedulerTask(siteID, serverID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeDisableLaravelScheduler, DisableLaravelSchedulerPayload{
		SiteID:   siteID,
		ServerID: serverID,
		UserID:   userID,
	})
}
