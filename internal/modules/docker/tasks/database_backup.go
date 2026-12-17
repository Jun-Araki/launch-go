package tasks

import (
	"fmt"
	"strings"
	"time"

	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// BackupRunConfig is the input for the run-backup script. ContainerName
// is the running database container we dump from; engine drives which
// CLI we exec inside it. S3 fields configure the upload target.
type BackupRunConfig struct {
	RunID         string
	ContainerName string
	Engine        dockertypes.DatabaseEngine
	Username      string
	Password      string
	Database      string

	// S3 destination. Endpoint is optional — present for non-AWS S3
	// providers (Backblaze B2, MinIO, Tigris, etc.).
	Endpoint   string
	Region     string
	Bucket     string
	PathPrefix string
	AccessKey  string
	SecretKey  string
	// ForcePathStyle selects path-style addressing
	// (https://endpoint/bucket/key) instead of virtual-host
	// (https://bucket.endpoint/key). Required by most non-AWS S3
	// providers (Contabo, MinIO, Wasabi) whose endpoints have no
	// wildcard DNS for per-bucket hostnames.
	ForcePathStyle bool

	// EncryptionPublicKey is an age X25519 recipient ("age1…"). When set,
	// the compressed dump is encrypted on the server before it is uploaded
	// and the object key gains a ".age" suffix. Only the public half is
	// ever present here, so the platform cannot decrypt what it uploads.
	// Empty keeps the unencrypted behaviour.
	EncryptionPublicKey string
}

// backupEncryptTimeoutSeconds bounds the age step of an encrypted backup.
// Encryption is local and CPU-bound, so it needs far less than the task's
// 60 minutes; the rest of that budget stays with the dump and the upload.
const backupEncryptTimeoutSeconds = 900

// RunBackupScript renders the bash that dumps the database inside the
// running container, streams the dump to a local temp file, and uploads
// it to S3 via the aws CLI. AWS CLI is assumed to be installed on the
// docker server — we check at the top of the script and exit early
// with a friendly message if not.
//
// The script emits these LAUNCH markers:
//   - object_key  — the final S3 object key (path inside the bucket)
//   - size_bytes  — the dump file size on disk after compression
//
// On any failure exits non-zero so the calling job marks the run as
// failed; the marker for the size doesn't fire and the row records the
// error.
func RunBackupScript(cfg BackupRunConfig) string {
	dumpCmd, dumpExt := backupDumpCommand(cfg)

	objectKey := composeObjectKey(cfg)

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")

	fmt.Fprintf(&b, "RUN_ID=%q\n", cfg.RunID)
	fmt.Fprintf(&b, "CONTAINER=%q\n", cfg.ContainerName)
	fmt.Fprintf(&b, "OBJECT_KEY=%q\n", objectKey)
	fmt.Fprintf(&b, "TMP_DIR=/var/lib/launch/backups/${RUN_ID}\n")
	fmt.Fprintf(&b, "TMP_FILE=${TMP_DIR}/dump.%s.gz\n\n", dumpExt)

	// Without an encryption key the script is exactly what it was before
	// encryption existed. uploadFile names the shell variable holding the
	// file that gets measured and uploaded.
	encrypt := cfg.EncryptionPublicKey != ""
	uploadFile := "${TMP_FILE}"
	sizeNote := "gzip-compressed"
	if encrypt {
		uploadFile = "${ENCRYPTED_FILE}"
		sizeNote = "gzip-compressed, age-encrypted"
	}

	// launch-agent sanity check up-front. Avoids dumping a multi-GB file
	// just to discover the upload tool isn't installed. The agent is
	// installed by the platform during provisioning, so this should
	// always be present — the guard catches a half-provisioned host.
	b.WriteString(`if ! command -v launch-agent >/dev/null 2>&1; then
  echo "launch-agent not installed on this server — backups require the Launch agent" >&2
  exit 1
fi
`)
	// Same reasoning for age: fail before the dump, not after it. The
	// script does not install it, because a backup run should not change
	// what is installed on the host.
	if encrypt {
		b.WriteString(`if ! command -v age >/dev/null 2>&1; then
  echo "age is not installed on this server — install it (for example: apt-get install -y age) or remove the encryption key from the backup settings" >&2
  exit 1
fi
`)
	}
	b.WriteString(`
mkdir -p "${TMP_DIR}"
trap 'rm -rf "${TMP_DIR}"' EXIT
`)
	// Human-readable progress lines (the ::LAUNCH:: markers drive the
	// step pill but are stripped from the log console). These + the
	// dump's --verbose stderr give the run a real, readable transcript.
	fmt.Fprintf(&b, "echo \"==> Backing up %s database %q from container %q\"\n",
		cfg.Engine, cfg.Database, cfg.ContainerName)
	b.WriteString("echo \"==> [1/3] Dumping database (verbose)...\"\n")
	b.WriteString("echo \"::LAUNCH::backup_step::dumping\"\n")
	fmt.Fprintf(&b, "%s | gzip > \"${TMP_FILE}\"\n", dumpCmd)
	b.WriteString(`
# Sanity-check the dump before uploading. With set -o pipefail a failing
# dumpCmd already exits the script — these guards catch the edge cases
# where the pipeline returns 0 but the artifact is empty or truncated
# (e.g. an OOM-killed mongodump that exits cleanly before the SIGKILL
# arrives, or a future refactor that drops pipefail).
if [ ! -s "${TMP_FILE}" ]; then
  echo "dump produced an empty archive — refusing to upload" >&2
  exit 1
fi
if ! gzip -t "${TMP_FILE}" 2>/dev/null; then
  echo "dump archive failed gzip integrity check — refusing to upload" >&2
  exit 1
fi
`)
	// Encrypt after the gzip integrity check, so a broken dump is caught
	// while it can still be inspected. The plaintext archive is removed as
	// soon as the encrypted copy exists; the EXIT trap covers a failure in
	// between.
	if encrypt {
		b.WriteString("\necho \"==> Encrypting the archive with age...\"\n")
		b.WriteString("ENCRYPTED_FILE=\"${TMP_FILE}" + dockertypes.EncryptedBackupSuffix + "\"\n")
		// age gets its own wall-clock limit on top of the task's: a hung
		// encryption should fail with a message that names it, not run
		// until the whole task is killed.
		//
		// --foreground matters: without it timeout moves itself and age
		// into a new process group, and the signal that ends the task on
		// its own limit (sent to the task's group) no longer reaches age,
		// which then keeps running after the task is reported as timed out.
		fmt.Fprintf(&b,
			"if ! timeout --foreground %ds age --encrypt --recipient %s --output \"${ENCRYPTED_FILE}\" \"${TMP_FILE}\"; then\n",
			backupEncryptTimeoutSeconds, shellEscapeArg(cfg.EncryptionPublicKey))
		fmt.Fprintf(&b,
			"  echo \"encryption failed or did not finish within %d seconds — nothing was uploaded\" >&2\n",
			backupEncryptTimeoutSeconds)
		b.WriteString(`  exit 1
fi
rm -f "${TMP_FILE}"
if [ ! -s "${ENCRYPTED_FILE}" ]; then
  echo "encryption produced an empty file — refusing to upload" >&2
  exit 1
fi
`)
	}
	fmt.Fprintf(&b, "\nSIZE=$(wc -c <\"%s\" | tr -d ' ')\n", uploadFile)
	b.WriteString("echo \"::LAUNCH::size_bytes::${SIZE}\"\n")
	fmt.Fprintf(&b, "echo \"==> Dump complete — ${SIZE} bytes (%s)\"\n", sizeNote)
	fmt.Fprintf(&b, "echo \"==> [2/3] Uploading to s3://%s/${OBJECT_KEY}...\"\n", cfg.Bucket)
	b.WriteString("echo \"::LAUNCH::backup_step::uploading\"\n")
	// Creds come from env vars to keep them off the commandline (ps
	// would expose --access-key flags); launch-agent reads them from
	// AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY. Bucket/region/endpoint
	// are non-secret and travel as flags.
	fmt.Fprintf(&b, "export AWS_ACCESS_KEY_ID=%s\n", shellEscapeArg(cfg.AccessKey))
	fmt.Fprintf(&b, "export AWS_SECRET_ACCESS_KEY=%s\n", shellEscapeArg(cfg.SecretKey))
	fmt.Fprintf(&b, "launch-agent upload --file \"%s\" --key \"${OBJECT_KEY}\"%s\n",
		uploadFile, launchAgentS3Flags(cfg.Bucket, cfg.Region, cfg.Endpoint, cfg.ForcePathStyle))
	b.WriteString(`
echo "==> [3/3] Upload complete"
echo "::LAUNCH::object_key::${OBJECT_KEY}"
echo "::LAUNCH::backup_step::done"
echo "==> Backup finished successfully"
`)
	return b.String()
}

// backupDumpCommand returns the engine-specific dump command plus the
// file extension we tag the resulting archive with. Each command is
// run via `docker exec` so passwords never traverse the host's PATH.
//
// Returns the raw command + the bare extension (no leading dot).
func backupDumpCommand(cfg BackupRunConfig) (string, string) {
	switch cfg.Engine {
	case dockertypes.DatabaseEnginePostgres:
		// PGPASSWORD is set inline on the docker exec invocation so it
		// never lands in the container's stored env (pg_dump only needs
		// it for the duration of this command).
		// --verbose makes pg_dump log per-object progress to stderr,
		// which surfaces in the run's live log console (stdout carries
		// the SQL into the gzip pipe; stderr flows to the task output).
		return fmt.Sprintf(
			`docker exec -e PGPASSWORD=%s %s pg_dump --verbose -U %s %s`,
			shellEscapeArg(cfg.Password),
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Database),
		), "sql"

	case dockertypes.DatabaseEngineMySQL, dockertypes.DatabaseEngineMariaDB:
		// --password=<value> isn't great from a ps-snoop perspective
		// but mysql-client demands it; the long-form --password=...
		// is at least scrubbed in newer mysql versions.
		return fmt.Sprintf(
			`docker exec %s mysqldump --verbose -u %s --password=%s %s`,
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Password),
			shellEscapeArg(cfg.Database),
		), "sql"

	case dockertypes.DatabaseEngineMongo:
		// `mongodump --archive` writes a single binary stream to
		// stdout, perfect for piping to gzip.
		//
		// `--db <name>` (when set) limits the dump to one database
		// instead of all of them. Without it, mongodump exports every
		// database the connected user can see — fine for the implicit
		// "back up the instance" intent but wrong when the user has
		// explicitly set a database_name override. Empty value is
		// excluded so the un-overridden case keeps today's full-
		// instance behaviour.
		dbFlag := ""
		if cfg.Database != "" {
			dbFlag = " --db=" + shellEscapeArg(cfg.Database)
		}
		return fmt.Sprintf(
			`docker exec %s mongodump --username=%s --password=%s --authenticationDatabase=admin%s --verbose --archive`,
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Password),
			dbFlag,
		), "bson"

	case dockertypes.DatabaseEngineRedis:
		// Redis has no logical "database name" concept the way SQL
		// engines do — its DBs are numeric indices (0–15) selected
		// via SELECT, and `SAVE` writes one RDB covering every
		// numeric slot at once. The DatabaseName override is
		// therefore meaningless here; we always dump /data/dump.rdb
		// for the whole instance. UI help text flags this caveat.
		//
		// Authentication via --pass is required when the database
		// was created with requirepass (our default).
		return fmt.Sprintf(
			`docker exec %s sh -c 'redis-cli --pass %s SAVE >/dev/null && cat /data/dump.rdb'`,
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Password),
		), "rdb"

	default:
		// Should be unreachable — the service validates engine.
		return fmt.Sprintf(`echo "unsupported engine %s" >&2; exit 1`, cfg.Engine), "bin"
	}
}

