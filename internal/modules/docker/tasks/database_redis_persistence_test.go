package tasks

import (
	"strings"
	"testing"
)

func redisRunConfig(redis *RedisRunOptions) DatabaseRunConfig {
	cfg := DatabaseRunConfig{
		ContainerName: "launch-db-production-queue",
		Image:         "redis:8.2",
		InternalPort:  6379,
		VolumeName:    "launch-db-01hz-data",
		DataPath:      "/data",
		ExtraArgs:     []string{"redis-server", "--requirepass", "s3cret pw"},
		Redis:         redis,
	}
	if redis != nil && redis.AppendOnly {
		cfg.ExtraArgs = append(cfg.ExtraArgs, "--appendonly", "yes")
	}
	return cfg
}

func assertInOrder(t *testing.T, script string, markers []string) {
	t.Helper()
	last := -1
	for _, marker := range markers {
		idx := strings.Index(script, marker)
		if idx < 0 {
			t.Fatalf("script missing %q\n----\n%s", marker, script)
		}
		if idx < last {
			t.Fatalf("%q appears out of order\n----\n%s", marker, script)
		}
		last = idx
	}
}

func TestRunDatabaseScript_RedisWithoutSettingIsUntouched(t *testing.T) {
	// A Redis whose AOF setting was never chosen must keep the script it
	// had before the setting existed.
	script := RunDatabaseScript(redisRunConfig(nil))
	for _, unwanted := range []string{"REDIS_APPENDONLY", "redis_cli", "appendonly", "CONFIG"} {
		if strings.Contains(script, unwanted) {
			t.Errorf("script without a Redis setting must not mention %q\n----\n%s", unwanted, script)
		}
	}
	mustContain(t, script, "docker pull \"${IMAGE}\"\n\necho \"::LAUNCH::db_step::stopping_old_container\"")
}

func TestRunDatabaseScript_RedisTurnsAOFOnBeforeRecreate(t *testing.T) {
	script := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "s3cret pw", AppendOnly: true}))

	mustContain(t, script, "REDIS_APPENDONLY=yes\n")
	// The password travels in REDISCLI_AUTH, quoted, not as an argument.
	mustContain(t, script, `docker exec -e REDISCLI_AUTH='s3cret pw' "${CONTAINER_NAME}" redis-cli "$@"`)
	mustContain(t, script, "AOF_SET_REPLY=$(redis_reply CONFIG SET appendonly yes)")
	mustContain(t, script, "'^aof_rewrite_in_progress:0$'")
	mustContain(t, script, "'^aof_last_bgrewrite_status:ok$'")
	mustContain(t, script, " --appendonly yes)")

	// AOF has to be written by the live instance, and the volume checked,
	// while the old container still exists. Success is reported only
	// after the new Redis has answered.
	assertInOrder(t, script, []string{
		`docker pull "${IMAGE}"`,
		"redis_reply CONFIG SET appendonly yes",
		"AOF_READY=1",
		"The Redis volume holds a snapshot but no AOF",
		RunDatabaseStoppingMarker,
		`docker stop "${CONTAINER_NAME}"`,
		"CONTAINER_ID=$(docker run -d",
		`if [ "$(redis_reply PING)" = "PONG" ]; then`,
		`if [ "${NOW_AOF}" != "${REDIS_APPENDONLY}" ]; then`,
		`echo "::LAUNCH::db_step::done"`,
	})

	// Nothing is moved or deleted on the way in.
	mustNotContain(t, script, "rm -rf")
	mustNotContain(t, script, redisOldAOFDir)
}

func TestRunDatabaseScript_RedisChecksRepliesNotExitCodes(t *testing.T) {
	// redis-cli exits 0 when Redis answers with an error, so a failed
	// command must be caught by comparing the reply.
	on := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: true}))
	mustContain(t, on, `if [ "${AOF_SET_REPLY}" != "OK" ]; then`)
	mustNotContain(t, on, "CONFIG SET appendonly yes >/dev/null")

	off := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: false}))
	mustContain(t, off, `if [ "${SAVE_REPLY}" = "OK" ]; then`)
	mustNotContain(t, off, "SAVE >/dev/null")
}

func TestRunBackupScript_RedisChecksTheSaveReply(t *testing.T) {
	// The same redis-cli behaviour applies to a backup: a refused SAVE
	// must fail the dump, not hand over the previous dump.rdb.
	script := RunBackupScript(BackupRunConfig{
		RunID:         "run-1",
		ContainerName: "launch-db-production-queue",
		Engine:        "redis",
		Password:      "s3cret pw",
		Database:      "queue",
		Bucket:        "backups",
	})
	// The password is quoted on its own, outside the inner script.
	mustContain(t, script, `docker exec -e REDISCLI_AUTH='s3cret pw' launch-db-production-queue sh -c '`)
	mustContain(t, script, `[ "$reply" = "OK" ] && break;`)
	mustContain(t, script, `if [ "$i" -ge 60 ]; then echo "Redis did not save a snapshot: $reply" >&2; exit 1; fi;`)
	mustNotContain(t, script, "SAVE >/dev/null")
	assertInOrder(t, script, []string{`[ "$reply" = "OK" ] && break;`, "cat /data/dump.rdb"})
}

