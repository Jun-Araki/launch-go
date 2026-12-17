package tasks

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// These tests run the rendered script against a real Redis in docker,
// including the paths where a step fails or is too slow. They are opt-in
// because they need a docker daemon and take about a minute:
//
//	LAUNCH_REDIS_DOCKER_TEST=1 go test -run TestRedisDocker ./internal/modules/docker/tasks/
//
// LAUNCH_REDIS_DOCKER_IMAGE picks the image (default redis:7).

const redisDockerPassword = "s3cret pw"

type redisDockerDB struct {
	t      *testing.T
	name   string
	volume string
	image  string
}

func newRedisDockerDB(t *testing.T) *redisDockerDB {
	t.Helper()
	if os.Getenv("LAUNCH_REDIS_DOCKER_TEST") == "" {
		t.Skip("set LAUNCH_REDIS_DOCKER_TEST=1 to run against a real Redis in docker")
	}
	image := os.Getenv("LAUNCH_REDIS_DOCKER_IMAGE")
	if image == "" {
		image = "redis:7"
	}
	// The script attaches the container to this network.
	_ = exec.Command("docker", "network", "create", "launch-network").Run()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	db := &redisDockerDB{
		t:      t,
		name:   "launch-aoftest-" + suffix,
		volume: "launch-aoftest-" + suffix + "-data",
		image:  image,
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", db.name).Run()
		_ = exec.Command("docker", "volume", "rm", db.volume).Run()
	})
	return db
}

func (db *redisDockerDB) config(redis *RedisRunOptions) DatabaseRunConfig {
	cfg := DatabaseRunConfig{
		ContainerName: db.name,
		Image:         db.image,
		InternalPort:  6379,
		VolumeName:    db.volume,
		DataPath:      "/data",
		ExtraArgs:     []string{"redis-server", "--requirepass", redisDockerPassword},
		Redis:         redis,
	}
	if redis != nil && redis.AppendOnly {
		cfg.ExtraArgs = append(cfg.ExtraArgs, "--appendonly", "yes")
	}
	return cfg
}

// run executes the script the way the task runner does and returns its
// combined output and whether it exited 0.
func (db *redisDockerDB) run(redis *RedisRunOptions) (string, bool) {
	db.t.Helper()
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(RunDatabaseScript(db.config(redis)))
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err == nil
}

func (db *redisDockerDB) mustRun(redis *RedisRunOptions) string {
	db.t.Helper()
	out, ok := db.run(redis)
	if !ok {
		db.t.Fatalf("script failed\n----\n%s", out)
	}
	return out
}