// composeObjectKey builds the S3 object key for a single run. Format:
//
//	[<path_prefix>/]<database>/<yyyy-mm-dd>/<runID>.<ext>.gz[.age]
//
// Keeping per-day folders makes browsing the bucket sane after a few
// months of automated backups. The ".age" suffix marks an encrypted
// object; restore refuses those (see dockertypes.IsEncryptedBackupObject).
func composeObjectKey(cfg BackupRunConfig) string {
	_, ext := backupDumpCommand(cfg)
	now := time.Now().UTC().Format("2006-01-02")
	parts := []string{}
	if cfg.PathPrefix != "" {
		parts = append(parts, strings.Trim(cfg.PathPrefix, "/"))
	}
	name := cfg.RunID + "." + ext + ".gz"
	if cfg.EncryptionPublicKey != "" {
		name += dockertypes.EncryptedBackupSuffix
	}
	parts = append(parts, cfg.Database, now, name)
	return strings.Join(parts, "/")
}

// RunBackup is the taskrunner.Task wrapper.
func RunBackup(cfg BackupRunConfig) taskrunner.Task {
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Backup Database"),
		taskrunner.WithScript(RunBackupScript(cfg)),
		taskrunner.WithTimeoutSeconds(3600),
	)
}

// PruneBackupObjectsConfig describes the bucket + objects to delete
// after a retention sweep. ObjectKeys is the list of S3 keys whose
// run rows we're about to purge in the DB; deleting them in the same
// SSH round-trip keeps the bucket aligned with the audit history.
type PruneBackupObjectsConfig struct {
	ObjectKeys []string

	// S3 endpoint to talk to. Matches BackupRunConfig — same provider,
	// just inverted operation.
	Endpoint  string
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	// ForcePathStyle — see BackupRunConfig.ForcePathStyle.
	ForcePathStyle bool
}

