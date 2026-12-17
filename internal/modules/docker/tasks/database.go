package tasks

import (
	"encoding/json"
	"fmt"
	"strings"
)

// DatabaseRunConfig is the input for the run-database SSH script.
// Pure data — keep the script renderer deterministic.
type DatabaseRunConfig struct {
	ContainerName string
	Image         string // full image ref including tag, e.g. "postgres:16"
	EnvVars       []string
	InternalPort  int
	ExternalPort  *int // when non-nil, the host:container port mapping
	// VolumeName + DataPath define the named bind that persists the
	// database's on-disk state across container recreates. When both are
	// set the script renders `-v "$VOLUME_NAME:$DATA_PATH"`.
	VolumeName string
	DataPath   string
	// WipeVolume = true makes the script `docker volume rm` the named
	// volume after stopping the container and before starting the new
	// one. That's the "Rebuild Database" Danger Zone action — wipes
	// data, container comes back fresh.
	WipeVolume bool
	// ExtraArgs are appended after the image name. Engine-specific
	// flags like `redis-server --requirepass <pw>` end up here.
	ExtraArgs []string
	// Redis is set only for a Redis database whose AOF setting has been
	// chosen explicitly. nil leaves the script without any persistence
	// handling.
	Redis *RedisRunOptions
}

// RedisRunOptions tells the run script how to move a Redis container
// between RDB-only and AOF persistence without losing data.
//
// Redis started with `--appendonly yes` loads the AOF and ignores
// dump.rdb, so the flag cannot simply be added to a database that only
// has a snapshot: it would come up empty. The script therefore switches
// AOF on inside the running container first, waits for the AOF to be
// written, and only then recreates the container with the flag.
type RedisRunOptions struct {
	// Password authenticates redis-cli inside the container.
	Password string
	// AppendOnly is the wanted state. The caller is responsible for
	// adding `--appendonly yes` to ExtraArgs when it is true.
	AppendOnly bool
	// AOFWaitSeconds, SaveWaitSeconds and VerifyWaitSeconds bound the
	// three waits in the script. Zero means the default.
	AOFWaitSeconds    int
	SaveWaitSeconds   int
	VerifyWaitSeconds int
}

const (
	// redisAOFWaitSeconds bounds how long the script waits for Redis to
	// finish writing the AOF after `CONFIG SET appendonly yes`.
	redisAOFWaitSeconds = 300
	// redisSaveWaitSeconds bounds the snapshot taken before AOF is
	// switched off, retries included.
	redisSaveWaitSeconds = 120
	// redisVerifyWaitSeconds bounds how long the script waits for the
	// new container to answer.
	redisVerifyWaitSeconds = 120
	// redisCLITimeoutSeconds bounds every other redis-cli call.
	redisCLITimeoutSeconds = 30
	// redisOldAOFDir is where the AOF files wait, inside the data
	// volume, until the Redis that runs without them has been checked.
	redisOldAOFDir = "launch-old-aof"
)

// RunDatabaseStoppingMarker is printed right before the script stops the
// old container. A run whose output does not contain it failed before
// it changed the container.
const RunDatabaseStoppingMarker = "::LAUNCH::db_step::stopping_old_container"

func orDefault(seconds, fallback int) int {
	if seconds > 0 {
		return seconds
	}
	return fallback
}