func TestRunDatabaseScript_RedisRefusesAnUnreadableMode(t *testing.T) {
	// A Redis that does not answer is recreated only when its start
	// arguments already match the wanted mode. This runs in both
	// directions, before anything is stopped.
	for _, appendOnly := range []bool{true, false} {
		script := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: appendOnly}))
		assertInOrder(t, script, []string{
			`if [ "${CURRENT_AOF}" != "yes" ] && [ "${CURRENT_AOF}" != "no" ]; then`,
			`*'"--appendonly","yes"'*) STARTED_WITH_AOF=yes ;;`,
			`if [ "${STARTED_WITH_AOF}" != "${REDIS_APPENDONLY}" ]; then`,
			"Could not read the persistence mode of the running Redis",
			RunDatabaseStoppingMarker,
		})
	}
}

func TestRunDatabaseScript_RedisWaitsAreBoundedInRealTime(t *testing.T) {
	on := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: true}))
	mustContain(t, on, "AOF_DEADLINE=$((SECONDS + 300))")
	mustContain(t, on, `while [ "${SECONDS}" -lt "${AOF_DEADLINE}" ]; do`)
	mustContain(t, on, "VERIFY_DEADLINE=$((SECONDS + 120))")
	mustNotContain(t, on, "seq 1")
	// Every redis-cli call carries its own limit.
	mustContain(t, on, `timeout "${limit}" docker exec -e REDISCLI_AUTH=pw`)
	mustContain(t, on, `redis_cli_within 30 "$@"`)

	off := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: false}))
	mustContain(t, off, "SAVE_DEADLINE=$((SECONDS + 120))")
	mustContain(t, off, `redis_cli_within "$((SAVE_DEADLINE - SECONDS + 1))" SAVE`)

	// The limits can be shortened, which is how the slow cases are run
	// against a real Redis.
	short := RunDatabaseScript(redisRunConfig(&RedisRunOptions{
		Password: "pw", AppendOnly: true, AOFWaitSeconds: 3, VerifyWaitSeconds: 7,
	}))
	mustContain(t, short, "AOF_DEADLINE=$((SECONDS + 3))")
	mustContain(t, short, "within 3 seconds")
	mustContain(t, short, "VERIFY_DEADLINE=$((SECONDS + 7))")
}

func TestRunDatabaseScript_RedisPutsAOFBackWhenTheRewriteTimesOut(t *testing.T) {
	script := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: true}))
	assertInOrder(t, script, []string{
		`if [ "${AOF_READY}" != "1" ]; then`,
		"AOF_UNSET_REPLY=$(redis_reply CONFIG SET appendonly no)",
		"AOF was switched back off and the container was left running",
		RunDatabaseStoppingMarker,
	})
}

func TestRunDatabaseScript_RedisTurnsAOFOffWithSnapshot(t *testing.T) {
	script := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: false}))

	mustContain(t, script, "REDIS_APPENDONLY=no\n")
	mustNotContain(t, script, "--appendonly yes)")
	mustNotContain(t, script, "The Redis volume holds a snapshot but no AOF")

	// Snapshot first and check it, then stop, then set the AOF aside,
	// then start. The AOF is deleted only after the new Redis has been
	// checked.
	assertInOrder(t, script, []string{
		`" SAVE 2>&1`,
		`if [ "${SAVE_DONE}" != "1" ]; then`,
		`[ -s '${DATA_PATH}/dump.rdb' ]`,
		"REDIS_AOF_TURNED_OFF=1",
		RunDatabaseStoppingMarker,
		`docker stop "${CONTAINER_NAME}"`,
		"mv appendonlydir launch-old-aof/",
		"CONTAINER_ID=$(docker run -d",
		`if [ "$(redis_reply PING)" = "PONG" ]; then`,
		`[ "${REDIS_KEYS_BEFORE}" -gt 0 ] && [ "$(redis_persistent_keys)" = "0" ]`,
		`rm -rf "${DATA_PATH}/launch-old-aof"`,
		`echo "::LAUNCH::db_step::done"`,
	})
}

func TestRunDatabaseScript_RedisRebuildSkipsVolumeCheck(t *testing.T) {
	// A rebuild wipes the volume, so there is no snapshot to protect and
	// an empty Redis is the wanted result.
	cfg := redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: true})
	cfg.WipeVolume = true
	script := RunDatabaseScript(cfg)
	mustNotContain(t, script, "The Redis volume holds a snapshot but no AOF")
	mustNotContain(t, script, "holds none now")
	mustContain(t, script, " --appendonly yes)")
	mustContain(t, script, `if [ "$(redis_reply PING)" = "PONG" ]; then`)
}