// PruneBackupObjectsScript renders a bash script that removes one or
// more S3 objects via `aws s3 rm`. Errors on individual keys do NOT
// abort the script (a missing object is a benign no-op) so a single
// bad key can't block the rest of the sweep. Emits per-key markers so
// the caller can audit what actually happened.
//
// Empty ObjectKeys returns an empty string — the caller is expected
// to short-circuit (no SSH call at all).
func PruneBackupObjectsScript(cfg PruneBackupObjectsConfig) string {
	if len(cfg.ObjectKeys) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	// NOTE: no `set -e` — we want the loop to continue past individual
	// failures. We still want -u and -o pipefail for catch-all sanity.
	b.WriteString("set -uo pipefail\n\n")

	b.WriteString(`if ! command -v launch-agent >/dev/null 2>&1; then
  echo "launch-agent not installed on this server — backups require the Launch agent" >&2
  exit 1
fi

FAILED=0
`)

	fmt.Fprintf(&b, "export AWS_ACCESS_KEY_ID=%s\n", shellEscapeArg(cfg.AccessKey))
	fmt.Fprintf(&b, "export AWS_SECRET_ACCESS_KEY=%s\n", shellEscapeArg(cfg.SecretKey))
	s3Flags := launchAgentS3Flags(cfg.Bucket, cfg.Region, cfg.Endpoint, cfg.ForcePathStyle)

	for _, key := range cfg.ObjectKeys {
		// Per-key marker + per-key failure handling — one missing object
		// shouldn't stop the loop, but we count failures so the script's
		// exit code reflects whether anything actually broke. Caller
		// surfaces FAILED=N via the recorded job status. `launch-agent
		// delete` is idempotent (a missing key is a no-op), so only a
		// real error increments FAILED.
		fmt.Fprintf(&b,
			"echo \"::LAUNCH::prune_key::%s\"\n"+
				"if ! launch-agent delete --key %s%s; then echo \"::LAUNCH::prune_failed::%s\"; FAILED=$((FAILED+1)); fi\n",
			key, shellEscapeArg(key), s3Flags, key,
		)
	}

	// Exit non-zero if anything failed so the caller's run status
	// reflects reality. Clamped to 1 because shell exit codes wrap
	// at 8 bits — a large FAILED would collide with conventional
	// codes (e.g. 130 = SIGINT).
	b.WriteString(`
echo "::LAUNCH::prune_failures::${FAILED}"
echo "::LAUNCH::prune_step::done"
if [ "${FAILED}" -gt 0 ]; then exit 1; fi
`)
	return b.String()
}

