package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kkz6/launch-go/internal/modules/docker/gitaccess"
	"github.com/kkz6/launch-go/internal/modules/docker/registryaccess"
	"github.com/kkz6/launch-go/internal/modules/git/access"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
)

// TypeDeployApplication is the asynq task type for deploying a docker
// application.
const TypeDeployApplication = "docker:deploy_application"

// deployJobTimeout bounds the whole queue job for an application or compose
// deploy. Without it asynq applies its 30-minute default, which is also the
// deploy task's own limit. The job starts its clock before the task does, so
// the job deadline fired first and cancelled a build the task still allowed.
// The extra five minutes cover the lookups and SSH round-trips around the task.
const deployJobTimeout = 35 * time.Minute

// deployFailurePersistTimeout bounds the writes that record a failed deploy.
// They run on a context detached from the job's, so they still go through
// after the job's deadline has passed.
const deployFailurePersistTimeout = 15 * time.Second

// deployStaleAfter is how long a workload's "building" status is trusted. The
// job sets "building" when it starts and cannot run longer than
// deployJobTimeout, so past that plus a margin no job is behind the status any
// more: the worker was killed mid-deploy, or the row predates failures being
// recorded after the deadline.
const deployStaleAfter = deployJobTimeout + 5*time.Minute

// DeployInFlight reports whether a deploy job can still be running for a
// workload with this status. The Deploy and Reload endpoints refuse a second
// run only while it holds, so a workload stranded on "building" frees itself
// instead of refusing every deploy from then on. updatedAt is the workload
// row's, which the job touches when it sets "building".
func DeployInFlight(status dockertypes.ApplicationStatus, updatedAt *time.Time, now time.Time) bool {
	if status != dockertypes.ApplicationStatusBuilding {
		return false
	}
	if updatedAt == nil {
		return true
	}
	return now.Sub(*updatedAt) < deployStaleAfter
}

// buildingFields is what a deploy job writes when it starts work on a workload.
// updated_at is set explicitly, in UTC, because DeployInFlight and the stranded
// deploy reaper measure from it: the column has no time zone, so a value
// stamped in the worker's local zone would read back shifted by its offset.
func buildingFields(now time.Time) map[string]any {
	return map[string]any{
		"status":     dockertypes.ApplicationStatusBuilding,
		"updated_at": now.UTC(),
	}
}

// deployDeadlineMessage is what the deployment row shows when the queue job's
// own deadline stopped the deploy, in place of "context deadline exceeded".
const deployDeadlineMessage = "Deploy stopped: it was still running when the time limit for a deploy job was reached."

// deployFailureCause returns the lead line for a failed deploy's error text and
// the task output to append after it. ctx is the job's own context: when its
// deadline is what stopped the deploy, the task runner reports only the bare
// context error — as the returned error or as the task's whole output — so
// that is replaced with a sentence a customer can act on.
func deployFailureCause(ctx context.Context, output string, runErr error) (string, string) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if strings.TrimSpace(output) == context.DeadlineExceeded.Error() {
			output = ""
		}
		return deployDeadlineMessage, output
	}
	if runErr == nil {
		return "", output
	}
	return runErr.Error(), output
}

// failurePersistContext returns a context for recording a failed deploy. When
// the job's deadline is what failed the deploy, the job's own context is
// already cancelled; writing with it would leave the workload on "building",
// and a workload on "building" refuses every further deploy.
func failurePersistContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), deployFailurePersistTimeout)
}

// DeployApplicationPayload travels through asynq — IDs only, never model
// pointers (per CLAUDE.md "Callback data must only contain IDs").
//
// GitHub Actions carries an image and an opaque, deployment-bound registry
// reference. Repository access snapshots fence work queued before revocation.
type DeployApplicationPayload struct {
	GitAccess                   *access.Snapshot  `json:"git_access,omitempty"`
	Dependencies                []access.Snapshot `json:"git_dependencies,omitempty"`
	RegistryCredentialReference string            `json:"registry_credential_reference,omitempty"`
	ApplicationID               string            `json:"application_id"`
	DeploymentID                string            `json:"deployment_id"`
	ServerID                    string            `json:"server_id"`
	TeamID                      string            `json:"team_id"`

	// OverrideImage forces SourceType=image with this image. Set by the
	// GHA webhook with the tag the workflow just pushed to GHCR.
	OverrideImage string `json:"override_image,omitempty"`
	// Legacy fields are decoded only to reject old queued raw credentials. The
	// worker fills them in memory after redeeming a protected registry lease.
	OverrideRegistryURL      string `json:"override_registry_url,omitempty"`
	OverrideRegistryUsername string `json:"override_registry_username,omitempty"`
	OverrideRegistryPassword string `json:"override_registry_password,omitempty"`
	// OverrideRegistryPasswordMintedAtUnix carries the unix-seconds
	// timestamp at which the GHCR pull bearer was minted (workflow
	// side, UTC). Used to fail fast with a clear error if the bearer
	// is about to expire by the time the deploy job actually runs —
	// rather than letting docker pull surface an opaque 401. Empty
	// when the password isn't a workflow-minted bearer (e.g. when
	// falling back to the GitHub App installation token path).
	OverrideRegistryPasswordMintedAtUnix string `json:"override_registry_password_minted_at_unix,omitempty"`

	// Recreate switches the job into "reload" mode: re-run the
	// container from the image already on the host (app.image_tag)
	// with the freshly-hydrated env vars + volumes, skipping the
	// clone/build/pull entirely. Used by the Restart/Reload action to
	// apply env/config changes without a rebuild. Fails fast if the
	// app has no built image yet.
	Recreate bool `json:"recreate,omitempty"`
}

