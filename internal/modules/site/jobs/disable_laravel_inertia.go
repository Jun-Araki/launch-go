package jobs

import (
	"context"

	"github.com/hibiken/asynq"

	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

const TypeDisableLaravelInertia = "site:disable_laravel_inertia"

// DisableLaravelInertiaPayload holds data for disabling Laravel Inertia SSR
type DisableLaravelInertiaPayload struct {
	SiteID   string  `json:"site_id"`
	ServerID string  `json:"server_id"`
	UserID   *string `json:"user_id,omitempty"`
}

// DisableLaravelInertiaJob disables Inertia SSR for a Laravel site
type DisableLaravelInertiaJob struct {
	Deps    *JobDeps
	Payload DisableLaravelInertiaPayload

	FeatureJobHelpers
}

// NewDisableLaravelInertiaJob creates a new DisableLaravelInertiaJob
func NewDisableLaravelInertiaJob(p DisableLaravelInertiaPayload) pkgjobs.Handler {
	return &DisableLaravelInertiaJob{Deps: deps, Payload: p, FeatureJobHelpers: FeatureJobHelpers{Deps: deps}}
}

// Handle executes the disable Inertia job
func (j *DisableLaravelInertiaJob) Handle(ctx context.Context) error {
	return j.disableWorkerFeature(ctx, j.Payload.SiteID, j.Payload.ServerID, FeatureInertia, j.Payload.UserID)
}

// Failed handles job failure
func (j *DisableLaravelInertiaJob) Failed(ctx context.Context, err error) {
	j.HandleFailure(ctx, err, j.Payload.SiteID, FeatureInertia, "Failed to disable Laravel Inertia SSR")
}

// NewDisableLaravelInertiaTask creates a disable Inertia task
func NewDisableLaravelInertiaTask(siteID, serverID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeDisableLaravelInertia, DisableLaravelInertiaPayload{
		SiteID:   siteID,
		ServerID: serverID,
		UserID:   userID,
	})
}