// redisReconcileScript renders the steps that run before the old
// container is stopped. Everything here is safe to repeat: a second run
// finds Redis already in the wanted state and does nothing.
//
// redis-cli exits 0 when Redis answers with an error, so the script
// never trusts its exit code: it compares the reply.
func redisReconcileScript(cfg DatabaseRunConfig) string {
	wanted := "no"
	if cfg.Redis.AppendOnly {
		wanted = "yes"
	}
	aofWait := orDefault(cfg.Redis.AOFWaitSeconds, redisAOFWaitSeconds)
	saveWait := orDefault(cfg.Redis.SaveWaitSeconds, redisSaveWaitSeconds)

	var b strings.Builder
	fmt.Fprintf(&b, "\nREDIS_APPENDONLY=%s\n", wanted)
	b.WriteString("REDIS_AOF_TURNED_OFF=0\n")
	b.WriteString("REDIS_KEYS_BEFORE=0\n")
	b.WriteString("REDIS_NOTE=\"\"\n")
	// REDISCLI_AUTH keeps the password out of the redis-cli arguments.
	fmt.Fprintf(&b, `redis_cli_within() {
  local limit="$1"
  shift
  timeout "${limit}" docker exec -e REDISCLI_AUTH=%s "${CONTAINER_NAME}" redis-cli "$@"
}
redis_cli() {
  redis_cli_within %d "$@"
}
`, shellEscapeArg(cfg.Redis.Password), redisCLITimeoutSeconds)
	// redis-cli follows an error reply with an empty line, so the reply
	// is the last line that is not empty.
	fmt.Fprintf(&b, `redis_reply() {
  redis_cli "$@" 2>&1 | tr -d '\r' | sed '/^$/d' | tail -n 1 || true
}
redis_has_aof() {
  timeout %d docker exec "${CONTAINER_NAME}" sh -c "[ -e '${DATA_PATH}/appendonlydir/appendonly.aof.manifest' ] || [ -e '${DATA_PATH}/appendonly.aof' ]"
}
# Keys that carry no expiry cannot vanish on their own, so they are the
# ones compared before and after the recreate.
redis_persistent_keys() {
  local info
  info=$(redis_cli INFO keyspace 2>/dev/null | tr -d '\r') || return 0
  awk -F'[=,]' '/^db[0-9]+:keys=/ { n += $2 - $4 } END { print n + 0 }' <<<"${info}"
}
`, redisCLITimeoutSeconds)
	b.WriteString(`
echo "::LAUNCH::db_step::checking_redis_persistence"
if docker ps --format '{{.Names}}' | grep -q "^${CONTAINER_NAME}$"; then
  CURRENT_AOF=$(redis_reply CONFIG GET appendonly)
  if [ "${CURRENT_AOF}" != "yes" ] && [ "${CURRENT_AOF}" != "no" ]; then
    # Redis did not answer. Going on is safe only when the container
    # already runs in the wanted mode, which its start arguments show.
    STARTED_WITH_AOF=no
    STARTED_ARGS=$(docker inspect --format '{{json .Args}}' "${CONTAINER_NAME}" 2>/dev/null || true)
    case "${STARTED_ARGS}" in
      *'"--appendonly","yes"'*) STARTED_WITH_AOF=yes ;;
    esac
    if [ "${STARTED_WITH_AOF}" != "${REDIS_APPENDONLY}" ]; then
      echo "Could not read the persistence mode of the running Redis, and it was not started in the wanted mode — the container was left as it is" >&2
      exit 1
    fi
  else
    REDIS_KEYS_BEFORE=$(redis_persistent_keys)
    REDIS_KEYS_BEFORE=${REDIS_KEYS_BEFORE:-0}
  fi
  if [ "${REDIS_APPENDONLY}" = "yes" ] && [ "${CURRENT_AOF}" = "no" ]; then
    echo '** Turn AOF on in the running Redis **'
    AOF_SET_REPLY=$(redis_reply CONFIG SET appendonly yes)
    if [ "${AOF_SET_REPLY}" != "OK" ]; then
      echo "Redis refused to turn AOF on (${AOF_SET_REPLY}) — the container was left as it is" >&2
      exit 1
    fi
    AOF_READY=0
`)
	fmt.Fprintf(&b, "    AOF_DEADLINE=$((SECONDS + %d))\n", aofWait)
	b.WriteString(`    while [ "${SECONDS}" -lt "${AOF_DEADLINE}" ]; do
      AOF_INFO=$(redis_cli INFO persistence 2>/dev/null | tr -d '\r' || true)
      if grep -q '^aof_enabled:1$' <<<"${AOF_INFO}" \
        && grep -q '^aof_rewrite_in_progress:0$' <<<"${AOF_INFO}" \
        && grep -q '^aof_rewrite_scheduled:0$' <<<"${AOF_INFO}" \
        && grep -q '^aof_last_bgrewrite_status:ok$' <<<"${AOF_INFO}" \
        && redis_has_aof; then
        AOF_READY=1
        break
      fi
      sleep 1
    done
    if [ "${AOF_READY}" != "1" ]; then
      # Put the running Redis back, so it does not keep writing an AOF
      # that its start arguments do not ask for.
      AOF_UNSET_REPLY=$(redis_reply CONFIG SET appendonly no)
      if [ "${AOF_UNSET_REPLY}" = "OK" ]; then
`)
	fmt.Fprintf(&b,
		"        echo \"Redis did not finish writing the AOF within %d seconds — AOF was switched back off and the container was left running\" >&2\n",
		aofWait,
	)
	b.WriteString("      else\n")
	fmt.Fprintf(&b,
		"        echo \"Redis did not finish writing the AOF within %d seconds, and switching AOF back off failed (${AOF_UNSET_REPLY}) — the container was left running\" >&2\n",
		aofWait,
	)
	b.WriteString(`      fi
      exit 1
    fi
  elif [ "${REDIS_APPENDONLY}" = "no" ] && [ "${CURRENT_AOF}" = "yes" ]; then
    # Without the flag Redis loads dump.rdb, so it has to be current.
    # SAVE is refused while a background save runs, so it is retried.
    echo '** Save a snapshot before turning AOF off **'
    SAVE_DONE=0
    SAVE_REPLY=""
`)
	fmt.Fprintf(&b, "    SAVE_DEADLINE=$((SECONDS + %d))\n", saveWait)
	b.WriteString(`    while [ "${SECONDS}" -lt "${SAVE_DEADLINE}" ]; do
      SAVE_REPLY=$(redis_cli_within "$((SAVE_DEADLINE - SECONDS + 1))" SAVE 2>&1 | tr -d '\r' | sed '/^$/d' | tail -n 1 || true)
      if [ "${SAVE_REPLY}" = "OK" ]; then
        SAVE_DONE=1
        break
      fi
      sleep 1
    done
`)
	fmt.Fprintf(&b, `    if [ "${SAVE_DONE}" != "1" ]; then
      echo "Redis did not save a snapshot within %d seconds (${SAVE_REPLY}) — the container was left as it is, with AOF on" >&2
      exit 1
    fi
    if ! timeout %d docker exec "${CONTAINER_NAME}" sh -c "[ -s '${DATA_PATH}/dump.rdb' ]"; then
      echo "Redis reported a snapshot but ${DATA_PATH}/dump.rdb is missing or empty — the container was left as it is, with AOF on" >&2
      exit 1
    fi
    REDIS_AOF_TURNED_OFF=1
  fi
fi
`, saveWait, redisCLITimeoutSeconds)
	// Starting with AOF on a volume that holds only a snapshot would
	// bring Redis up empty. Refuse while the old container still exists.
	// A wipe makes the question moot.
	if cfg.Redis.AppendOnly && !cfg.WipeVolume && cfg.VolumeName != "" && cfg.DataPath != "" {
		b.WriteString(`
if ! timeout 60 docker run --rm -v "${VOLUME_NAME}:${DATA_PATH}" --entrypoint sh "${IMAGE}" -c "[ ! -s '${DATA_PATH}/dump.rdb' ] || [ -e '${DATA_PATH}/appendonlydir/appendonly.aof.manifest' ] || [ -e '${DATA_PATH}/appendonly.aof' ]"; then
  echo "The Redis volume holds a snapshot but no AOF, so Redis would start empty with AOF on. Turn AOF off, start the database, then turn AOF on again." >&2
  exit 1
fi
`)
	}
	return b.String()
}