// String returns a redacted JSON view of the payload. Any code path
// that prints this struct (logger.Interface, fmt.Sprintf, asynq
// retry logs, debug dumps) ends up here — making the bearer
// IMPOSSIBLE to leak via accidental formatting.
//
// This is the SINGLE place to update if the payload ever gains
// another secret. Locked in by TestDeployApplicationPayload_StringRedaction.
func (p DeployApplicationPayload) String() string {
	redacted := p
	if redacted.OverrideRegistryPassword != "" {
		redacted.OverrideRegistryPassword = "[REDACTED]"
	}
	b, err := json.Marshal(redacted)
	if err != nil {
		return fmt.Sprintf("DeployApplicationPayload{app=%s, deploy=%s, marshal_err=%v}",
			p.ApplicationID, p.DeploymentID, err)
	}
	return string(b)
}

// DeployApplicationJob runs the deploy script on the docker server,
// parses the LAUNCH markers from the output to extract container_id +
// image_ref, persists those onto the application, and broadcasts the
// terminal state.
//
// We run the SSH task synchronously (Dispatch, not RunInBackground)
// because the deploy is bounded by the script's 30-minute timeout and
// we want the container_id back inline to write a single completed
// deployment row.
type DeployApplicationJob struct {
	Deps    *JobDeps
	Payload DeployApplicationPayload

	app        *models.Application
	deployment *models.Deployment
	project    *models.Project
	server     *servermodels.Server
}

// NewDeployApplicationJob is the constructor asynq picks up via
// pkgjobs.RegisterTyped — see register.go.
func NewDeployApplicationJob(p DeployApplicationPayload) pkgjobs.Handler {
	return &DeployApplicationJob{Deps: deps, Payload: p}
}

