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

const TypeEnableLaravelQueue = "site:enable_laravel_queue"

// EnableLaravelQueuePayload holds data for enabling Laravel queue
type EnableLaravelQueuePayload struct {
	SiteID   string  `json:"site_id"`
	ServerID string  `json:"server_id"`
	UserID   *string `json:"user_id,omitempty"`
}

// EnableLaravelQueueJob enables a Laravel queue worker for a site
type EnableLaravelQueueJob struct {
	Deps    *JobDeps
	Payload EnableLaravelQueuePayload
	FeatureJobHelpers

	// Model fields for Failed() callback
	site   *models.Site
	server *servermodels.Server
}

// NewEnableLaravelQueueJob creates a new EnableLaravelQueueJob
func NewEnableLaravelQueueJob(p EnableLaravelQueuePayload) pkgjobs.Handler {
	return &EnableLaravelQueueJob{
		Deps:              deps,
		Payload:           p,
		FeatureJobHelpers: FeatureJobHelpers{Deps: deps},
	}
}

// Handle executes the enable queue job
func (j *EnableLaravelQueueJob) Handle(ctx context.Context) error {
	result, err := j.LoadAndValidate(ctx, j.Payload.SiteID, j.Payload.ServerID, FeatureQueue)
	if err != nil {
		return err
	}
	if result.AlreadyEnabled {
		return nil
	}

	site, server := result.Site, result.Server
	j.site = site
	j.server = server

	j.Deps.Logger.Info().Str("site_id", site.ID).Str("server_id", server.ID).Msg("Enabling Laravel queue worker")

	userID := j.GetUserID(j.Payload.UserID, site)
	queue, err := j.createQueueWithConfig(ctx, site, server, userID)
	if err != nil {
		return err
	}

	// First deployment installs configured workers for sites that are not yet live.
	if site.InstalledAt != nil && !queue.IsInstalled() {
		install := InstallQueueJob{Deps: j.Deps, Payload: InstallQueuePayload{
			SiteID: site.ID, QueueID: queue.ID, UserID: j.Payload.UserID,
		}}
		if err := install.Handle(ctx); err != nil {
			return fmt.Errorf("install Laravel queue worker: %w", err)
		}
	}

	if err := j.EnableFeature(ctx, site, FeatureQueue, &queue.ID, nil); err != nil {
		return err
	}
	j.BroadcastFeatureEnabled(server, FeatureQueue, site.ID, queue.ID)
	j.Deps.Logger.Info().Str("site_id", site.ID).Str("queue_id", queue.ID).Msg("Laravel queue worker enabled successfully")

	return nil
}

// createQueueWithConfig creates a queue record with full queue worker configuration
func (j *EnableLaravelQueueJob) createQueueWithConfig(ctx context.Context, site *models.Site, server *servermodels.Server, userID string) (*models.Queue, error) {
	queueID := featureResourceID(site.ID, FeatureQueue)
	queue, err := j.Deps.Repos.Queue().FindByIDAndSite(ctx, queueID, site.ID)
	if err == nil {
		return queue, nil
	}
	if !fiberutil.IsNotFound(err) {
		return nil, err
	}
	command := fmt.Sprintf("%s %s/artisan queue:work", site.GetPhpBinary(), site.GetApplicationDirectory())

	maxTries := 3
	maxMemory := 128
	maxSecondsPerJob := 60
	restSecondsOnEmpty := 3
	failedJobDelaySeconds := 3

	appDir := site.GetApplicationDirectory()

	queue = &models.Queue{
		Command:               command,
		Directory:             &appDir,
		User:                  site.User,
		QueueConnection:       "database",
		QueueName:             "default",
		AutoStart:             true,
		AutoRestart:           true,
		NumProcs:              1,
		RedirectStderr:        true,
		StopWaitSeconds:       10,
		StopSignal:            "SIGTERM",
		MaxTries:              &maxTries,
		MaxMemory:             &maxMemory,
		MaxSecondsPerJob:      &maxSecondsPerJob,
		RestSecondsOnEmpty:    &restSecondsOnEmpty,
		FailedJobDelaySeconds: &failedJobDelaySeconds,
		RunOnMaintenance:      false,
		RunWithListen:         false,
	}
	queue.ID = queueID
	queue.SiteID = site.ID
	queue.TeamID = site.TeamID
	queue.ServerID = server.ID
	queue.UserID = userID

	if err := j.Deps.Repos.Queue().Create(ctx, queue); err != nil {
		return nil, fmt.Errorf("failed to create queue: %w", err)
	}

	return queue, nil
}

// Failed handles job failure
func (j *EnableLaravelQueueJob) Failed(ctx context.Context, err error) {
	queueID := featureResourceID(j.Payload.SiteID, FeatureQueue)
	if queue, findErr := j.Deps.Repos.Queue().FindByIDAndSite(ctx, queueID, j.Payload.SiteID); findErr == nil && !queue.IsInstalled() {
		install := InstallQueueJob{Deps: j.Deps, Payload: InstallQueuePayload{SiteID: j.Payload.SiteID, QueueID: queueID}}
		install.Failed(ctx, err)
	}
	j.HandleFailure(ctx, err, j.Payload.SiteID, FeatureQueue, "Failed to enable Laravel queue worker")
}

// NewEnableLaravelQueueTask creates an enable queue task
func NewEnableLaravelQueueTask(siteID, serverID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeEnableLaravelQueue, EnableLaravelQueuePayload{
		SiteID:   siteID,
		ServerID: serverID,
		UserID:   userID,
	})
}