// redisSetAsideAOFScript runs after the old container is gone. Once AOF
// has been switched off the old AOF files are stale, and leaving them in
// place would let a later switch-on mistake them for a finished rewrite.
// They are moved, not deleted: until the new container has been checked
// they are the only other copy of the data. Only a run that took the
// snapshot itself moves them.
func redisSetAsideAOFScript(cfg DatabaseRunConfig) string {
	if cfg.Redis.AppendOnly || cfg.VolumeName == "" || cfg.DataPath == "" {
		return ""
	}
	return fmt.Sprintf(`
if [ "${REDIS_AOF_TURNED_OFF}" = "1" ]; then
  echo '** Set the old AOF files aside **'
  timeout 60 docker run --rm -v "${VOLUME_NAME}:${DATA_PATH}" --entrypoint sh "${IMAGE}" -c "cd '${DATA_PATH}' && rm -rf %[1]s && mkdir %[1]s && { [ ! -e appendonlydir ] || mv appendonlydir %[1]s/; } && { [ ! -e appendonly.aof ] || mv appendonly.aof %[1]s/; }"
  REDIS_NOTE=" The previous AOF files are kept in ${DATA_PATH}/%[1]s on the volume."
fi
`, redisOldAOFDir)
}

// redisVerifyScript runs after the new container has started. `docker
// run -d` returning an ID only says the container exists; this waits for
// Redis to answer, checks that it runs in the wanted mode, and checks
// that it did not come back without the keys it held.
func redisVerifyScript(cfg DatabaseRunConfig) string {
	verifyWait := orDefault(cfg.Redis.VerifyWaitSeconds, redisVerifyWaitSeconds)
	var b strings.Builder
	b.WriteString(`echo "::LAUNCH::db_step::verifying_redis"
echo '** Check that Redis is back **'
REDIS_UP=0
`)
	fmt.Fprintf(&b, "VERIFY_DEADLINE=$((SECONDS + %d))\n", verifyWait)
	b.WriteString(`while [ "${SECONDS}" -lt "${VERIFY_DEADLINE}" ]; do
  if [ "$(redis_reply PING)" = "PONG" ]; then
    REDIS_UP=1
    break
  fi
  sleep 1
done
if [ "${REDIS_UP}" != "1" ]; then
`)
	fmt.Fprintf(&b,
		"  echo \"The new Redis container did not answer within %d seconds — it was left running, check its logs.${REDIS_NOTE}\" >&2\n",
		verifyWait,
	)
	b.WriteString(`  exit 1
fi
NOW_AOF=$(redis_reply CONFIG GET appendonly)
if [ "${NOW_AOF}" != "${REDIS_APPENDONLY}" ]; then
  echo "The new Redis container reports appendonly=${NOW_AOF}, not ${REDIS_APPENDONLY}.${REDIS_NOTE}" >&2
  exit 1
fi
`)
	// A rebuild wipes the volume, so an empty Redis is the wanted result.
	if !cfg.WipeVolume {
		b.WriteString(`if [ "${REDIS_KEYS_BEFORE}" -gt 0 ] && [ "$(redis_persistent_keys)" = "0" ]; then
  echo "Redis held ${REDIS_KEYS_BEFORE} keys without an expiry before the recreate and holds none now.${REDIS_NOTE}" >&2
  exit 1
fi
`)
	}
	if !cfg.Redis.AppendOnly && cfg.VolumeName != "" && cfg.DataPath != "" {
		fmt.Fprintf(&b, `if [ "${REDIS_AOF_TURNED_OFF}" = "1" ]; then
  echo '** Remove the old AOF files **'
  timeout 60 docker exec "${CONTAINER_NAME}" rm -rf "${DATA_PATH}/%[1]s" \
    || echo "Could not remove ${DATA_PATH}/%[1]s; it is unused and can be deleted by hand" >&2
fi
`, redisOldAOFDir)
	}
	return b.String()
}

