package jobs

import (
	"context"
	"fmt"

	"github.com/hibiken/asynq"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

const TypeDisableLaravelQueue = "site:disable_laravel_queue"

// DisableLaravelQueuePayload holds data for disabling Laravel queue
type DisableLaravelQueuePayload struct {
	SiteID   string  `json:"site_id"`
	ServerID string  `json:"server_id"`
	UserID   *string `json:"user_id,omitempty"`
}

// DisableLaravelQueueJob disables the Laravel queue worker for a site
type DisableLaravelQueueJob struct {
	Deps    *JobDeps
	Payload DisableLaravelQueuePayload
	FeatureJobHelpers

	// Model fields for Failed() callback
	site   *models.Site
	server *servermodels.Server
}

// NewDisableLaravelQueueJob creates a new DisableLaravelQueueJob
func NewDisableLaravelQueueJob(p DisableLaravelQueuePayload) pkgjobs.Handler {
	return &DisableLaravelQueueJob{Deps: deps, Payload: p, FeatureJobHelpers: FeatureJobHelpers{Deps: deps}}
}

// Handle executes the disable queue job
func (j *DisableLaravelQueueJob) Handle(ctx context.Context) error {
	// Get site
	site, err := j.Deps.Repos.Site().FindByID(ctx, j.Payload.SiteID)
	if err != nil {
		return fmt.Errorf("failed to find site: %w", err)
	}
	j.site = site

	// Check if queue is enabled
	feature := site.GetEnabledFeature("queue")
	if feature == nil || feature.QueueID == nil {
		return j.disableFeature(ctx, site.ID, FeatureQueue)
	}

	queueID := *feature.QueueID

	// Get server
	server, err := j.Deps.ServerRepos.Server().FindByID(ctx, j.Payload.ServerID)
	if err != nil {
		return fmt.Errorf("failed to find server: %w", err)
	}
	j.server = server

	j.Deps.Logger.Info().
		Str("site_id", site.ID).
		Str("server_id", server.ID).
		Str("queue_id", queueID).
		Msg("Disabling Laravel queue worker")

	queue, err := j.Deps.Repos.Queue().FindByIDAndSite(ctx, queueID, site.ID)
	if err == nil {
		if site.InstalledAt == nil && queue.IsInstalling() {
			if err := j.Deps.Repos.Queue().Delete(ctx, queueID); err != nil {
				return err
			}
		} else {
			uninstall := UninstallQueueJob{Deps: j.Deps, Payload: UninstallQueuePayload{
				SiteID: site.ID, QueueID: queueID, UserID: j.Payload.UserID,
			}}
			if err := uninstall.Handle(ctx); err != nil {
				return fmt.Errorf("uninstall Laravel queue worker: %w", err)
			}
		}
	} else if !fiberutil.IsNotFound(err) {
		return err
	}
	if err := j.disableFeature(ctx, site.ID, FeatureQueue); err != nil {
		return err
	}

	// Broadcast success
	j.Deps.BroadcastServerEvent(server, "site.queue_disabled", map[string]interface{}{
		"site_id": site.ID,
	})

	j.Deps.Logger.Info().Str("site_id", site.ID).Msg("Laravel queue worker disabled successfully")

	return nil
}

// Failed handles job failure
func (j *DisableLaravelQueueJob) Failed(ctx context.Context, err error) {
	j.HandleFailure(ctx, err, j.Payload.SiteID, FeatureQueue, "Failed to disable Laravel queue worker")
}

// NewDisableLaravelQueueTask creates a disable queue task
func NewDisableLaravelQueueTask(siteID, serverID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeDisableLaravelQueue, DisableLaravelQueuePayload{
		SiteID:   siteID,
		ServerID: serverID,
		UserID:   userID,
	})
}
