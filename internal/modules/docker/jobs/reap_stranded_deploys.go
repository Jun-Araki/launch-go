package jobs

import (
	"context"
	"time"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

// TypeReapStrandedDeploys is the asynq task type for the periodic sweep that
// ends deploys no job is running any more.
//
// A deploy job normally records its own outcome. It cannot when the worker is
// killed mid-deploy (out of memory, a release restarting the worker), and it
// could not before failures were recorded past the job's deadline. Either way
// the workload stays on "building" and its deployment on "deploying", with a
// spinner in the UI that nothing will ever stop.
//
// A deploy job cannot outlive deployJobTimeout, so a workload on "building"
// for longer than deployStaleAfter has no job behind it. The sweep moves it
// and its in-flight deployments to "failed" and broadcasts the usual failure
// event.
const TypeReapStrandedDeploys = "docker:reap_stranded_deploys"

// strandedDeployMessage is stored on the deployments the sweep ends.
const strandedDeployMessage = "Deploy ended without recording a result. The deploy job stopped before it finished; start a new deployment."

// strandedDeployBatch caps one sweep. Stranded workloads are rare; anything
// past the cap is picked up by the next run.
const strandedDeployBatch = 200

// ReapStrandedDeploysPayload is empty: the sweep walks every workload.
type ReapStrandedDeploysPayload struct{}

// ReapStrandedDeploysJob is the scheduler tick.
type ReapStrandedDeploysJob struct {
	Deps    *JobDeps
	Payload ReapStrandedDeploysPayload
}

// NewReapStrandedDeploysJob is the asynq constructor (see register.go).
func NewReapStrandedDeploysJob(p ReapStrandedDeploysPayload) pkgjobs.Handler {
	return &ReapStrandedDeploysJob{Deps: deps, Payload: p}
}

// strandedWorkload is the part of an application or compose row the sweep
// needs: enough to end it and to route the failure event.
type strandedWorkload struct {
	ID       string
	TeamID   string
	ServerID string
}

// strandedTarget describes one of the two workload kinds the sweep covers.
type strandedTarget struct {
	model      func() any
	targetType string
	idKey      string
	event      string
}

var strandedTargets = []strandedTarget{
	{model: func() any { return &models.Application{} }, targetType: "application", idKey: "application_id", event: "docker.application.failed"},
	{model: func() any { return &models.Compose{} }, targetType: "compose", idKey: "compose_id", event: "docker.compose.failed"},
}

func (j *ReapStrandedDeploysJob) Handle(ctx context.Context) error {
	now := time.Now().UTC()
	cutoff := now.Add(-deployStaleAfter)
	for _, target := range strandedTargets {
		if err := j.reap(ctx, target, cutoff, now); err != nil {
			return err
		}
	}
	return nil
}

func (j *ReapStrandedDeploysJob) reap(ctx context.Context, target strandedTarget, cutoff, now time.Time) error {
	var stranded []strandedWorkload
	if err := j.Deps.DB.WithContext(ctx).Model(target.model()).
		Where("status = ? AND updated_at < ?", dockertypes.ApplicationStatusBuilding, cutoff).
		Limit(strandedDeployBatch).
		Find(&stranded).Error; err != nil {
		return err
	}

	for _, workload := range stranded {
		// The workload and its deployments change together. Were the workload
		// to leave "building" alone, a later sweep would no longer find it and
		// its deployments would stay on "deploying" for good; rolled back, the
		// next sweep finds the workload again and retries both.
		ended := false
		deploymentID := ""
		err := j.Deps.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Conditional on the same test, so a deploy that started between
			// the read above and this write keeps its "building".
			res := tx.Model(target.model()).
				Where("id = ? AND status = ? AND updated_at < ?", workload.ID, dockertypes.ApplicationStatusBuilding, cutoff).
				Updates(map[string]any{"status": dockertypes.ApplicationStatusFailed, "updated_at": now})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return nil
			}
			ended = true
			var err error
			deploymentID, err = failInFlightDeployments(tx, target, workload, now)
			return err
		})
		if err != nil {
			j.Deps.Logger.Error().Err(err).Str(target.idKey, workload.ID).Msg("failed to end stranded deploy")
			continue
		}
		if !ended {
			continue
		}

		payload := map[string]any{
			target.idKey: workload.ID,
			"team_id":    workload.TeamID,
			"server_id":  workload.ServerID,
			"status":     "failed",
			"error":      strandedDeployMessage,
		}
		if deploymentID != "" {
			payload["deployment_id"] = deploymentID
		}
		j.Deps.Logger.Warn().Str(target.idKey, workload.ID).Msg("ended a deploy stranded on building")
		j.Deps.BroadcastToTeam(workload.TeamID, target.event, payload)
	}
	return nil
}

// failInFlightDeployments ends the workload's deployments that were being
// worked on and returns the newest one's ID for the failure event. "pending"
// rows are left alone: those are placeholders waiting on GitHub Actions or the
// queue, and a newer deploy supersedes them.
func failInFlightDeployments(
	tx *gorm.DB, target strandedTarget, workload strandedWorkload, now time.Time,
) (string, error) {
	inFlight := []string{
		string(dockertypes.DeploymentStatusBuilding),
		string(dockertypes.DeploymentStatusDeploying),
	}
	scope := func() *gorm.DB {
		return tx.Model(&models.Deployment{}).
			Where("target_type = ? AND target_id = ? AND status IN ?", target.targetType, workload.ID, inFlight)
	}

	var newest []string
	if err := scope().Order("created_at DESC").Limit(1).Pluck("id", &newest).Error; err != nil {
		return "", err
	}
	if err := scope().Updates(map[string]any{
		"status":      dockertypes.DeploymentStatusFailed,
		"finished_at": now,
		"error":       strandedDeployMessage,
	}).Error; err != nil {
		return "", err
	}
	if len(newest) == 0 {
		return "", nil
	}
	return newest[0], nil
}

// Failed is asynq's framework-level callback. Nothing to undo: the next run
// retries the whole sweep.
func (j *ReapStrandedDeploysJob) Failed(_ context.Context, err error) {
	j.Deps.Logger.Error().Err(err).Msg("reap-stranded-deploys job failed at the framework level")
}

// NewReapStrandedDeploysTask packages the asynq task for the scheduler.
func NewReapStrandedDeploysTask() (*asynq.Task, error) {
	return pkgjobs.Task(TypeReapStrandedDeploys, ReapStrandedDeploysPayload{})
}