// DatabaseVolumeName composes the deterministic named-volume label we
// bind into the container at the engine's data path. The database ID is
// the only unique part that survives renames — keeping it in the volume
// name means a renamed database keeps its data automatically.
func DatabaseVolumeName(databaseID string) string {
	return "launch-db-" + strings.ToLower(databaseID) + "-data"
}

// RunDatabaseScript renders the bash that:
//  1. Stops + removes any prior container with the same name (idempotent).
//  2. Runs the new container with --restart=unless-stopped on the
//     launch-network so other workloads can reach it by DNS.
//  3. Emits the container_id via the LAUNCH marker so the worker
//     can persist it.
//
// Keeping this as a string-renderer (not a docker-API call) means we
// don't need a docker SDK dependency on the launch-go side; everything
// happens through the SSH task runner that already proxies ssh into
// the server.
func RunDatabaseScript(cfg DatabaseRunConfig) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -euo pipefail\n\n")

	fmt.Fprintf(&b, "CONTAINER_NAME=%q\n", cfg.ContainerName)
	fmt.Fprintf(&b, "IMAGE=%q\n", cfg.Image)
	if cfg.VolumeName != "" {
		fmt.Fprintf(&b, "VOLUME_NAME=%q\n", cfg.VolumeName)
	}
	if cfg.DataPath != "" {
		fmt.Fprintf(&b, "DATA_PATH=%q\n", cfg.DataPath)
	}
	b.WriteString("\n")

	b.WriteString(`echo "::LAUNCH::db_step::pulling_image"
echo '** Pull database image **'
docker pull "${IMAGE}"
`)

	if cfg.Redis != nil {
		b.WriteString(redisReconcileScript(cfg))
	}

	b.WriteString(`
echo "::LAUNCH::db_step::stopping_old_container"
if docker ps -a --format '{{.Names}}' | grep -q "^${CONTAINER_NAME}$"; then
  echo '** Stop previous container **'
  docker stop "${CONTAINER_NAME}" >/dev/null 2>&1 || true
  docker rm   "${CONTAINER_NAME}" >/dev/null 2>&1 || true
fi
`)

	if cfg.Redis != nil {
		b.WriteString(redisSetAsideAOFScript(cfg))
	}

	// Rebuild Database wipes the persistent volume between the stop and
	// the start so the engine reinitialises from scratch. Best-effort —
	// the volume may not exist yet (first run after upgrading from the
	// pre-volume builds) and that's fine.
	if cfg.WipeVolume && cfg.VolumeName != "" {
		b.WriteString(`
echo "::LAUNCH::db_step::wiping_volume"
echo '** Remove database volume **'
docker volume rm "${VOLUME_NAME}" >/dev/null 2>&1 || true
`)
	}

	b.WriteString(`
echo "::LAUNCH::db_step::starting_container"
echo '** Start database container **'
`)

	// Build `docker run` line. Multi-line for readability; the backslash
	// continuations are honoured by bash because we're between heredocs.
	b.WriteString("CONTAINER_ID=$(docker run -d \\\n")
	b.WriteString("  --name \"${CONTAINER_NAME}\" \\\n")
	b.WriteString("  --restart=unless-stopped \\\n")
	b.WriteString("  --network launch-network \\\n")
	// Named-volume bind. Docker auto-creates the volume on first use, so
	// no separate `docker volume create` is needed. The mount means the
	// data dir survives subsequent recreates triggered by expose-toggle,
	// restart-policy changes, image-tag bumps, etc.
	if cfg.VolumeName != "" && cfg.DataPath != "" {
		b.WriteString("  -v \"${VOLUME_NAME}:${DATA_PATH}\" \\\n")
	}
	for _, env := range cfg.EnvVars {
		fmt.Fprintf(&b, "  -e %q \\\n", env)
	}
	if cfg.ExternalPort != nil {
		fmt.Fprintf(&b, "  -p %d:%d \\\n", *cfg.ExternalPort, cfg.InternalPort)
	}
	b.WriteString("  \"${IMAGE}\"")
	for _, a := range cfg.ExtraArgs {
		fmt.Fprintf(&b, " %s", shellEscapeArg(a))
	}
	b.WriteString(")\n")

	b.WriteString(`echo "::LAUNCH::container_id::${CONTAINER_ID}"
echo "::LAUNCH::image_ref::${IMAGE}"
`)

	if cfg.Redis != nil {
		b.WriteString(redisVerifyScript(cfg))
	}

	b.WriteString("echo \"::LAUNCH::db_step::done\"\n")

	return b.String()
}