// Handle is the asynq entrypoint. Any error returned causes asynq to
// retry with backoff, so we only return errors that are genuinely
// transient (DB unavailable, etc.). User-error failures (image not
// found, build failure) are recorded on the deployment row and we
// return nil so asynq doesn't retry a build that will fail the same way.
func (j *DeployApplicationJob) Handle(ctx context.Context) error {
	if err := j.loadModels(ctx); err != nil {
		return err
	}

	if !j.Payload.Recreate {
		if _, err := gitaccess.Resolve(ctx, j.Deps.DB, j.Deps.GitProviders, j.app.TeamID, j.app.SourceConfig, access.Clone, j.Payload.GitAccess, true); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
	}
	if j.Payload.OverrideRegistryPassword != "" {
		j.markDeploymentFailed(ctx, "legacy queued registry credentials are no longer accepted; start a new deployment")
		return nil
	}
	if j.Payload.RegistryCredentialReference != "" {
		packageName, _ := j.app.SourceConfig["gha_image_repository"].(string)
		if err := registryaccess.ValidateImage(j.Payload.OverrideImage, packageName); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
		password, err := registryaccess.Redeem(ctx, j.Deps.DB, j.Payload.RegistryCredentialReference, j.deployment, packageName, j.Payload.GitAccess)
		if err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
		j.Payload.OverrideRegistryURL = "ghcr.io"
		j.Payload.OverrideRegistryUsername = "oauth2"
		j.Payload.OverrideRegistryPassword = password
		defer registryaccess.Delete(context.WithoutCancel(ctx), j.Deps.DB, j.Payload.RegistryCredentialReference)
	}
	// Fail fast if the GHCR pull bearer the workflow stamped on the
	// payload is about to expire. Without this, docker pull would
	// surface an opaque 401 with no hint why — and asynq would retry
	// the same stale-token deploy in a loop. The customer is far
	// better off seeing a clear "your queue was stalled; re-trigger
	// the workflow" message + a non-retriable failure than wasting
	// asynq retries on a token that's already dead. See
	// gha_webhook_handler.go for where mintedAtUnix gets stamped.
	if reason, expired := ghcrBearerExpiredSoon(j.Payload.OverrideRegistryPasswordMintedAtUnix, time.Now().UTC()); expired {
		j.Deps.Logger.Warn().
			Str("application_id", j.Payload.ApplicationID).
			Str("deployment_id", j.Payload.DeploymentID).
			Str("reason", reason).
			Msg("GHA deploy: GHCR pull bearer expired before deploy ran")
		j.markDeploymentFailed(ctx,
			"GHCR pull token expired before this deploy could run "+
				"(the queue was stalled for longer than the token's ~1h "+
				"lifetime). Re-trigger the workflow on GitHub to mint a "+
				"fresh token and try again.")
		return nil
	}

	// Reload/restart ("recreate with current env") vs a real deploy.
	// The in-flight UI label differs ("Restarting…" vs "Deploying…")
	// but the persisted application status is "building" either way —
	// both run the SSH task and flip to a terminal state below.
	inflightStatus := "building"
	if j.Payload.Recreate {
		inflightStatus = "restarting"
	}

	now := time.Now().UTC()
	if j.deployment != nil {
		if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, map[string]any{
			"status":     dockertypes.DeploymentStatusDeploying,
			"started_at": now,
		}); err != nil {
			j.Deps.Logger.Error().Err(err).Msg("failed to mark deployment as deploying")
		}
	}

	// Flip application status to "building" so the UI shows a spinner
	// while the SSH task runs. The terminal status is set below.
	if err := j.Deps.Repos.Application().UpdateFields(ctx, j.app.ID, buildingFields(now)); err != nil {
		j.Deps.Logger.Error().Err(err).Msg("failed to mark application as building")
	}
	deployingPayload := map[string]any{
		"application_id": j.app.ID,
		"status":         inflightStatus,
	}
	// No deployment_id on the toast-only restart path — the frontend keys
	// the "View logs" affordance off it, and there's no row to view.
	if j.deployment != nil {
		deployingPayload["deployment_id"] = j.deployment.ID
	}
	j.broadcast("docker.application.deploying", deployingPayload)

	cfg := tasks.DeployConfig{
		DeploymentID:  j.Payload.DeploymentID,
		ProjectSlug:   tasks.SlugFromName(j.project.Name),
		AppSlug:       tasks.SlugFromName(j.app.Name),
		ContainerName: tasks.ContainerNameFor(j.project, j.app),
		SourceType:    j.app.SourceType,
	}
	hydrateSourceConfig(&cfg, j.app)

	// GitHub-Actions override path. Pure function so it's unit-testable
	// without standing up a worker or stubbing the DB.
	applyDeployApplicationOverrides(&cfg, j.Payload)

	// Reload/restart path: reuse the image already on the host and skip
	// clone/build/pull. The container is recreated with the env vars +
	// volumes hydrated below, so changed runtime config is applied
	// without a rebuild. The script prefers the image the running
	// container is currently using; cfg.Image is a best-effort fallback
	// (latest deployment's image_ref) for when the container is gone.
	if j.Payload.Recreate {
		cfg.RecreateOnly = true
		if ref, err := j.Deps.Repos.Deployment().LatestImageRefForTarget(ctx, "application", j.app.ID); err != nil {
			j.Deps.Logger.Warn().Err(err).Str("application_id", j.app.ID).
				Msg("recreate: could not resolve fallback image_ref; relying on the running container's image")
		} else {
			cfg.Image = ref
		}
	}
	// Resolve a canonical clone URL and separately delivered repository credentials.
	if !j.Payload.Recreate && cfg.GitRepo != "" {
		var err error
		cfg.GitRepo, cfg.GitCredentials, err = j.Deps.resolveCloneCredentials(ctx, j.app.TeamID, j.app.SourceConfig, cfg.GitRepo, j.Payload.GitAccess, j.Payload.Dependencies)
		if err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
	}

	// Resolve registry authentication for image sources. Either path
	// (saved credential / inline) lands plaintext creds on the cfg
	// — the deploy script pipes them to `docker login --password-
	// stdin` so they never appear in `ps`. Best-effort: if the saved
	// credential lookup fails (deleted between create and deploy)
	// we fall through to no-auth and the pull will surface the real
	// "image not found" error on the deploy log.
	if j.Payload.OverrideImage == "" && j.app.SourceType == dockertypes.SourceTypeImage {
		if j.app.RegistryCredentialID != nil && *j.app.RegistryCredentialID != "" {
			if cred, err := j.Deps.Repos.RegistryCredential().FindByIDForTeam(
				ctx, *j.app.RegistryCredentialID, j.app.TeamID,
			); err == nil {
				if cred.RegistryURL != nil {
					cfg.RegistryURL = *cred.RegistryURL
				}
				cfg.RegistryUsername = cred.Username.String()
				cfg.RegistryPassword = cred.Password.String()
			} else {
				j.Deps.Logger.Warn().Err(err).
					Str("application_id", j.app.ID).
					Str("registry_credential_id", *j.app.RegistryCredentialID).
					Msg("registry credential lookup failed; pull will run unauthenticated")
			}
		} else if j.app.RegistryUsername != nil && *j.app.RegistryUsername != "" &&
			!j.app.RegistryPassword.IsEmpty() {
			cfg.RegistryUsername = *j.app.RegistryUsername
			cfg.RegistryPassword = j.app.RegistryPassword.String()
			// Inline credentials don't carry a URL field of their own
			// in the model — source_config holds it for that path.
			if rawURL, ok := map[string]any(j.app.SourceConfig)["registry_url"].(string); ok {
				cfg.RegistryURL = rawURL
			}
		}
	}

	// Hydrate env vars + volumes from their child tables. Best-effort:
	// transient read errors are logged but don't block the deploy — a
	// fresh app with no env vars deploys cleanly with an empty list.
	if envVars, err := j.Deps.Repos.EnvVar().ListForApplication(ctx, j.app.ID); err == nil {
		// Load project env vars once so we can resolve any
		// `${{project.<KEY>}}` references in this app's own env values.
		// Best-effort: a project-level lookup failure just leaves the
		// references literal — the user will see `${{project.X}}`
		// inside the container instead of a silently-empty value.
		projectEnv, perr := j.Deps.Repos.ProjectEnvVar().ListMapForProject(ctx, j.app.ProjectID)
		if perr != nil {
			j.Deps.Logger.Warn().Err(perr).Str("project_id", j.app.ProjectID).
				Msg("failed to load project env; ${{project.*}} references will not resolve")
			projectEnv = map[string]string{}
		}
		cfg.EnvVars = make([]tasks.EnvVar, 0, len(envVars))
		for _, e := range envVars {
			cfg.EnvVars = append(cfg.EnvVars, tasks.EnvVar{
				Key:   e.Key,
				Value: tasks.ResolveProjectRefs(string(e.Value), projectEnv),
			})
		}
	} else {
		j.Deps.Logger.Warn().Err(err).Str("application_id", j.app.ID).
			Msg("failed to load env vars; deploying without them")
	}

	// Build-time secrets ride alongside runtime env vars but flow into
	// `docker build --mount=type=secret`, not `docker run --env-file`.
	// Same best-effort posture — a read failure logs + skips; the build
	// proceeds without secrets (and any RUN steps that need them will
	// fail loudly, which is the correct failure mode).
	if buildSecrets, err := j.Deps.Repos.BuildSecret().ListForApplication(ctx, j.app.ID); err == nil {
		cfg.BuildSecrets = make([]tasks.BuildSecret, 0, len(buildSecrets))
		for _, s := range buildSecrets {
			cfg.BuildSecrets = append(cfg.BuildSecrets, tasks.BuildSecret{
				Name:  s.Name,
				Value: string(s.Value),
			})
		}
	} else {
		j.Deps.Logger.Warn().Err(err).Str("application_id", j.app.ID).
			Msg("failed to load build secrets; building without them")
	}

	// Advanced knobs travel through build_config; missing keys leave
	// the corresponding cfg field at zero (the script picks its default).
	build := map[string]any(j.app.BuildConfig)
	if v, ok := build["cpu_limit"].(string); ok {
		cfg.CPULimit = v
	}
	if v, ok := build["memory_limit"].(string); ok {
		cfg.MemoryLimit = v
	}
	if v, ok := build["restart_policy"].(string); ok {
		cfg.RestartPolicy = v
	}
	if v, ok := build["healthcheck_command"].(string); ok {
		cfg.HealthcheckCommand = v
	}
	if v, ok := build["extra_ports"].([]any); ok {
		for _, p := range v {
			if s, ok := p.(string); ok {
				cfg.ExtraPorts = append(cfg.ExtraPorts, s)
			}
		}
	}

	if vols, err := j.Deps.Repos.Volume().ListForApplication(ctx, j.app.ID); err == nil {
		cfg.Volumes = make([]tasks.Volume, 0, len(vols))
		for _, v := range vols {
			hp := ""
			if v.HostPath != nil {
				hp = *v.HostPath
			}
			cfg.Volumes = append(cfg.Volumes, tasks.Volume{
				Name:      v.Name,
				MountPath: v.MountPath,
				Type:      v.Type,
				HostPath:  hp,
			})
		}
	} else {
		j.Deps.Logger.Warn().Err(err).Str("application_id", j.app.ID).
			Msg("failed to load volumes; deploying without them")
	}

	if !j.Payload.Recreate {
		if _, err := gitaccess.Resolve(ctx, j.Deps.DB, j.Deps.GitProviders, j.app.TeamID, j.app.SourceConfig, access.Clone, j.Payload.GitAccess, true); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
		if _, err := gitaccess.ResolveDependencies(ctx, j.Deps.DB, j.Deps.GitProviders, j.app.TeamID, j.app.SourceConfig, j.Payload.Dependencies, true); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
	}
	task := tasks.DeployApplication(cfg)
	if !j.Payload.Recreate {
		if err := j.Deps.guardGitTask(task, j.app.TeamID, j.app.SourceConfig, j.Payload.GitAccess, j.Payload.Dependencies, j.deployment, j.Payload.RegistryCredentialReference); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
	}
	// TrackInDB() persists a server-tasks row before SSH starts so the
	// frontend can stream live build/deploy output via ServerLogViewer
	// entity="task" :entity-id="task_id" — same pattern site
	// deployments use.
	result, runErr := j.Deps.RunTask(j.server, task).AsRoot().TrackInDB().
		OnTaskCreated(func(taskID string) {
			// Toast-only restart: no deployment row, so nothing to attach
			// the task to and no "View Logs" affordance to surface.
			if j.deployment == nil {
				return
			}
			// Persist + broadcast the task ID the moment the task row is
			// created (before SSH finishes) so the Deployments tab's
			// "View Logs" button appears and streams the live build/deploy
			// output WHILE it runs — not only after the deploy completes.
			if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, map[string]any{"task_id": taskID}); err != nil {
				j.Deps.Logger.Error().Err(err).Str("deployment_id", j.deployment.ID).Msg("failed to attach task to deployment")
			}
			j.deployment.TaskID = &taskID
			j.broadcast("docker.application.deploying", map[string]any{
				"application_id": j.app.ID,
				"deployment_id":  j.deployment.ID,
				"task_id":        taskID,
				"status":         "building",
			})
		}).
		Dispatch(ctx)

	output := ""
	exitCode := -1
	taskID := ""
	if result != nil {
		output = result.GetOutput()
		exitCode = result.GetExitCode()
		if result.TaskModel != nil {
			taskID = result.TaskModel.ID
		}
	}
	// Persist the task ID onto the deployment row so the Deployments
	// tab's "View logs" can subscribe to the live log stream. Done
	// before the success/failure branch so the task_id is visible
	// whether the deploy passed or failed.
	if taskID != "" && j.deployment != nil {
		if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, map[string]any{
			"task_id": taskID,
		}); err != nil {
			j.Deps.Logger.Error().Err(err).Str("deployment_id", j.deployment.ID).Msg("failed to persist deployment task ID")
		}
		j.deployment.TaskID = &taskID
	}

	if runErr != nil || (result != nil && !result.IsSuccessful()) {
		j.handleFailure(ctx, output, runErr, exitCode)
		// Returning nil so asynq doesn't retry a doomed build; the user
		// triggers a redeploy from the UI if they want another attempt.
		return nil
	}

	if !j.Payload.Recreate {
		if _, err := gitaccess.Resolve(ctx, j.Deps.DB, j.Deps.GitProviders, j.app.TeamID, j.app.SourceConfig, access.Clone, j.Payload.GitAccess, true); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
		if _, err := gitaccess.ResolveDependencies(ctx, j.Deps.DB, j.Deps.GitProviders, j.app.TeamID, j.app.SourceConfig, j.Payload.Dependencies, true); err != nil {
			j.markDeploymentFailed(ctx, err.Error())
			return nil
		}
	}
	containerID, imageRef := parseDeployMarkers(output)
	j.handleSuccess(ctx, containerID, imageRef)
	return nil
}