// PruneBackupObjects is the taskrunner.Task wrapper for the prune script.
// Shorter timeout than RunBackup because each `aws s3 rm` is a single
// API call — even 100 keys finish well under a minute.
func PruneBackupObjects(cfg PruneBackupObjectsConfig) taskrunner.Task {
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Prune Old Backup Objects"),
		taskrunner.WithScript(PruneBackupObjectsScript(cfg)),
		taskrunner.WithTimeoutSeconds(600),
	)
}

// RestoreBackupConfig is the input for the restore script. The S3 key
// identifies which past snapshot to fetch; the rest is the same
// authentication info as BackupRunConfig.
type RestoreBackupConfig struct {
	RunID         string
	ContainerName string
	Engine        dockertypes.DatabaseEngine
	Username      string
	Password      string
	Database      string

	Endpoint  string
	Region    string
	Bucket    string
	ObjectKey string
	AccessKey string
	SecretKey string
	// ForcePathStyle — see BackupRunConfig.ForcePathStyle.
	ForcePathStyle bool
}

func RestoreBackupScript(cfg RestoreBackupConfig) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\nset -euo pipefail\numask 077\n\n")
	fmt.Fprintf(&b, "CONTAINER=%s\n", shellEscapeArg(cfg.ContainerName))
	fmt.Fprintf(&b, "OBJECT_KEY=%s\n", shellEscapeArg(cfg.ObjectKey))
	b.WriteString(`
if ! command -v launch-agent >/dev/null 2>&1; then
  echo "launch-agent not installed on this server — restores require the Launch agent" >&2
  exit 1
fi

mkdir -p /var/lib/launch/restore
TMP_DIR=$(mktemp -d /var/lib/launch/restore/restore.XXXXXX)
TMP_FILE="${TMP_DIR}/dump.gz"
TMP_UNZIP="${TMP_DIR}/dump"
RESTORE_STARTED=0
cleanup_engine() { :; }
cleanup_restore() {
  local status=$?
  trap - EXIT
  if [ "$status" -ne 0 ]; then
    echo "::LAUNCH::restore_step::failed" >&2
    if [ "$RESTORE_STARTED" -eq 1 ]; then
      echo "Restore failed after ingestion started. Inspect the target before retrying; nontransactional engines may contain partial changes." >&2
    else
      echo "Restore failed before database ingestion; the target was not changed by this operation." >&2
    fi
  fi
  cleanup_engine
  rm -rf -- "${TMP_DIR}"
  exit "$status"
}
trap cleanup_restore EXIT

echo "::LAUNCH::restore_step::downloading"
`)
	fmt.Fprintf(&b, "export AWS_ACCESS_KEY_ID=%s\n", shellEscapeArg(cfg.AccessKey))
	fmt.Fprintf(&b, "export AWS_SECRET_ACCESS_KEY=%s\n", shellEscapeArg(cfg.SecretKey))
	fmt.Fprintf(&b, "launch-agent download --key \"${OBJECT_KEY}\" --dest \"${TMP_FILE}\"%s\n",
		launchAgentS3Flags(cfg.Bucket, cfg.Region, cfg.Endpoint, cfg.ForcePathStyle))
	if cfg.Engine != dockertypes.DatabaseEnginePostgres && cfg.Engine != dockertypes.DatabaseEngineRedis {
		b.WriteString("echo \"::LAUNCH::restore_step::restoring\"\nRESTORE_STARTED=1\n")
		b.WriteString("gunzip -c \"${TMP_FILE}\" | " + restoreIngestCommand(cfg) + "\n")
		b.WriteString("echo \"::LAUNCH::restore_step::done\"\n")
		return b.String()
	}
	b.WriteString(`
echo "::LAUNCH::restore_step::validating"
if [ ! -f "${TMP_FILE}" ] || [ ! -r "${TMP_FILE}" ] || [ ! -s "${TMP_FILE}" ]; then
  echo "Backup archive is missing, unreadable, or empty." >&2
  exit 1
fi
if ! gunzip -c -- "${TMP_FILE}" > "${TMP_UNZIP}"; then
  echo "Backup archive could not be fully decompressed. Check archive integrity and available disk space." >&2
  exit 1
fi
if [ ! -s "${TMP_UNZIP}" ]; then
  echo "Backup contains no data; refusing to restore an empty snapshot." >&2
  exit 1
fi
`)
	if cfg.Engine == dockertypes.DatabaseEnginePostgres {
		b.WriteString(postgresRestorePreflight(cfg))
	} else {
		b.WriteString(`REDIS_IMAGE=$(docker inspect -f '{{.Image}}' "$CONTAINER")
if ! docker run --rm --pull=never --network none -i --user redis --entrypoint redis-check-rdb "$REDIS_IMAGE" /dev/stdin < "$TMP_UNZIP" >/dev/null 2>&1; then
  echo "Could not validate this snapshot with the target Redis image. Check the backup and Redis version." >&2
  exit 1
fi
`)
	}
	b.WriteString(`
echo "::LAUNCH::restore_step::restoring"
RESTORE_STARTED=1
`)
	if cfg.Engine == dockertypes.DatabaseEngineRedis {
		b.WriteString(`echo "stopping ${CONTAINER}…"
docker stop "${CONTAINER}" >/dev/null
echo "copying dump.rdb into ${CONTAINER}…"
docker cp "${TMP_UNZIP}" "${CONTAINER}:/data/dump.rdb"
echo "starting ${CONTAINER}…"
docker start "${CONTAINER}" >/dev/null
`)
		b.WriteString(redisReadinessCheck(cfg))
	} else {
		b.WriteString(restoreIngestCommand(cfg))
		b.WriteString(" < \"${TMP_UNZIP}\"\n")
	}
	b.WriteString("echo \"::LAUNCH::restore_step::done\"\n")
	return b.String()
}