// shellEscapeArg single-quotes a CLI arg for safe interpolation into a
// bash command. We use this for engine-specific ExtraArgs (e.g. the
// redis-server --requirepass flag) where the value comes from a
// password we generated. Same shape as shellQuote in docker_logs.go.
func shellEscapeArg(s string) string {
	if s == "" {
		return "''"
	}
	// Fast-path for the common case of a-z 0-9 etc.
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '/' || c == '=') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	out := make([]byte, 0, len(s)+2)
	out = append(out, '\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			out = append(out, '\'', '\\', '\'', '\'')
			continue
		}
		out = append(out, s[i])
	}
	out = append(out, '\'')
	return string(out)
}

// launchAgentS3Flags builds the shared
// `--bucket/--region/--endpoint/--force-path-style` suffix for
// `launch-agent {upload,download,delete}` invocations. Region and
// endpoint are omitted when empty (AWS-native + region-from-env cases),
// and --force-path-style is added only when the provider requires it
// (most non-AWS S3: Contabo, MinIO, Wasabi — their endpoints lack the
// wildcard DNS that virtual-host addressing needs). Returns a
// leading-space string so callers can append it directly after the
// command's own flags. Credentials are NOT included here — they travel
// via AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY env to stay off the
// commandline.
func launchAgentS3Flags(bucket, region, endpoint string, forcePathStyle bool) string {
	out := " --bucket " + shellEscapeArg(bucket)
	if region != "" {
		out += " --region " + shellEscapeArg(region)
	}
	if endpoint != "" {
		out += " --endpoint " + shellEscapeArg(endpoint)
	}
	if forcePathStyle {
		out += " --force-path-style"
	}
	return out
}