func (db *redisDockerDB) docker(args ...string) string {
	db.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		db.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (db *redisDockerDB) redis(args ...string) string {
	db.t.Helper()
	full := append([]string{"exec", "-e", "REDISCLI_AUTH=" + redisDockerPassword, db.name, "redis-cli"}, args...)
	out := db.docker(full...)
	lines := strings.Split(out, "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// waitReady blocks until the Redis in the container answers.
func (db *redisDockerDB) waitReady() {
	db.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, _ := exec.Command("docker", "exec", "-e", "REDISCLI_AUTH="+redisDockerPassword,
			db.name, "redis-cli", "PING").CombinedOutput()
		if strings.TrimSpace(string(out)) == "PONG" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	db.t.Fatal("Redis did not answer")
}

func (db *redisDockerDB) containerID() string {
	db.t.Helper()
	return db.docker("inspect", "--format", "{{.Id}}", db.name)
}

func (db *redisDockerDB) dataFiles() string {
	db.t.Helper()
	return db.docker("exec", db.name, "ls", "/data")
}

// fill writes keys without an expiry. They are what the script compares
// before and after a recreate.
func (db *redisDockerDB) fill(n int) {
	db.t.Helper()
	args := []string{"MSET"}
	for i := 0; i < n; i++ {
		args = append(args, fmt.Sprintf("key%d", i), fmt.Sprintf("value%d", i))
	}
	if reply := db.redis(args...); reply != "OK" {
		db.t.Fatalf("MSET: %s", reply)
	}
}

func (db *redisDockerDB) mustHold(key, want string) {
	db.t.Helper()
	if got := db.redis("GET", key); got != want {
		db.t.Fatalf("GET %s = %q, want %q", key, got, want)
	}
}

func (db *redisDockerDB) mustReport(setting, want string) {
	db.t.Helper()
	if got := db.redis("CONFIG", "GET", setting); got != want {
		db.t.Fatalf("CONFIG GET %s = %q, want %q", setting, got, want)
	}
}

// mustHaveLeftContainerAlone checks a failed run: it said why, it never
// reached the stop, and the same container is still running.
func (db *redisDockerDB) mustHaveLeftContainerAlone(out string, ok bool, idBefore, reason string) {
	db.t.Helper()
	if ok {
		db.t.Fatalf("script succeeded, want a failure\n----\n%s", out)
	}
	if !strings.Contains(out, reason) {
		db.t.Fatalf("output does not say %q\n----\n%s", reason, out)
	}
	if strings.Contains(out, RunDatabaseStoppingMarker) {
		db.t.Fatalf("script reached the stop\n----\n%s", out)
	}
	if got := db.containerID(); got != idBefore {
		db.t.Fatalf("container was recreated: %s, was %s", got, idBefore)
	}
}

func TestRedisDockerTurnsAOFOnAndOffKeepingTheData(t *testing.T) {
	db := newRedisDockerDB(t)
	db.mustRun(nil)
	db.waitReady()
	db.fill(3)
	db.mustReport("appendonly", "no")

	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.mustReport("appendonly", "yes")
	db.mustHold("key1", "value1")
	if !strings.Contains(db.docker("inspect", "--format", "{{json .Args}}", db.name), `"--appendonly","yes"`) {
		t.Fatal("new container was not started with --appendonly yes")
	}

	// A write that only the AOF holds must survive the way out.
	db.redis("SET", "late", "write")
	out := db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: false})
	db.mustReport("appendonly", "no")
	db.mustHold("key1", "value1")
	db.mustHold("late", "write")
	files := db.dataFiles()
	if strings.Contains(files, "appendonly") || strings.Contains(files, redisOldAOFDir) {
		t.Fatalf("AOF files were left behind: %s\n----\n%s", files, out)
	}

	// And back on again, from a volume that once held an AOF.
	db.redis("SET", "later", "write")
	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.mustReport("appendonly", "yes")
	db.mustHold("later", "write")
}

func TestRedisDockerKeepsAOFWhenTheSnapshotIsRefused(t *testing.T) {
	// SAVE is refused while a background save runs, and redis-cli still
	// exits 0. The script must not go on to drop the AOF.
	db := newRedisDockerDB(t)
	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.waitReady()
	db.fill(20)
	// Two seconds per key keeps the background save busy for the test.
	db.redis("CONFIG", "SET", "rdb-key-save-delay", "2000000")
	db.redis("BGSAVE")
	idBefore := db.containerID()

	out, ok := db.run(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: false, SaveWaitSeconds: 3})

	db.mustHaveLeftContainerAlone(out, ok, idBefore, "Redis did not save a snapshot within 3 seconds")
	if !strings.Contains(out, "Background save already in progress") {
		t.Fatalf("output does not carry Redis's reply\n----\n%s", out)
	}
	db.mustReport("appendonly", "yes")
	db.mustHold("key7", "value7")
	// Redis 6 keeps appendonly.aof, Redis 7 and later appendonlydir.
	if !strings.Contains(db.dataFiles(), "appendonly") {
		t.Fatal("AOF files are gone")
	}
}

func TestRedisDockerPutsAOFBackWhenTheRewriteIsTooSlow(t *testing.T) {
	db := newRedisDockerDB(t)
	db.mustRun(nil)
	db.waitReady()
	db.fill(20)
	db.redis("CONFIG", "SET", "rdb-key-save-delay", "2000000")
	idBefore := db.containerID()

	started := time.Now()
	out, ok := db.run(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true, AOFWaitSeconds: 3})
	elapsed := time.Since(started)

	db.mustHaveLeftContainerAlone(out, ok, idBefore, "AOF was switched back off and the container was left running")
	db.mustReport("appendonly", "no")
	db.mustHold("key7", "value7")
	// The wait is counted in real time: three seconds of waiting must
	// not stretch with the cost of each poll.
	if elapsed > 20*time.Second {
		t.Fatalf("a 3 second wait took %s", elapsed)
	}
}