// redisRestoreReadyTimeoutSeconds bounds how long the restore waits for
// Redis to load the copied snapshot. Large datasets take a while to load,
// so this is generous; the container-state check below fails fast when
// Redis exits instead.
const redisRestoreReadyTimeoutSeconds = 600

// redisReadinessCheck returns the script stanza that runs after the
// restored Redis container starts. `docker start` returns as soon as the
// process launches, so a snapshot Redis cannot read (for example one from
// a newer Redis) would otherwise be reported as a successful restore while
// the container crash-loops. The stanza polls PING until Redis answers
// PONG (it answers LOADING while it replays the file), fails fast when the
// container is no longer running, and fails with the container's recent
// logs on timeout.
func redisReadinessCheck(cfg RestoreBackupConfig) string {
	auth := ""
	if cfg.Password != "" {
		auth = "-e REDISCLI_AUTH=" + shellEscapeArg(cfg.Password) + " "
	}
	var b strings.Builder
	fmt.Fprintf(&b, "READY_TIMEOUT=%d\n", redisRestoreReadyTimeoutSeconds)
	b.WriteString(`echo "waiting for ${CONTAINER} to load the snapshot…"
READY=0
DEADLINE=$((SECONDS + READY_TIMEOUT))
while (( SECONDS < DEADLINE )); do
  STATE="$(timeout -k 2s 5s docker inspect -f '{{.State.Status}}' "${CONTAINER}" 2>/dev/null || true)"
  if [ "${STATE}" != "running" ]; then
    echo "${CONTAINER} is ${STATE:-missing} after the restore; Redis could not load the snapshot" >&2
    timeout -k 2s 5s docker logs --tail 50 "${CONTAINER}" >&2 || true
    exit 1
  fi
`)
	fmt.Fprintf(&b, "  PING_REPLY=\"$(timeout -k 2s 5s docker exec %s\"${CONTAINER}\" redis-cli PING 2>/dev/null || true)\"\n", auth)
	b.WriteString(`  if [ "${PING_REPLY}" = "PONG" ]; then
    READY=1
    break
  fi
  sleep 1
done
if [ "${READY}" != "1" ]; then
  echo "${CONTAINER} did not answer PING within ${READY_TIMEOUT}s after the restore" >&2
  timeout -k 2s 5s docker logs --tail 50 "${CONTAINER}" >&2 || true
  exit 1
fi
echo "${CONTAINER} is ready"
`)
	return b.String()
}