// Failed is asynq's job-level failure callback (called when Handle
// returns an error or panics). We use this only for the "loadModels
// failed" / DB-unavailable case since Handle traps user-error failures
// itself.
func (j *DeployApplicationJob) Failed(ctx context.Context, err error) {
	j.Deps.Logger.Error().Err(err).
		Str("application_id", j.Payload.ApplicationID).
		Str("deployment_id", j.Payload.DeploymentID).
		Msg("deploy application job failed at the framework level")

	// Best-effort: mark the deployment as failed if we can. The toast-only
	// restart path carries no deployment ID — nothing to mark.
	if j.Payload.DeploymentID == "" {
		return
	}
	ctx, cancel := failurePersistContext(ctx)
	defer cancel()
	finishedAt := time.Now().UTC()
	errMsg := err.Error()
	if updateErr := j.Deps.DB.WithContext(ctx).Model(&models.Deployment{}).Where("id = ? AND team_id = ? AND server_id = ? AND target_type = ? AND target_id = ?", j.Payload.DeploymentID, j.Payload.TeamID, j.Payload.ServerID, "application", j.Payload.ApplicationID).Updates(map[string]any{
		"status":      dockertypes.DeploymentStatusFailed,
		"finished_at": finishedAt,
		"error":       errMsg,
	}).Error; updateErr != nil {
		j.Deps.Logger.Error().Err(updateErr).Str("deployment_id", j.Payload.DeploymentID).Msg("failed to persist framework deployment failure")
	}
}

