package services

import (
	"context"
	"fmt"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"

	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/modules/site/contracts"
	"github.com/kkz6/launch-go/internal/modules/site/jobs"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/repositories"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

var (
	ErrInvalidFeature    = fiberutil.BadRequest("Invalid feature")
	ErrFeatureNotLaravel = fiberutil.BadRequest("Features can only be managed for Laravel sites")
	ErrFeaturePending    = fiberutil.Conflict("This feature is currently being processed")
)

// taskFactoryFn creates an asynq task for a given site, server, and user
type taskFactoryFn func(siteID, serverID string, userID *string) (*asynq.Task, error)

// enableTaskFactories maps feature names to their enable task factory functions
var enableTaskFactories = map[sitetypes.LaravelFeature]taskFactoryFn{
	sitetypes.LaravelFeatureScheduler: jobs.NewEnableLaravelSchedulerTask,
	sitetypes.LaravelFeatureQueue:     jobs.NewEnableLaravelQueueTask,
	sitetypes.LaravelFeatureInertia:   jobs.NewEnableLaravelInertiaTask,
	sitetypes.LaravelFeatureOctane:    jobs.NewEnableLaravelOctaneTask,
	sitetypes.LaravelFeatureReverb:    jobs.NewEnableLaravelReverbTask,
}

// disableTaskFactories maps feature names to their disable task factory functions
var disableTaskFactories = map[sitetypes.LaravelFeature]taskFactoryFn{
	sitetypes.LaravelFeatureScheduler: jobs.NewDisableLaravelSchedulerTask,
	sitetypes.LaravelFeatureQueue:     jobs.NewDisableLaravelQueueTask,
	sitetypes.LaravelFeatureHorizon:   jobs.NewDisableLaravelHorizonTask,
	sitetypes.LaravelFeatureInertia:   jobs.NewDisableLaravelInertiaTask,
	sitetypes.LaravelFeatureOctane:    jobs.NewDisableLaravelOctaneTask,
	sitetypes.LaravelFeatureReverb:    jobs.NewDisableLaravelReverbTask,
}

// FeatureService handles enabling and disabling Laravel features
type FeatureService struct {
	*BaseService
	serverReader contracts.ServerReader
}

// NewFeatureService creates a new feature service
func NewFeatureService(deps *ServiceDeps) *FeatureService {
	return &FeatureService{
		BaseService: NewBaseService(deps),
	}
}

// SetServerReader sets the server reader for cross-module queries
func (s *FeatureService) SetServerReader(reader contracts.ServerReader) {
	s.serverReader = reader
}

// EnableFeatureOptions holds optional parameters for enabling a feature
type EnableFeatureOptions struct {
	DeleteQueues    bool // For Horizon: delete existing queue workers before enabling
	ConfigureEnv    bool // For Reverb: configure .env variables
	UpdateCaddyfile bool // For Reverb: update Caddyfile with WebSocket proxy
}

// EnableFeature enables a Laravel feature for a site
func (s *FeatureService) EnableFeature(ctx context.Context, siteID, serverID, teamID string, userID *string, featureName string, opts EnableFeatureOptions) error {
	feature := sitetypes.LaravelFeature(featureName)
	if !feature.IsValid() {
		return ErrInvalidFeature
	}

	site, err := s.Repos().Site().FindByIDAndServerAndTeam(ctx, siteID, serverID, teamID)
	if err != nil {
		return err
	}
	if err := ensureSiteConfigurationIdle(site); err != nil {
		return err
	}

	if !site.Type.IsLaravel() {
		return ErrFeatureNotLaravel
	}

	if site.HasPendingFeature(featureName) {
		return ErrFeaturePending
	}

	if site.HasEnabledFeature(featureName) {
		return fiberutil.Conflict(fmt.Sprintf("%s is already enabled", feature.Label()))
	}

	// Check Redis dependency for Horizon
	if feature == sitetypes.LaravelFeatureHorizon {
		if err := s.checkRedisInstalled(ctx, serverID); err != nil {
			return err
		}
	}

	// Add to pending features
	if err := s.reserveFeature(ctx, site.ID, feature, true, opts.DeleteQueues); err != nil {
		return err
	}

	switch feature {
	case sitetypes.LaravelFeatureReverb:
		err = s.dispatchReverbWithOptions(site, serverID, userID, opts)
	case sitetypes.LaravelFeatureHorizon:
		var task *asynq.Task
		task, err = jobs.NewEnableLaravelHorizonTaskWithReplacement(site.ID, serverID, userID, opts.DeleteQueues)
		if err == nil {
			err = s.EnqueueTask(task)
		}
	default:
		err = s.dispatchFeatureJob(enableTaskFactories, site, serverID, userID, feature)
	}
	if err != nil {
		s.rollbackPendingFeature(ctx, site, featureName)
		return err
	}

	s.broadcastSiteUpdate(ctx, serverID, site)

	return nil
}

// dispatchReverbWithOptions dispatches the Reverb enable job with env/caddyfile options
func (s *FeatureService) dispatchReverbWithOptions(site *models.Site, serverID string, userID *string, opts EnableFeatureOptions) error {
	task, err := jobs.NewEnableLaravelReverbTaskWithOptions(site.ID, serverID, userID, opts.ConfigureEnv, opts.UpdateCaddyfile)
	if err != nil {
		return fmt.Errorf("failed to create task: %w", err)
	}

	if err := s.EnqueueTask(task); err != nil {
		return fmt.Errorf("failed to enqueue task: %w", err)
	}

	return nil
}

// DisableFeature disables a Laravel feature for a site
func (s *FeatureService) DisableFeature(ctx context.Context, siteID, serverID, teamID string, userID *string, featureName string) error {
	feature := sitetypes.LaravelFeature(featureName)
	if !feature.IsValid() {
		return ErrInvalidFeature
	}

	site, err := s.Repos().Site().FindByIDAndServerAndTeam(ctx, siteID, serverID, teamID)
	if err != nil {
		return err
	}
	if err := ensureSiteConfigurationIdle(site); err != nil {
		return err
	}

	if !site.Type.IsLaravel() {
		return ErrFeatureNotLaravel
	}

	if site.HasPendingFeature(featureName) {
		return ErrFeaturePending
	}

	if !site.HasEnabledFeature(featureName) {
		return fiberutil.BadRequest(fmt.Sprintf("%s is not enabled", feature.Label()))
	}

	// Add to pending features
	if err := s.reserveFeature(ctx, site.ID, feature, false, false); err != nil {
		return err
	}

	// Dispatch the disable job
	if err := s.dispatchFeatureJob(disableTaskFactories, site, serverID, userID, feature); err != nil {
		s.rollbackPendingFeature(ctx, site, featureName)
		return err
	}

	s.broadcastSiteUpdate(ctx, serverID, site)

	return nil
}

func (s *FeatureService) reserveFeature(ctx context.Context, siteID string, feature sitetypes.LaravelFeature, enable, replaceQueues bool) error {
	return s.Repos().Site().WithLockedSite(ctx, siteID, func(tx *gorm.DB, site *models.Site) error {
		if site.HasPendingFeature(feature.String()) {
			return ErrFeaturePending
		}
		if site.HasEnabledFeature(feature.String()) == enable {
			return fiberutil.Conflict(fmt.Sprintf("%s already has the requested state", feature.Label()))
		}
		if enable {
			resources, err := repositories.FindManualLaravelResources(ctx, tx, site)
			if err != nil {
				return fmt.Errorf("check existing Laravel configuration: %w", err)
			}
			if err := resources.CheckEnable(feature); err != nil {
				return err
			}
			for _, conflict := range feature.ConflictsWith() {
				if site.HasPendingFeature(conflict.String()) {
					return ErrFeaturePending
				}
				canReplace := replaceQueues && feature == sitetypes.LaravelFeatureHorizon && conflict == sitetypes.LaravelFeatureQueue
				if site.HasEnabledFeature(conflict.String()) && !canReplace {
					return fiberutil.Conflict(fmt.Sprintf("Cannot enable %s while %s is enabled — disable %s first", feature.Label(), conflict.Label(), conflict.Label()))
				}
			}
		} else if feature == sitetypes.LaravelFeatureQueue && site.HasPendingFeature(sitetypes.LaravelFeatureHorizon.String()) {
			return ErrFeaturePending
		}
		site.AddPendingFeature(feature.String())
		return tx.Model(site).Select("PendingFeatures").Updates(site).Error
	})
}

// checkRedisInstalled checks if Redis is installed on the server
func (s *FeatureService) checkRedisInstalled(ctx context.Context, serverID string) error {
	if s.serverReader == nil {
		return fiberutil.BadRequest("Server reader not available")
	}

	installedServices, err := s.serverReader.FindServicesByServer(ctx, serverID)
	if err != nil {
		return fmt.Errorf("failed to check installed services: %w", err)
	}

	for _, svc := range installedServices {
		if svc.Type == servertypes.ServiceTypeRedis {
			return nil
		}
	}

	return fiberutil.BadRequest("Redis must be installed on the server before enabling Horizon. Install Redis from the server's Services tab first.")
}

// broadcastSiteUpdate broadcasts a site update event
func (s *FeatureService) broadcastSiteUpdate(ctx context.Context, serverID string, site *models.Site) {
	if s.serverReader == nil {
		return
	}

	server, err := s.serverReader.FindServerByID(ctx, serverID)
	if err != nil {
		return
	}

	s.BroadcastToTeam(server.TeamID, "site.updated", map[string]any{
		"team_id":   server.TeamID,
		"server_id": server.ID,
		"site_id":   site.ID,
	})
}

// dispatchFeatureJob dispatches the appropriate job for the feature
func (s *FeatureService) dispatchFeatureJob(factories map[sitetypes.LaravelFeature]taskFactoryFn, site *models.Site, serverID string, userID *string, feature sitetypes.LaravelFeature) error {
	factory, ok := factories[feature]
	if !ok {
		return fmt.Errorf("no job registered for feature: %s", feature)
	}

	task, err := factory(site.ID, serverID, userID)
	if err != nil {
		return fmt.Errorf("failed to create task: %w", err)
	}

	if err := s.EnqueueTask(task); err != nil {
		return fmt.Errorf("failed to enqueue task: %w", err)
	}

	return nil
}

// rollbackPendingFeature removes a feature from pending on dispatch failure
func (s *FeatureService) rollbackPendingFeature(ctx context.Context, site *models.Site, featureName string) {
	if err := s.Repos().Site().UpdateLaravelFeatures(ctx, site.ID, func(current *models.Site) error {
		current.RemovePendingFeature(featureName)
		return nil
	}); err != nil {
		s.LogError(err, "failed to roll back pending feature", "site_id", site.ID, "feature", featureName)
	}
}