func restoreIngestCommand(cfg RestoreBackupConfig) string {
	switch cfg.Engine {
	case dockertypes.DatabaseEnginePostgres:
		return fmt.Sprintf(
			`docker exec -i -e PGPASSWORD=%s %s psql -v ON_ERROR_STOP=1 -X --single-transaction -U %s -d %s --file=-`,
			shellEscapeArg(cfg.Password),
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Database),
		)
	case dockertypes.DatabaseEngineMySQL, dockertypes.DatabaseEngineMariaDB:
		return fmt.Sprintf(
			`docker exec -i %s mysql -u %s --password=%s %s`,
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Password),
			shellEscapeArg(cfg.Database),
		)
	case dockertypes.DatabaseEngineMongo:
		// `--nsInclude=<db>.*` (when set) restricts the restore to a
		// single database — matches the `--db` filter on the backup
		// side. Without it the archive is replayed in full, which is
		// the right behaviour when the backup was a full-instance
		// dump (DatabaseName empty). `--drop` clears existing
		// collections inside the target scope before reload.
		nsFilter := ""
		if cfg.Database != "" {
			nsFilter = " --nsInclude=" + shellEscapeArg(cfg.Database+".*")
		}
		return fmt.Sprintf(
			`docker exec -i %s mongorestore --username=%s --password=%s --authenticationDatabase=admin%s --archive --drop`,
			shellEscapeArg(cfg.ContainerName),
			shellEscapeArg(cfg.Username),
			shellEscapeArg(cfg.Password),
			nsFilter,
		)
	default:
		return fmt.Sprintf(`echo "unsupported engine %s" >&2; exit 1`, cfg.Engine)
	}
}

// Restore is the taskrunner.Task wrapper for the restore script.
func Restore(cfg RestoreBackupConfig) taskrunner.Task {
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Restore Database"),
		taskrunner.WithScript(RestoreBackupScript(cfg)),
		taskrunner.WithTimeoutSeconds(3600),
	)
}