// loadModels hydrates j.{app, deployment, project, server} or returns
// a wrapped error indicating which lookup failed.
func (j *DeployApplicationJob) loadModels(ctx context.Context) error {
	var err error
	// Restart ("recreate with current env") runs WITHOUT a Deployment
	// history row — it's a lightweight, toast-only action (see
	// ApplicationService.recreateApplication). Only load the deployment
	// when the payload carries an ID; every deployment-row write below is
	// gated on j.deployment != nil, so a normal deploy (which always has
	// an ID) behaves exactly as before.
	if j.Payload.DeploymentID != "" {
		j.deployment, err = j.Deps.Repos.Deployment().FindByID(ctx, j.Payload.DeploymentID)
		if err != nil {
			return fmt.Errorf("find deployment: %w", err)
		}
	}
	j.app, err = j.Deps.Repos.Application().FindByIDAndTeamServer(
		ctx, j.Payload.ApplicationID, j.Payload.TeamID, j.Payload.ServerID,
	)
	if err != nil {
		return fmt.Errorf("find application: %w", err)
	}
	j.project, err = j.Deps.Repos.Project().FindByIDAndTeamServer(
		ctx, j.app.ProjectID, j.Payload.TeamID, j.Payload.ServerID,
	)
	if err != nil {
		return fmt.Errorf("find project: %w", err)
	}
	j.server, err = j.Deps.ServerRepos.Server().FindByID(ctx, j.Payload.ServerID)
	if err != nil {
		return fmt.Errorf("find server: %w", err)
	}
	if j.server.TeamID != j.Payload.TeamID {
		return fmt.Errorf("server does not belong to workload workspace")
	}
	if j.deployment != nil && (j.deployment.TeamID != j.Payload.TeamID || j.deployment.ServerID != j.Payload.ServerID || j.deployment.TargetType != "application" || j.deployment.TargetID != j.app.ID) {
		return fmt.Errorf("deployment does not belong to workload")
	}
	return nil
}