func TestRedisDockerRefusesToTurnAOFOffWhenRedisDoesNotAnswer(t *testing.T) {
	// A wrong password stands in for a Redis that cannot be asked. It
	// runs with AOF on, so its snapshot cannot be trusted.
	db := newRedisDockerDB(t)
	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.waitReady()
	db.fill(3)
	idBefore := db.containerID()

	out, ok := db.run(&RedisRunOptions{Password: "wrong", AppendOnly: false})

	db.mustHaveLeftContainerAlone(out, ok, idBefore, "Could not read the persistence mode of the running Redis")
	db.mustReport("appendonly", "yes")
	db.mustHold("key1", "value1")
}

func TestRedisDockerReportsARedisThatDoesNotComeBack(t *testing.T) {
	// The mode already matches, so the recreate goes ahead. The new
	// Redis then never answers this password, and the run must not
	// report success.
	db := newRedisDockerDB(t)
	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.waitReady()

	out, ok := db.run(&RedisRunOptions{Password: "wrong", AppendOnly: true, VerifyWaitSeconds: 3})

	if ok {
		t.Fatalf("script succeeded although Redis never answered\n----\n%s", out)
	}
	if !strings.Contains(out, "The new Redis container did not answer within 3 seconds") {
		t.Fatalf("output does not say Redis did not answer\n----\n%s", out)
	}
	if strings.Contains(out, "::LAUNCH::db_step::done") {
		t.Fatalf("script reported done\n----\n%s", out)
	}
}

// backupDump runs the Redis backup dump command and returns what it
// wrote to stdout and stderr, and whether it exited 0.
func (db *redisDockerDB) backupDump() (stdout, stderr string, ok bool) {
	db.t.Helper()
	dump, _ := backupDumpCommand(BackupRunConfig{
		ContainerName: db.name,
		Engine:        "redis",
		Password:      redisDockerPassword,
	})
	cmd := exec.Command("bash", "-c", dump)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	return out.String(), errOut.String(), err == nil
}

func TestRedisDockerBackupDumpsAFreshSnapshot(t *testing.T) {
	db := newRedisDockerDB(t)
	db.mustRun(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})
	db.waitReady()
	db.fill(3)

	stdout, stderr, ok := db.backupDump()

	if !ok {
		t.Fatalf("dump failed: %s", stderr)
	}
	if !strings.HasPrefix(stdout, "REDIS") {
		t.Fatalf("dump is not an RDB file: %q", stdout[:min(len(stdout), 20)])
	}
	if !strings.Contains(stdout, "value1") {
		t.Fatal("dump does not hold the data that was just written")
	}
}

func TestRedisDockerBackupFailsWhenTheSnapshotIsRefused(t *testing.T) {
	// A refused SAVE used to exit 0, and the backup then uploaded the
	// previous dump.rdb as if it were new.
	db := newRedisDockerDB(t)
	db.mustRun(nil)
	db.waitReady()
	db.fill(20)
	db.redis("CONFIG", "SET", "rdb-key-save-delay", "2000000")
	db.redis("BGSAVE")
	tries := redisBackupSaveTries
	redisBackupSaveTries = 2
	t.Cleanup(func() { redisBackupSaveTries = tries })

	stdout, stderr, ok := db.backupDump()

	if ok {
		t.Fatal("dump succeeded although Redis refused the snapshot")
	}
	if stdout != "" {
		t.Fatalf("dump wrote %d bytes although no snapshot was taken", len(stdout))
	}
	if !strings.Contains(stderr, "Background save already in progress") {
		t.Fatalf("stderr does not carry Redis's reply: %s", stderr)
	}
}

func TestRedisDockerRefusesAOFOnAStoppedSnapshotOnlyVolume(t *testing.T) {
	db := newRedisDockerDB(t)
	db.mustRun(nil)
	db.waitReady()
	db.fill(3)
	db.redis("SAVE")
	db.docker("stop", db.name)

	out, ok := db.run(&RedisRunOptions{Password: redisDockerPassword, AppendOnly: true})

	if ok {
		t.Fatalf("script succeeded, want a refusal\n----\n%s", out)
	}
	if !strings.Contains(out, "The Redis volume holds a snapshot but no AOF") {
		t.Fatalf("output does not explain the refusal\n----\n%s", out)
	}
	if strings.Contains(out, RunDatabaseStoppingMarker) {
		t.Fatalf("script reached the stop\n----\n%s", out)
	}
}
