// Package types holds enum-like typed constants for the docker module.
// Mirrors the per-module convention used by server, site, etc.
package types

import (
	"strconv"
	"strings"
)

// ApplicationStatus is the lifecycle status of a docker application.
type ApplicationStatus string

const (
	ApplicationStatusIdle     ApplicationStatus = "idle"
	ApplicationStatusBuilding ApplicationStatus = "building"
	ApplicationStatusRunning  ApplicationStatus = "running"
	ApplicationStatusStopped  ApplicationStatus = "stopped"
	ApplicationStatusFailed   ApplicationStatus = "failed"
	// ApplicationStatusDeleting marks the in-flight window between
	// "user clicked Delete" and "container is actually gone". The row
	// stays visible during this period so the UI can show a spinner
	// and the operator knows the delete is real but not done. On the
	// success path the row is then soft-deleted and the
	// docker.application.deleted event removes it from the listing.
	// On failure (docker stop / rm errors, SSH dies, asynq retries
	// exhaust) the status reverts to whatever it was before the
	// delete so the row stays usable.
	ApplicationStatusDeleting ApplicationStatus = "deleting"
)

func (s ApplicationStatus) String() string { return string(s) }

// SourceType identifies where the application's image comes from.
type SourceType string

const (
	SourceTypeGit        SourceType = "git"
	SourceTypeImage      SourceType = "image"
	SourceTypeDockerfile SourceType = "dockerfile"
)

func (s SourceType) String() string { return string(s) }

// BuildType identifies the build pipeline applied to the source.
type BuildType string

const (
	BuildTypeNixpacks       BuildType = "nixpacks"
	BuildTypeDockerfile     BuildType = "dockerfile"
	BuildTypeHerokuBuildpck BuildType = "heroku-buildpack"
)

func (b BuildType) String() string { return string(b) }

// DatabaseEngine names the supported managed-database engines.
type DatabaseEngine string

const (
	DatabaseEnginePostgres DatabaseEngine = "postgres"
	DatabaseEngineMySQL    DatabaseEngine = "mysql"
	DatabaseEngineMariaDB  DatabaseEngine = "mariadb"
	DatabaseEngineRedis    DatabaseEngine = "redis"
	DatabaseEngineMongo    DatabaseEngine = "mongo"
)

func (e DatabaseEngine) String() string { return string(e) }

// postgresVersionedLayoutMajor is the first PostgreSQL major whose
// official image keeps its data under /var/lib/postgresql/<major>/docker
// and declares the volume at /var/lib/postgresql. Mounting the old
// /var/lib/postgresql/data path on these images makes the entrypoint
// refuse to start.
const postgresVersionedLayoutMajor = 18

// DatabaseDataPath returns the in-container directory where the engine
// keeps its on-disk state for the given engine version. The run-database
// script bind-mounts the named volume here, so this is the single source
// of truth for the run job and the API response. Unknown engines return
// an empty string, which the run script treats as "no volume".
func DatabaseDataPath(engine DatabaseEngine, version string) string {
	switch engine {
	case DatabaseEnginePostgres:
		if databaseMajorVersion(version) >= postgresVersionedLayoutMajor {
			return "/var/lib/postgresql"
		}
		return "/var/lib/postgresql/data"
	case DatabaseEngineMySQL, DatabaseEngineMariaDB:
		return "/var/lib/mysql"
	case DatabaseEngineRedis:
		return "/data"
	case DatabaseEngineMongo:
		return "/data/db"
	default:
		return ""
	}
}

// databaseMajorVersion parses the leading integer of a version string
// ("18" → 18, "8.2" → 8). An unparseable version returns 0 so callers
// fall back to the pre-existing layout.
func databaseMajorVersion(version string) int {
	major, _, _ := strings.Cut(strings.TrimSpace(version), ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0
	}
	return n
}

// DeploymentStatus is the lifecycle status of a single deploy attempt.
type DeploymentStatus string

const (
	DeploymentStatusPending   DeploymentStatus = "pending"
	DeploymentStatusBuilding  DeploymentStatus = "building"
	DeploymentStatusDeploying DeploymentStatus = "deploying"
	DeploymentStatusSuccess   DeploymentStatus = "success"
	DeploymentStatusFailed    DeploymentStatus = "failed"
	DeploymentStatusCancelled DeploymentStatus = "cancelled"
)

func (s DeploymentStatus) String() string { return string(s) }

// BuildLocation chooses where the customer's source gets turned into a
// runnable docker image. "server" is today's behaviour — the worker
// SSHes onto the target host, clones, and runs docker build there.
// "github_actions" hands the build to a GitHub Actions workflow that
// Launch commits + manages; the workflow pushes to GHCR and calls
// back to a webhook on success.
type BuildLocation string

const (
	BuildLocationServer        BuildLocation = "server"
	BuildLocationGitHubActions BuildLocation = "github_actions"
)

func (b BuildLocation) String() string { return string(b) }

// IsValid is convenience for handler validation when the frontend
// sends a raw string. Anything other than the two declared values is
// rejected — we never want a typo silently dropping a workload into
// an unknown build mode.
func (b BuildLocation) IsValid() bool {
	switch b {
	case BuildLocationServer, BuildLocationGitHubActions:
		return true
	}
	return false
}

// GHAInstallStatus is the bootstrap pipeline's terminal outcome for a
// GHA-enabled workload. It lives in source_config["gha_install_status"]
// (no schema change required) and is surfaced on the API response so
// the UI can render a status-aware banner that survives reloads.
//
// "" / missing = never bootstrapped (still in "Setting up" state) or
// the workload is build_location=server — no banner.
//
// "ok" — bootstrap succeeded; clear any previous failure state.
//
// "permissions_missing" — GitHub returned 403 "Resource not accessible
// by integration" because the App lacks one of: Contents R/W, Actions
// Write, Secrets R/W, Variables R/W. Detected at any step of the
// bootstrap. Frontend banner explains which permissions to grant.
//
// "installation_gone" — GitHub returned 404 on the installation token
// request. The App was uninstalled from the customer's account; they
// need to reinstall before any further deploys can run.
type GHAInstallStatus string

const (
	GHAInstallStatusOK                 GHAInstallStatus = "ok"
	GHAInstallStatusPermissionsMissing GHAInstallStatus = "permissions_missing"
	GHAInstallStatusInstallationGone   GHAInstallStatus = "installation_gone"
)

func (s GHAInstallStatus) String() string { return string(s) }

// IsValid mirrors BuildLocation.IsValid — a guard for any future code
// path that reads the value back from source_config and wants to
// branch on it. Empty is also accepted because that's the canonical
// "not set yet" representation.
func (s GHAInstallStatus) IsValid() bool {
	switch s {
	case "", GHAInstallStatusOK, GHAInstallStatusPermissionsMissing, GHAInstallStatusInstallationGone:
		return true
	}
	return false
}

// DeploymentTriggerSource tags how a deployment was initiated.
// Pre-existing rows are implicitly "manual"; the column default in
// migration 0050_05_28_000004 fills that in for the backfill.
type DeploymentTriggerSource string

const (
	DeploymentTriggerManual        DeploymentTriggerSource = "manual"
	DeploymentTriggerAuto          DeploymentTriggerSource = "auto"
	DeploymentTriggerGitHubActions DeploymentTriggerSource = "github_actions"
)

func (t DeploymentTriggerSource) String() string { return string(t) }