func (j *DeployApplicationJob) handleSuccess(ctx context.Context, containerID, imageRef string) {
	finishedAt := time.Now().UTC()

	if j.deployment != nil {
		deploymentUpdates := map[string]any{
			"status":      dockertypes.DeploymentStatusSuccess,
			"finished_at": finishedAt,
		}
		if imageRef != "" {
			deploymentUpdates["image_ref"] = imageRef
		}
		if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, deploymentUpdates); err != nil {
			j.Deps.Logger.Error().Err(err).Str("deployment_id", j.deployment.ID).Msg("failed to persist successful deployment state")
		}
	}

	appUpdates := map[string]any{
		"status":           dockertypes.ApplicationStatusRunning,
		"last_deployed_at": finishedAt,
	}
	if containerID != "" {
		appUpdates["container_id"] = containerID
	}
	if err := j.Deps.Repos.Application().UpdateFields(ctx, j.app.ID, appUpdates); err != nil {
		j.Deps.Logger.Error().Err(err).Str("application_id", j.app.ID).Msg("failed to persist successful application state")
	}

	// Re-sync Traefik so routing rules reflect the just-deployed
	// container name. Same path that domain mutations take — keeps the
	// behaviour consistent so an operator can reason about one resync
	// path, not two.
	if syncTask, err := NewSyncTraefikConfigTask(j.app.ID, j.Payload.ServerID, j.Payload.TeamID); err == nil {
		// Queue.Enqueue returns (taskID, error). We don't need the id here.
		if _, enqErr := j.Deps.Queue.Enqueue(syncTask); enqErr != nil {
			j.Deps.Logger.Error().Err(enqErr).Msg("failed to enqueue traefik resync after deploy")
		}
	}

	deployedPayload := map[string]any{
		"application_id": j.app.ID,
		"container_id":   containerID,
		"image_ref":      imageRef,
		"status":         "running",
	}
	if j.deployment != nil {
		deployedPayload["deployment_id"] = j.deployment.ID
	}
	j.broadcast("docker.application.deployed", deployedPayload)
}

func (j *DeployApplicationJob) handleFailure(ctx context.Context, output string, runErr error, exitCode int) {
	errMsg, output := deployFailureCause(ctx, output, runErr)
	ctx, cancel := failurePersistContext(ctx)
	defer cancel()
	finishedAt := time.Now().UTC()

	// Append the tail of the script output. Cap the length so a runaway
	// build log doesn't blow up the deployments row.
	if output != "" {
		tail := output
		if len(tail) > 4000 {
			tail = "…" + tail[len(tail)-4000:]
		}
		if errMsg != "" {
			errMsg += "\n\n--- output tail ---\n" + tail
		} else {
			errMsg = tail
		}
	}

	if j.deployment != nil {
		if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, map[string]any{
			"status":      dockertypes.DeploymentStatusFailed,
			"finished_at": finishedAt,
			"error":       errMsg,
		}); err != nil {
			j.Deps.Logger.Error().Err(err).Str("deployment_id", j.deployment.ID).Msg("failed to persist deployment failure state")
		}
	}
	if err := j.Deps.Repos.Application().UpdateFields(ctx, j.app.ID, map[string]any{
		"status": dockertypes.ApplicationStatusFailed,
	}); err != nil {
		j.Deps.Logger.Error().Err(err).Str("application_id", j.app.ID).Msg("failed to persist application failure state")
	}

	failedPayload := map[string]any{
		"application_id": j.app.ID,
		"status":         "failed",
		"exit_code":      exitCode,
		// Send a short error summary to the UI; on the deploy path the full
		// output sits on the deployment row for the user to inspect.
		"error": summarise(errMsg),
	}
	if j.deployment != nil {
		failedPayload["deployment_id"] = j.deployment.ID
	}
	j.broadcast("docker.application.failed", failedPayload)
}

// broadcast sends an event to the team channel with the routing fields
// the frontend expects. Mirrors the contract documented in CLAUDE.md
// ("WebSocket Broadcasting — Architecture & Rules").
func (j *DeployApplicationJob) broadcast(event string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["team_id"] = j.Payload.TeamID
	data["server_id"] = j.Payload.ServerID
	if _, ok := data["application_id"]; !ok {
		data["application_id"] = j.Payload.ApplicationID
	}
	j.Deps.BroadcastToTeam(j.Payload.TeamID, event, data)
}

