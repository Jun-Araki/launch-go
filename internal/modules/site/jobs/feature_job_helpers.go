package jobs

import (
	"context"
	"fmt"
	"time"

	serverjobs "github.com/kkz6/launch-go/internal/modules/server/jobs"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/support"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

// Laravel feature names
const (
	FeatureQueue     = "queue"
	FeatureScheduler = "scheduler"
	FeatureHorizon   = "horizon"
	FeatureInertia   = "inertia"
	FeatureOctane    = "octane"
	FeatureReverb    = "reverb"
)

// FeatureJobHelpers provides common functionality for Laravel feature enable jobs
type FeatureJobHelpers struct {
	Deps *JobDeps
}

// FeatureLoadResult contains the result of loading and validating resources for a feature job
type FeatureLoadResult struct {
	Site           *models.Site
	Server         *servermodels.Server
	AlreadyEnabled bool
}

// LoadAndValidate validates the site is Laravel type and loads site and server.
// Returns AlreadyEnabled=true if the feature is already enabled (caller should return nil).
func (h *FeatureJobHelpers) LoadAndValidate(ctx context.Context, siteID, serverID, featureName string) (*FeatureLoadResult, error) {
	site, err := h.Deps.Repos.Site().FindByID(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("failed to find site: %w", err)
	}

	if site.Type != sitetypes.SiteTypeLaravel {
		return nil, fmt.Errorf("%s can only be enabled for Laravel sites", featureName)
	}

	if site.HasEnabledFeature(featureName) {
		h.Deps.Logger.Info().Str("site_id", site.ID).Msgf("%s already enabled", featureName)
		return &FeatureLoadResult{Site: site, AlreadyEnabled: true}, nil
	}

	resources, err := h.Deps.Repos.Site().ManualLaravelResources(ctx, site)
	if err != nil {
		return nil, fmt.Errorf("check existing Laravel configuration: %w", err)
	}
	if err := resources.CheckEnable(sitetypes.LaravelFeature(featureName)); err != nil {
		return nil, err
	}

	server, err := h.Deps.ServerRepos.Server().FindByID(ctx, serverID)
	if err != nil {
		return nil, fmt.Errorf("failed to find server: %w", err)
	}

	return &FeatureLoadResult{Site: site, Server: server}, nil
}

// GetUserID returns the user ID from payload or falls back to site's user ID
func (h *FeatureJobHelpers) GetUserID(payloadUserID *string, site *models.Site) string {
	if payloadUserID != nil {
		return *payloadUserID
	}
	return site.UserID
}

// CreateQueueRecord creates a queue record with common defaults
func (h *FeatureJobHelpers) CreateQueueRecord(ctx context.Context, site *models.Site, server *servermodels.Server, command, userID string) (*models.Queue, error) {
	return h.createQueueRecord(ctx, site, server, command, userID, "", "")
}

func (h *FeatureJobHelpers) createQueueRecord(ctx context.Context, site *models.Site, server *servermodels.Server, command, userID, queueID, feature string) (*models.Queue, error) {
	queue := &models.Queue{
		Command:         command,
		User:            site.User,
		AutoStart:       true,
		AutoRestart:     true,
		NumProcs:        1,
		RedirectStderr:  true,
		StopWaitSeconds: 10,
		StopSignal:      "SIGTERM",
	}
	queue.SiteID = site.ID
	queue.TeamID = site.TeamID
	queue.ServerID = server.ID
	queue.UserID = userID
	queue.ID = queueID
	if feature != "" {
		directory := site.GetApplicationDirectory()
		queue.Directory = &directory
		queue.QueueName = feature
	}

	if err := h.Deps.Repos.Queue().Create(ctx, queue); err != nil {
		return nil, fmt.Errorf("failed to create queue: %w", err)
	}

	return queue, nil
}

func (h *FeatureJobHelpers) enableWorkerFeature(ctx context.Context, site *models.Site, server *servermodels.Server, feature, command string, userID *string) error {
	queueID := featureResourceID(site.ID, feature)
	queue, err := h.Deps.Repos.Queue().FindByIDAndSite(ctx, queueID, site.ID)
	if fiberutil.IsNotFound(err) {
		queue, err = h.createQueueRecord(ctx, site, server, command, h.GetUserID(userID, site), queueID, feature)
	}
	if err != nil {
		return err
	}
	if site.InstalledAt != nil && !queue.IsInstalled() {
		install := InstallQueueJob{Deps: h.Deps, Payload: InstallQueuePayload{SiteID: site.ID, QueueID: queue.ID, UserID: userID}}
		if err := install.Handle(ctx); err != nil {
			install.Failed(ctx, err)
			return fmt.Errorf("install %s worker: %w", feature, err)
		}
	}
	if err := h.EnableFeature(ctx, site, feature, &queue.ID, nil); err != nil {
		return err
	}
	h.BroadcastFeatureEnabled(server, feature, site.ID, queue.ID)
	return nil
}

func (h *FeatureJobHelpers) removeSiteQueue(ctx context.Context, site *models.Site, queueID string, userID *string) error {
	queue, err := h.Deps.Repos.Queue().FindByIDAndSite(ctx, queueID, site.ID)
	if fiberutil.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if site.InstalledAt == nil && queue.IsInstalling() {
		return h.Deps.Repos.Queue().Delete(ctx, queue.ID)
	}
	uninstall := UninstallQueueJob{Deps: h.Deps, Payload: UninstallQueuePayload{SiteID: site.ID, QueueID: queue.ID, UserID: userID}}
	return uninstall.Handle(ctx)
}

func (h *FeatureJobHelpers) disableWorkerFeature(ctx context.Context, siteID, serverID, feature string, userID *string) error {
	site, err := h.Deps.Repos.Site().FindByIDAndServer(ctx, siteID, serverID)
	if err != nil {
		return err
	}
	if enabled := site.GetEnabledFeature(feature); enabled != nil && enabled.QueueID != nil {
		if err := h.removeSiteQueue(ctx, site, *enabled.QueueID, userID); err != nil {
			return fmt.Errorf("remove %s worker: %w", feature, err)
		}
	}
	if err := h.disableFeature(ctx, site.ID, feature); err != nil {
		return err
	}
	h.Deps.BroadcastToTeam(site.TeamID, fmt.Sprintf("site.%s_disabled", feature), map[string]any{
		"site_id": site.ID, "server_id": site.ServerID,
	})
	return nil
}

// DispatchInstallQueue dispatches the InstallQueue job and cleans up on failure
func (h *FeatureJobHelpers) DispatchInstallQueue(ctx context.Context, queueID, siteID string, userID *string) error {
	task, err := NewInstallQueueTask(siteID, queueID, userID)
	if err != nil {
		return err
	}

	if err := h.Deps.DispatchTask(task); err != nil {
		// Cleanup the queue record if dispatch fails
		if cleanupErr := h.Deps.Repos.Queue().Delete(ctx, queueID); cleanupErr != nil {
			h.Deps.Logger.Error().Err(cleanupErr).Str("queue_id", queueID).Msg("failed to clean up queue after dispatch failure")
		}
		return fmt.Errorf("failed to dispatch install queue job: %w", err)
	}

	return nil
}

// EnableFeature updates the site's enabled features and removes from pending
func (h *FeatureJobHelpers) EnableFeature(ctx context.Context, site *models.Site, featureName string, queueID, cronID *string) error {
	now := time.Now()
	feature := models.EnabledFeature{
		Name:      featureName,
		QueueID:   queueID,
		CronID:    cronID,
		EnabledAt: &now,
	}

	return h.Deps.Repos.Site().UpdateLaravelFeatures(ctx, site.ID, func(current *models.Site) error {
		current.AddEnabledFeature(feature)
		current.RemovePendingFeature(featureName)
		return nil
	})
}

func (h *FeatureJobHelpers) disableFeature(ctx context.Context, siteID, featureName string) error {
	return h.Deps.Repos.Site().UpdateLaravelFeatures(ctx, siteID, func(site *models.Site) error {
		site.RemoveEnabledFeature(featureName)
		site.RemovePendingFeature(featureName)
		return nil
	})
}

// A stable ID lets retries reuse the feature's record and remote configuration.
func featureResourceID(siteID, featureName string) string {
	return support.FeatureResourceID(siteID, featureName)
}

func (h *FeatureJobHelpers) serverJobDeps() *serverjobs.JobDeps {
	return &serverjobs.JobDeps{Deps: h.Deps.Deps, Repos: h.Deps.ServerRepos, TaskRunnerDeps: h.Deps.TaskRunnerDeps}
}

// BroadcastFeatureEnabled broadcasts a feature enabled event with queue_id
func (h *FeatureJobHelpers) BroadcastFeatureEnabled(server *servermodels.Server, featureName, siteID, queueID string) {
	h.Deps.BroadcastServerEvent(server, fmt.Sprintf("site.%s_enabled", featureName), map[string]interface{}{
		"site_id":  siteID,
		"queue_id": queueID,
	})
}

// BroadcastSchedulerEnabled broadcasts the scheduler enabled event with cron_id
func (h *FeatureJobHelpers) BroadcastSchedulerEnabled(server *servermodels.Server, siteID, cronID string) {
	h.Deps.BroadcastServerEvent(server, "site.scheduler_enabled", map[string]interface{}{
		"site_id": siteID,
		"cron_id": cronID,
	})
}

// HandleFailure removes the feature from pending features when a job fails
func (h *FeatureJobHelpers) HandleFailure(ctx context.Context, err error, siteID, featureName, logMessage string) {
	h.Deps.Logger.Error().Err(err).Str("site_id", siteID).Msg(logMessage)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	site, findErr := h.Deps.Repos.Site().FindByID(ctx, siteID)
	if findErr != nil {
		return
	}

	if updateErr := h.Deps.Repos.Site().UpdateLaravelFeatures(ctx, site.ID, func(current *models.Site) error {
		current.RemovePendingFeature(featureName)
		return nil
	}); updateErr != nil {
		h.Deps.Logger.Error().Err(updateErr).Str("site_id", site.ID).Msg("failed to clear pending feature after job failure")
		return
	}
	h.Deps.BroadcastToTeam(site.TeamID, "site.feature_failed", map[string]any{
		"site_id": site.ID, "server_id": site.ServerID, "feature": featureName,
	})
}
