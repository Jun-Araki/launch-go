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
	mustContain(t, script, "redis_cli CONFIG SET appendonly yes")
	mustContain(t, script, "'^aof_rewrite_in_progress:0$'")
	mustContain(t, script, "'^aof_last_bgrewrite_status:ok$'")
	mustContain(t, script, " --appendonly yes)")

	// AOF has to be written by the live instance, and the volume checked,
	// while the old container still exists.
	assertInOrder(t, script, []string{
		`docker pull "${IMAGE}"`,
		"redis_cli CONFIG SET appendonly yes",
		"AOF_READY=1",
		"The Redis volume holds a snapshot but no AOF",
		`docker stop "${CONTAINER_NAME}"`,
		"CONTAINER_ID=$(docker run -d",
	})

	// Nothing is deleted on the way in.
	mustNotContain(t, script, "rm -rf")
}

func TestRunDatabaseScript_RedisTurnsAOFOffWithSnapshot(t *testing.T) {
	script := RunDatabaseScript(redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: false}))

	mustContain(t, script, "REDIS_APPENDONLY=no\n")
	mustNotContain(t, script, "--appendonly")
	mustNotContain(t, script, "The Redis volume holds a snapshot but no AOF")

	// Snapshot first, then stop, then drop the stale AOF, then start.
	assertInOrder(t, script, []string{
		"redis_cli SAVE",
		"REDIS_AOF_TURNED_OFF=1",
		`docker stop "${CONTAINER_NAME}"`,
		`if [ "${REDIS_AOF_TURNED_OFF}" = "1" ]; then`,
		"rm -rf '${DATA_PATH}/appendonlydir' '${DATA_PATH}/appendonly.aof'",
		"CONTAINER_ID=$(docker run -d",
	})
}

func TestRunDatabaseScript_RedisRebuildSkipsVolumeCheck(t *testing.T) {
	// A rebuild wipes the volume, so there is no snapshot to protect.
	cfg := redisRunConfig(&RedisRunOptions{Password: "pw", AppendOnly: true})
	cfg.WipeVolume = true
	script := RunDatabaseScript(cfg)
	mustNotContain(t, script, "The Redis volume holds a snapshot but no AOF")
	mustContain(t, script, " --appendonly yes)")
}