// hydrateSourceConfig copies the source-type-specific fields from the
// application's stored config into the script-template config. Keeping
// this isolated means the script template can stay a pure-data struct.
func hydrateSourceConfig(cfg *tasks.DeployConfig, app *models.Application) {
	src := map[string]any(app.SourceConfig)
	build := map[string]any(app.BuildConfig)

	switch app.SourceType {
	case dockertypes.SourceTypeImage:
		if v, ok := src["image"].(string); ok {
			cfg.Image = v
		}

	case dockertypes.SourceTypeGit:
		if v, ok := src["repo"].(string); ok {
			cfg.GitRepo = v
		}
		if v, ok := src["branch"].(string); ok {
			cfg.GitBranch = v
		}
		if app.BuildType != nil {
			cfg.BuildType = *app.BuildType
		} else {
			cfg.BuildType = dockertypes.BuildTypeNixpacks
		}
		if v, ok := build["dockerfile_path"].(string); ok {
			cfg.DockerfilePath = v
		}

	case dockertypes.SourceTypeDockerfile:
		if v, ok := src["contents"].(string); ok {
			cfg.DockerfileContents = v
		}
	}
}

// parseDeployMarkers walks the SSH-task output for our `::LAUNCH::key::value`
// markers and extracts container_id + image_ref. Both are optional —
// missing values just don't get persisted, no error.
//
// Multiple matches for the same key keep the last occurrence (the script
// emits the marker once at the end so this is robust to repeated runs).
func parseDeployMarkers(output string) (containerID, imageRef string) {
	for _, line := range strings.Split(output, "\n") {
		if !strings.Contains(line, "::LAUNCH::") {
			continue
		}
		if m := containerIDRe.FindStringSubmatch(line); len(m) == 2 {
			containerID = strings.TrimSpace(m[1])
		}
		if m := imageRefRe.FindStringSubmatch(line); len(m) == 2 {
			imageRef = strings.TrimSpace(m[1])
		}
	}
	return containerID, imageRef
}

var (
	containerIDRe = regexp.MustCompile(`::LAUNCH::container_id::([^\s]+)`)
	imageRefRe    = regexp.MustCompile(`::LAUNCH::image_ref::([^\s]+)`)
)

// summarise returns a short single-line summary for the WS payload — the
// full error stays on the deployment row.
func summarise(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "\n"); idx > 0 && idx < 200 {
		return s[:idx]
	}
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// ghcrBearerMaxAge is how long after the workflow minted a GHCR pull
// bearer we still consider it usable. GHCR docs say bearers live ~1h;
// we use a 50-minute cap to give the deploy a few minutes' headroom
// between this check and the actual `docker pull` on the remote host.
const ghcrBearerMaxAge = 50 * time.Minute

// ghcrBearerExpiredSoon reports whether the workflow-stamped GHCR pull
// bearer is close enough to its TTL that we shouldn't hand it to
// docker pull. Returns (humanReadableReason, true) when the bearer is
// too old; ("", false) when it's fresh OR when no workflow-stamped
// bearer accompanied this deploy (install-token fallback path, or
// non-GHA deploy).
//
// Package-level (not a method) so the compose job + tests can call it
// without pulling in DeployApplicationJob.
func ghcrBearerExpiredSoon(mintedAtUnix string, now time.Time) (string, bool) {
	stamp := strings.TrimSpace(mintedAtUnix)
	if stamp == "" {
		return "", false
	}
	mintedUnix, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || mintedUnix == 0 {
		return "", false
	}
	mintedAt := time.Unix(mintedUnix, 0).UTC()
	age := now.Sub(mintedAt)
	if age < 0 {
		// Stamp is in the future — almost certainly clock drift
		// between the GHA runner and our host; tolerate small skew
		// silently. (Anything beyond a couple of minutes here is
		// pathological enough we don't want to silently proceed.)
		if age < -5*time.Minute {
			return fmt.Sprintf("token minted in the future (%v ahead)", -age), true
		}
		return "", false
	}
	if age > ghcrBearerMaxAge {
		return fmt.Sprintf("token age %v exceeds max %v", age.Round(time.Second), ghcrBearerMaxAge), true
	}
	return "", false
}

// markDeploymentFailed flips the deployment row to status=failed +
// the application row to status=failed + broadcasts the failure
// event. Used by the pre-flight bearer-age guard so we surface a
// clean, non-retriable failure to the UI rather than letting docker
// pull eventually error with an opaque 401.
func (j *DeployApplicationJob) markDeploymentFailed(ctx context.Context, errMsg string) {
	ctx, cancel := failurePersistContext(ctx)
	defer cancel()
	finishedAt := time.Now().UTC()
	if j.deployment != nil {
		if err := j.Deps.Repos.Deployment().UpdateFields(ctx, j.deployment.ID, map[string]any{
			"status":      dockertypes.DeploymentStatusFailed,
			"finished_at": finishedAt,
			"error":       errMsg,
		}); err != nil {
			j.Deps.Logger.Error().Err(err).Str("deployment_id", j.deployment.ID).Msg("failed to persist bearer failure state")
		}
	}
	if err := j.Deps.Repos.Application().UpdateFields(ctx, j.app.ID, map[string]any{
		"status": dockertypes.ApplicationStatusFailed,
	}); err != nil {
		j.Deps.Logger.Error().Err(err).Str("application_id", j.app.ID).Msg("failed to persist bearer application failure state")
	}
	failedPayload := map[string]any{
		"application_id": j.app.ID,
		"status":         "failed",
		"error":          errMsg,
	}
	if j.deployment != nil {
		failedPayload["deployment_id"] = j.deployment.ID
	}
	j.broadcast("docker.application.failed", failedPayload)
}

