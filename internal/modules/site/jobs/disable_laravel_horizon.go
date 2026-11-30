package jobs

import (
	"context"

	"github.com/hibiken/asynq"

	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

const TypeDisableLaravelHorizon = "site:disable_laravel_horizon"

// DisableLaravelHorizonPayload holds data for disabling Laravel Horizon
type DisableLaravelHorizonPayload struct {
	SiteID   string  `json:"site_id"`
	ServerID string  `json:"server_id"`
	UserID   *string `json:"user_id,omitempty"`
}

// DisableLaravelHorizonJob disables Laravel Horizon for a site
type DisableLaravelHorizonJob struct {
	Deps    *JobDeps
	Payload DisableLaravelHorizonPayload

	FeatureJobHelpers
}

// NewDisableLaravelHorizonJob creates a new DisableLaravelHorizonJob
func NewDisableLaravelHorizonJob(p DisableLaravelHorizonPayload) pkgjobs.Handler {
	return &DisableLaravelHorizonJob{Deps: deps, Payload: p, FeatureJobHelpers: FeatureJobHelpers{Deps: deps}}
}

// Handle executes the disable Horizon job
func (j *DisableLaravelHorizonJob) Handle(ctx context.Context) error {
	return j.disableWorkerFeature(ctx, j.Payload.SiteID, j.Payload.ServerID, FeatureHorizon, j.Payload.UserID)
}

// Failed handles job failure
func (j *DisableLaravelHorizonJob) Failed(ctx context.Context, err error) {
	j.HandleFailure(ctx, err, j.Payload.SiteID, FeatureHorizon, "Failed to disable Laravel Horizon")
}

// NewDisableLaravelHorizonTask creates a disable Horizon task
func NewDisableLaravelHorizonTask(siteID, serverID string, userID *string) (*asynq.Task, error) {
	return pkgjobs.Task(TypeDisableLaravelHorizon, DisableLaravelHorizonPayload{
		SiteID:   siteID,
		ServerID: serverID,
		UserID:   userID,
	})
}