// DatabaseAdvancedUpdate carries the Advanced subtab knobs that map
// to `docker update` flags. Empty strings mean "leave unchanged" —
// docker update needs the flag to be omitted in that case, so the
// script generator below conditionally appends each one.
type DatabaseAdvancedUpdate struct {
	RestartPolicy     string // "no" | "on-failure" | "always" | "unless-stopped"
	CPULimit          string // docker --cpus, e.g. "0.5"
	MemoryLimit       string // docker -m, e.g. "512m" / "1g"
	CPUReservation    string // docker --cpu-shares-equivalent (we use --cpus reservation)
	MemoryReservation string // docker --memory-reservation
}

// DatabaseLifecycleScript renders a script for a managed database
// container action. Supported actions:
//
//   - start | stop | restart  →  docker <action> <container>
//   - rm                       →  docker stop (best-effort) + docker rm
//   - update-restart:<policy>  →  docker update --restart=<policy>
//   - update-advanced:<json>   →  docker update with the full knob set
//     (restart policy + CPU + memory + reservations). JSON-encoded
//     DatabaseAdvancedUpdate marshalled by the service.
//
// Everything else returns an error script that exits non-zero, so a
// caller bug surfaces as a failed task rather than executing an
// attacker-shaped docker subcommand.
// `volumeToRemove`, when non-empty AND action=="rm", appends a
// best-effort `docker volume rm <name>` step after the container is
// removed. Used by DeleteDatabase when the user opts into volume
// cleanup via the Delete confirmation checkbox. Empty (the default)
// preserves the named data volume so a recovered database keeps its
// state on the next create.
func DatabaseLifecycleScript(containerName, action, volumeToRemove string) string {
	if strings.HasPrefix(action, "update-advanced:") {
		raw := action[len("update-advanced:"):]
		var cfg DatabaseAdvancedUpdate
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "invalid advanced-update payload: %s" >&2
exit 1
`, err.Error())
		}
		return databaseAdvancedUpdateScript(containerName, cfg)
	}
	if strings.HasPrefix(action, "update-restart:") {
		policy := action[len("update-restart:"):]
		switch policy {
		case "no", "on-failure", "always", "unless-stopped":
		default:
			return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "unsupported restart policy: %s" >&2
exit 1
`, policy)
		}
		return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