// applyDeployApplicationOverrides flips the deploy config to the
// image-source path when the webhook handler supplied an override
// image + creds. Idempotent + a no-op when OverrideImage is empty —
// the existing non-GHA flow runs unchanged.
//
// Extracted as a pure function (no DB, no SSH) so the GHA override
// branch can be unit-tested without standing up the full job. The
// caller is the deploy job's Handle; tests exercise it directly with
// a synthetic config + payload.
//
// Mutation contract:
//   - OverrideImage == "" → returns without touching cfg
//   - OverrideImage set   → SourceType flipped to image, Image set,
//     each Registry* field that's non-empty in the payload overwrites
//     the corresponding cfg field (empty in payload = keep cfg as-is)
func applyDeployApplicationOverrides(cfg *tasks.DeployConfig, payload DeployApplicationPayload) {
	if payload.OverrideImage == "" {
		return
	}
	cfg.SourceType = dockertypes.SourceTypeImage
	cfg.Image = payload.OverrideImage
	if payload.OverrideRegistryURL != "" {
		cfg.RegistryURL = payload.OverrideRegistryURL
	}
	if payload.OverrideRegistryUsername != "" {
		cfg.RegistryUsername = payload.OverrideRegistryUsername
	}
	if payload.OverrideRegistryPassword != "" {
		cfg.RegistryPassword = payload.OverrideRegistryPassword
	}
}

// NewDeployApplicationTask packages the asynq task for enqueueing from
// the service layer.
func NewDeployApplicationTask(
	applicationID, deploymentID, serverID, teamID string, snapshot ...*access.Snapshot,
) (*asynq.Task, error) {
	return pkgjobs.TaskWithID(TypeDeployApplication, DeployApplicationPayload{
		GitAccess:     firstSnapshot(snapshot),
		Dependencies:  dependencySnapshots(snapshot),
		ApplicationID: applicationID,
		DeploymentID:  deploymentID,
		ServerID:      serverID,
		TeamID:        teamID,
	}, pkgjobs.Dedup("docker-deploy-app", deploymentID), asynq.Timeout(deployJobTimeout))
}

// NewRecreateApplicationTask enqueues a "reload": recreate the
// container from the image already on the host with the current env +
// config, skipping clone/build/pull. This backs the Restart action,
// which is a lightweight, toast-only operation — it runs WITHOUT a
// Deployment history row (no deployment_id), so the job skips every
// deployment-row write and just broadcasts the running/errored status.
// Dedup is keyed on the application ID (not a deployment ID, which is
// empty here) so two restarts of the same app collapse while restarts
// of different apps never collide.
func NewRecreateApplicationTask(
	applicationID, serverID, teamID string,
) (*asynq.Task, error) {
	return pkgjobs.TaskWithID(TypeDeployApplication, DeployApplicationPayload{
		ApplicationID: applicationID,
		ServerID:      serverID,
		TeamID:        teamID,
		Recreate:      true,
	}, pkgjobs.Dedup("docker-recreate-app", applicationID), asynq.Timeout(deployJobTimeout))
}

// NewDeployApplicationTaskFromGHA mirrors NewDeployApplicationTask but
// carries the image + registry credentials the GHA workflow built and
// the webhook handler resolved. Used exclusively from the GHA webhook
// path; everywhere else continues to call NewDeployApplicationTask.
//
// Dedup key still keys off deployment_id, so two webhook retries for
// the same run_id (which reuse the existing deployment row) reuse the
// same dedup slot and asynq drops the duplicate enqueue.
func NewDeployApplicationTaskFromGHA(
	applicationID, deploymentID, serverID, teamID string,
	image, registryURL, registryUsername, registryPassword string,
	mintedAtUnix string,
) (*asynq.Task, error) {
	return nil, fmt.Errorf("raw registry credentials cannot be queued; use a protected registry reference")
}

func NewProtectedApplicationDeployTask(payload DeployApplicationPayload) (*asynq.Task, error) {
	if payload.RegistryCredentialReference == "" || payload.GitAccess == nil || payload.OverrideRegistryPassword != "" {
		return nil, fmt.Errorf("protected registry reference and repository authorization required")
	}
	return pkgjobs.TaskWithID(TypeDeployApplication, payload, pkgjobs.Dedup("docker-deploy-app", payload.DeploymentID), asynq.Timeout(deployJobTimeout))
}

// MarshalJSON prevents callers from accidentally putting a raw registry token
// into the queue, even if they bypass the protected task constructor.
func (p DeployApplicationPayload) MarshalJSON() ([]byte, error) {
	if p.OverrideRegistryPassword != "" && p.OverrideRegistryPassword != "[REDACTED]" {
		return nil, fmt.Errorf("registry credentials require a protected reference")
	}
	type payloadJSON DeployApplicationPayload
	return json.Marshal(payloadJSON(p))
}