CONTAINER_NAME=%q
docker update --restart=%s "${CONTAINER_NAME}"
echo "::LAUNCH::db_lifecycle::update-restart"
`, containerName, shellEscapeArg(policy))
	}
	if action != "start" && action != "stop" && action != "restart" && action != "rm" {
		// Defensive — the caller is supposed to validate, but never
		// generate a script with an unknown command.
		return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "unknown lifecycle action: %s" >&2
exit 1
`, action)
	}
	var stopFirst string
	var volumeRm string
	if action == "rm" {
		// `docker rm` won't remove a running container by default; force
		// the stop so the operator can delete a database without two
		// clicks.
		stopFirst = "docker stop \"${CONTAINER_NAME}\" >/dev/null 2>&1 || true\n"
		if volumeToRemove != "" {
			// Best-effort: the volume may not exist (database never
			// successfully ran) and `docker volume rm` errors on
			// missing volumes. The container is already gone, so a
			// missing volume isn't a failure — the goal state is
			// "no container, no data" and missing data already
			// satisfies the latter.
			volumeRm = fmt.Sprintf(
				"docker volume rm %q >/dev/null 2>&1 || true\n",
				volumeToRemove,
			)
		}
	}
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
CONTAINER_NAME=%q
%sdocker %s "${CONTAINER_NAME}"
%secho "::LAUNCH::db_lifecycle::%s"
`, containerName, stopFirst, action, volumeRm, action)
}

// DatabaseContainerName composes the on-server container name for a
// managed database. Same shape as ContainerNameFor for applications,
// with a distinct prefix so app/db names can't collide.
func DatabaseContainerName(projectSlug, dbSlug string) string {
	return fmt.Sprintf("launch-db-%s-%s", projectSlug, dbSlug)
}

// databaseAdvancedUpdateScript renders `docker update` with whichever
// knobs the caller set. Each empty field is silently skipped so a
// partial update (just CPU, say) doesn't accidentally clear memory
// limits — docker would treat any flag absence as "no change".
func databaseAdvancedUpdateScript(
	containerName string, cfg DatabaseAdvancedUpdate,
) string {
	flags := []string{}
	if cfg.RestartPolicy != "" {
		switch cfg.RestartPolicy {
		case "no", "on-failure", "always", "unless-stopped":
			flags = append(flags, "--restart="+shellEscapeArg(cfg.RestartPolicy))
		default:
			return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
echo "unsupported restart policy: %s" >&2
exit 1
`, cfg.RestartPolicy)
		}
	}
	if cfg.CPULimit != "" {
		flags = append(flags, "--cpus="+shellEscapeArg(cfg.CPULimit))
	}
	if cfg.MemoryLimit != "" {
		flags = append(flags, "--memory="+shellEscapeArg(cfg.MemoryLimit))
	}
	if cfg.MemoryReservation != "" {
		flags = append(flags, "--memory-reservation="+shellEscapeArg(cfg.MemoryReservation))
	}
	// CPU reservation maps to --cpu-shares; docker doesn't have a hard
	// CPU reservation flag the way memory does. shares is relative
	// (1024 = baseline) so we let the user type a raw shares number
	// here. Skip if empty.
	if cfg.CPUReservation != "" {
		flags = append(flags, "--cpu-shares="+shellEscapeArg(cfg.CPUReservation))
	}

	if len(flags) == 0 {
		// No-op — still emit the marker so the caller's success path
		// sees output even when the form was submitted without changes.
		return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
CONTAINER_NAME=%q
echo "::LAUNCH::db_lifecycle::update-advanced-noop"
`, containerName)
	}

	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
CONTAINER_NAME=%q
docker update %s "${CONTAINER_NAME}"
echo "::LAUNCH::db_lifecycle::update-advanced"
`, containerName, strings.Join(flags, " "))
}
