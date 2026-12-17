package tasks

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

func TestComposeObjectKey_Layout(t *testing.T) {
	// The format ":path/<database>/<yyyy-mm-dd>/<run>.<ext>.gz" is what
	// the UI promises in the docs. Lock the slash count + ext per engine.
	cases := []struct {
		engine  dockertypes.DatabaseEngine
		extWant string
	}{
		{dockertypes.DatabaseEnginePostgres, ".sql.gz"},
		{dockertypes.DatabaseEngineMySQL, ".sql.gz"},
		{dockertypes.DatabaseEngineMariaDB, ".sql.gz"},
		{dockertypes.DatabaseEngineMongo, ".bson.gz"},
		{dockertypes.DatabaseEngineRedis, ".rdb.gz"},
	}
	for _, c := range cases {
		key := composeObjectKey(BackupRunConfig{
			RunID:    "01HZ",
			Engine:   c.engine,
			Database: "acme",
		})
		if !strings.HasSuffix(key, c.extWant) {
			t.Errorf("%s key %q doesn't end with %q", c.engine, key, c.extWant)
		}
		// With no path prefix the key starts with the database name.
		if !strings.HasPrefix(key, "acme/") {
			t.Errorf("%s key %q must lead with database name when prefix is empty", c.engine, key)
		}
		if !strings.Contains(key, "/01HZ.") {
			t.Errorf("%s key %q missing run id", c.engine, key)
		}
	}
}

func TestComposeObjectKey_RespectsPrefix(t *testing.T) {
	// Both with and without trailing slashes should produce the same
	// canonical path — easy footgun to leave dangling slashes.
	cfg := BackupRunConfig{
		RunID:      "01HZ",
		Engine:     dockertypes.DatabaseEnginePostgres,
		Database:   "acme",
		PathPrefix: "/prod/databases/",
	}
	got := composeObjectKey(cfg)
	if !strings.HasPrefix(got, "prod/databases/") {
		t.Errorf("expected key prefix prod/databases/, got %q", got)
	}
	if strings.HasPrefix(got, "/") {
		t.Errorf("S3 keys should not start with a slash, got %q", got)
	}
}

func TestRunBackupScript_AgentSanityCheck(t *testing.T) {
	// We exit early if the launch-agent isn't installed (it performs the
	// S3 upload natively, replacing the old aws-CLI dependency). Pin the
	// guard + the upload invocation.
	script := RunBackupScript(BackupRunConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-x",
		Engine:        dockertypes.DatabaseEnginePostgres,
		Database:      "acme",
		Bucket:        "test-bucket",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	if !strings.Contains(script, `command -v launch-agent`) {
		t.Errorf("backup script must guard on launch-agent presence")
	}
	if !strings.Contains(script, `launch-agent upload --file "${TMP_FILE}" --key "${OBJECT_KEY}" --bucket test-bucket`) {
		t.Errorf("backup script must upload via launch-agent, got:\n%s", script)
	}
	// The aws CLI must be fully gone.
	if strings.Contains(script, "aws s3") || strings.Contains(script, "command -v aws ") {
		t.Errorf("backup script must not reference the aws CLI anymore, got:\n%s", script)
	}
	if !strings.Contains(script, "::LAUNCH::object_key::") {
		t.Errorf("backup script must emit object_key marker")
	}
	if !strings.Contains(script, "::LAUNCH::size_bytes::") {
		t.Errorf("backup script must emit size_bytes marker")
	}
}

func TestBackupScripts_ForcePathStyle(t *testing.T) {
	// Non-AWS S3 (Contabo/MinIO/Wasabi) has no per-bucket wildcard DNS,
	// so the agent MUST use path-style addressing. When the provider sets
	// ForcePathStyle, every S3-touching script must pass
	// --force-path-style; when it doesn't, the flag must be absent (so AWS
	// keeps virtual-host addressing).
	const flag = "--force-path-style"

	upload := RunBackupScript(BackupRunConfig{
		RunID: "01HZ", ContainerName: "launch-db-x",
		Engine: dockertypes.DatabaseEnginePostgres, Database: "acme",
		Endpoint: "https://sin1.contabostorage.com", Region: "sin1",
		Bucket: "gigcodes-backup", AccessKey: "AK", SecretKey: "SK",
		ForcePathStyle: true,
	})
	if !strings.Contains(upload, "launch-agent upload") || !strings.Contains(upload, flag) {
		t.Errorf("upload script must pass %s when ForcePathStyle=true, got:\n%s", flag, upload)
	}

	restore := RestoreBackupScript(RestoreBackupConfig{
		RunID: "01HZ", ContainerName: "launch-db-x",
		Engine: dockertypes.DatabaseEnginePostgres, Database: "acme",
		Endpoint: "https://sin1.contabostorage.com", Region: "sin1",
		Bucket: "gigcodes-backup", ObjectKey: "k.gz", AccessKey: "AK", SecretKey: "SK",
		ForcePathStyle: true,
	})
	if !strings.Contains(restore, "launch-agent download") || !strings.Contains(restore, flag) {
		t.Errorf("restore script must pass %s when ForcePathStyle=true, got:\n%s", flag, restore)
	}

	prune := PruneBackupObjectsScript(PruneBackupObjectsConfig{
		ObjectKeys: []string{"a.gz"}, Endpoint: "https://sin1.contabostorage.com",
		Region: "sin1", Bucket: "gigcodes-backup", AccessKey: "AK", SecretKey: "SK",
		ForcePathStyle: true,
	})
	if !strings.Contains(prune, "launch-agent delete") || !strings.Contains(prune, flag) {
		t.Errorf("prune script must pass %s when ForcePathStyle=true, got:\n%s", flag, prune)
	}

	// AWS-native (no force) must NOT emit the flag.
	awsUpload := RunBackupScript(BackupRunConfig{
		RunID: "01HZ", ContainerName: "launch-db-x",
		Engine: dockertypes.DatabaseEnginePostgres, Database: "acme",
		Bucket: "aws-bucket", Region: "us-east-1", AccessKey: "AK", SecretKey: "SK",
	})
	if strings.Contains(awsUpload, flag) {
		t.Errorf("upload script must NOT pass %s when ForcePathStyle=false, got:\n%s", flag, awsUpload)
	}
}

func TestRunBackupScript_PgDumpUsesPGPassword(t *testing.T) {
	// PGPASSWORD has to be set on the `docker exec` invocation, not the
	// containing shell — otherwise other commands in the script could
	// inherit it.
	script := RunBackupScript(BackupRunConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-x",
		Engine:        dockertypes.DatabaseEnginePostgres,
		Username:      "u",
		Password:      "p",
		Database:      "d",
		Bucket:        "b",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	if !strings.Contains(script, "docker exec -e PGPASSWORD=") {
		t.Errorf("pg backup must inject PGPASSWORD via docker exec, got:\n%s", script)
	}
}

func TestRestoreBackupScript_PerEngineIngest(t *testing.T) {
	cases := []struct {
		engine dockertypes.DatabaseEngine
		expect string
	}{
		{dockertypes.DatabaseEnginePostgres, "psql"},
		{dockertypes.DatabaseEngineMySQL, "mysql -u"},
		{dockertypes.DatabaseEngineMariaDB, "mysql -u"},
		{dockertypes.DatabaseEngineMongo, "mongorestore"},
	}
	for _, c := range cases {
		script := RestoreBackupScript(RestoreBackupConfig{
			RunID:         "01HZ",
			ContainerName: "launch-db-x",
			Engine:        c.engine,
			Username:      "u",
			Password:      "p",
			Database:      "d",
			Bucket:        "b",
			ObjectKey:     "acme/2026-01-01/01HZ.sql.gz",
			AccessKey:     "AK",
			SecretKey:     "SK",
		})
		if !strings.Contains(script, c.expect) {
			t.Errorf("%s restore script missing %q\n----\n%s", c.engine, c.expect, script)
		}
		if !strings.Contains(script, "gunzip -c") {
			t.Errorf("%s restore script must pipe through gunzip", c.engine)
		}
	}
}

// --- Mongo --db override ------------------------------------------------

func TestRunBackupScript_MongoDump_NoDatabase_OmitsDbFlag(t *testing.T) {
	// Empty Database → full-instance dump. The --db flag must NOT
	// appear in the rendered command. Regression guard: an earlier
	// implementation always passed cfg.Database to mongodump, so a
	// blank value rendered "--db=" which mongodump rejects.
	script := RunBackupScript(BackupRunConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-x",
		Engine:        dockertypes.DatabaseEngineMongo,
		Username:      "u",
		Password:      "p",
		Database:      "", // un-overridden
		Bucket:        "b",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	if !strings.Contains(script, "mongodump") {
		t.Fatalf("mongo backup must invoke mongodump, got:\n%s", script)
	}
	if strings.Contains(script, "--db=") {
		t.Errorf("mongo dump without database override must not pass --db=, got:\n%s", script)
	}
}

func TestRunBackupScript_MongoDump_WithDatabase_AddsDbFlag(t *testing.T) {
	// Database override → mongodump targets that specific DB. Without
	// this filter the full-instance archive ignores the user's choice
	// — exactly the bug the database_name field was added to fix.
	script := RunBackupScript(BackupRunConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-x",
		Engine:        dockertypes.DatabaseEngineMongo,
		Username:      "u",
		Password:      "p",
		Database:      "analytics",
		Bucket:        "b",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	if !strings.Contains(script, "--db=analytics") {
		t.Errorf("mongo dump with database=analytics must pass --db=analytics, got:\n%s", script)
	}
}

func TestRestoreBackupScript_Mongo_WithDatabase_AddsNsInclude(t *testing.T) {
	// Restore side mirrors backup side: when the config has a database
	// override the mongorestore command filters via --nsInclude.
	script := RestoreBackupScript(RestoreBackupConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-x",
		Engine:        dockertypes.DatabaseEngineMongo,
		Username:      "u",
		Password:      "p",
		Database:      "analytics",
		Bucket:        "b",
		ObjectKey:     "analytics/2026-01-01/01HZ.bson.gz",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	// shellEscapeArg single-quotes the value because of the dot.
	// We check substring match either way (with or without quoting)
	// so a future change to the escape policy doesn't break this test.
	if !strings.Contains(script, "--nsInclude=analytics.*") &&
		!strings.Contains(script, "--nsInclude='analytics.*'") {
		t.Errorf("mongo restore with database=analytics must pass --nsInclude=analytics.*, got:\n%s", script)
	}
}

// --- Redis restore (the docker stop / cp / start flow) -----------------

func TestRestoreBackupScript_Redis_StopCopyStart(t *testing.T) {
	// Redis restore previously was a stub. The new flow stops the
	// container, copies the unzipped dump.rdb in via `docker cp`, and
	// starts the container back up. Pin those three commands so a
	// well-meaning refactor can't silently revert to the stub.
	script := RestoreBackupScript(RestoreBackupConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-redis",
		Engine:        dockertypes.DatabaseEngineRedis,
		Bucket:        "b",
		ObjectKey:     "cache/2026-01-01/01HZ.rdb.gz",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})

	mustContain := []string{
		`docker stop "${CONTAINER}"`,
		`docker cp "${TMP_UNZIP}" "${CONTAINER}:/data/dump.rdb"`,
		`docker start "${CONTAINER}"`,
		`gunzip -c -- "${TMP_FILE}" > "${TMP_UNZIP}"`,
	}
	for _, want := range mustContain {
		if !strings.Contains(script, want) {
			t.Errorf("redis restore script missing %q\n----\n%s", want, script)
		}
	}
	// And make sure the stub error string is GONE — otherwise the
	// restore would still fail at runtime even though the new flow
	// would also be present.
	if strings.Contains(script, "redis restore is not yet supported") {
		t.Errorf("redis restore stub string must be removed")
	}
}

// TestRestoreBackupScript_Redis_WaitsForReadiness is a regression guard:
// restoring a Redis 8.2 snapshot into Redis 6 left the target unable to
// start while the restore reported success, because the script ended right
// after `docker start`. The script must poll PING after the start and only
// then emit the done marker.
func TestRestoreBackupScript_Redis_WaitsForReadiness(t *testing.T) {
	script := RestoreBackupScript(RestoreBackupConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-redis",
		Engine:        dockertypes.DatabaseEngineRedis,
		Password:      "secret",
		Bucket:        "b",
		ObjectKey:     "cache/2026-01-01/01HZ.rdb.gz",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})

	start := strings.Index(script, `docker start "${CONTAINER}"`)
	ping := strings.Index(script, `redis-cli PING`)
	done := strings.Index(script, "::LAUNCH::restore_step::done")
	if start < 0 || ping < 0 || done < 0 {
		t.Fatalf("redis restore script must start, PING, then report done\n----\n%s", script)
	}
	if !(start < ping && ping < done) {
		t.Errorf("PING readiness check must run after docker start and before the done marker\n----\n%s", script)
	}
	for _, want := range []string{
		`docker inspect -f '{{.State.Status}}' "${CONTAINER}"`,
		`"${PING_REPLY}" = "PONG"`,
		`-e REDISCLI_AUTH=secret`,
		`docker logs --tail 50 "${CONTAINER}"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("redis restore script missing %q\n----\n%s", want, script)
		}
	}
}

// TestRedisReadinessCheck_Behaviour runs the readiness stanza against a
// fake docker CLI so the exit codes are pinned, not just the text.
func TestRedisReadinessCheck_Behaviour(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	cases := []struct {
		name     string
		state    string
		ping     string
		wantExit int
	}{
		{"ready redis passes", "running", "PONG", 0},
		{"container that exited after start fails", "exited", "", 1},
		{"crash-looping container fails", "restarting", "", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fake := "#!/usr/bin/env bash\n" +
				"case \"$1\" in\n" +
				"  inspect) echo \"" + tc.state + "\" ;;\n" +
				"  exec) echo \"" + tc.ping + "\" ;;\n" +
				"  logs) echo \"fake logs\" ;;\n" +
				"esac\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			stanza := "set -euo pipefail\nCONTAINER=launch-db-redis\n" +
				redisReadinessCheck(RestoreBackupConfig{Password: "secret"})
			cmd := exec.Command("bash", "-c", stanza)
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			exit := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatalf("run stanza: %v", err)
				}
				exit = exitErr.ExitCode()
			}
			if exit != tc.wantExit {
				t.Errorf("exit = %d, want %d\n----\n%s", exit, tc.wantExit, out)
			}
		})
	}
}

// TestRestoreBackupScript_Postgres_StopsOnError is a regression guard:
// restoring a two-table PostgreSQL 18 dump into PostgreSQL 16 left one
// table missing and still returned success, because psql continues past
// failed statements and exits 0 by default.
func TestRestoreBackupScript_Postgres_StopsOnError(t *testing.T) {
	script := RestoreBackupScript(RestoreBackupConfig{
		RunID:         "01HZ",
		ContainerName: "launch-db-pg",
		Engine:        dockertypes.DatabaseEnginePostgres,
		Username:      "u",
		Password:      "p",
		Database:      "d",
		Bucket:        "b",
		ObjectKey:     "acme/2026-01-01/01HZ.sql.gz",
		AccessKey:     "AK",
		SecretKey:     "SK",
	})
	if !strings.Contains(script, "psql -v ON_ERROR_STOP=1 -X --single-transaction ") {
		t.Errorf("postgres restore must run psql with ON_ERROR_STOP=1\n----\n%s", script)
	}
	if !strings.Contains(script, "set -euo pipefail") {
		t.Errorf("restore script must keep pipefail so the psql exit code fails the pipeline")
	}
}

// --- PruneBackupObjects ------------------------------------------------

func TestPruneBackupObjectsScript_EmptyList_RendersEmpty(t *testing.T) {
	// No-op short-circuit: zero keys → empty script (no SSH call).
	// The service caller relies on this to skip dispatch when there's
	// nothing to prune.
	got := PruneBackupObjectsScript(PruneBackupObjectsConfig{
		Bucket:    "b",
		AccessKey: "AK",
		SecretKey: "SK",
	})
	if got != "" {
		t.Errorf("empty key list must render empty script, got:\n%s", got)
	}
}

func TestPruneBackupObjectsScript_RendersOneRmPerKey(t *testing.T) {
	got := PruneBackupObjectsScript(PruneBackupObjectsConfig{
		ObjectKeys: []string{
			"acme/2026-01-01/01HA.sql.gz",
			"acme/2026-01-02/01HB.sql.gz",
		},
		Bucket:    "mybucket",
		Endpoint:  "https://eu-central.contabostorage.com",
		AccessKey: "AK",
		SecretKey: "SK",
	})
	// Each key is removed via `launch-agent delete --key <key> --bucket
	// <bucket> [--endpoint <ep>]`. Keys are shell-escaped (safe names
	// render unquoted).
	if !strings.Contains(got, `launch-agent delete --key acme/2026-01-01/01HA.sql.gz --bucket mybucket`) {
		t.Errorf("prune script missing delete for first key, got:\n%s", got)
	}
	if !strings.Contains(got, `launch-agent delete --key acme/2026-01-02/01HB.sql.gz --bucket mybucket`) {
		t.Errorf("prune script missing delete for second key, got:\n%s", got)
	}
	if !strings.Contains(got, "--endpoint ") {
		t.Errorf("prune script must propagate --endpoint when set, got:\n%s", got)
	}
	if strings.Contains(got, "aws s3") {
		t.Errorf("prune script must not reference the aws CLI anymore, got:\n%s", got)
	}
	// `set -e` is DELIBERATELY absent so one missing key doesn't halt
	// the whole sweep. This is the exact "loop continues past per-key
	// failures" property that documents the best-effort semantic.
	if strings.Contains(got, "set -euo") {
		t.Errorf("prune script must use `set -uo pipefail`, NOT `set -euo` — one missing key shouldn't abort, got:\n%s", got)
	}
	// New exit-code contract: the script tracks per-key failures and
	// exits non-zero when anything broke so the caller's run status
	// reflects reality. The "exit 1" path only fires when FAILED > 0.
	if !strings.Contains(got, `if [ "${FAILED}" -gt 0 ]; then exit 1; fi`) {
		t.Errorf("prune script must exit non-zero when any rm failed, got:\n%s", got)
	}
}

func TestPruneBackupObjectsScript_KeysAreLoggedViaMarkers(t *testing.T) {
	// The service caller doesn't currently parse these markers, but
	// they're the only audit trail of which keys we attempted to
	// delete — invaluable when debugging "the bucket has 200 objects
	// but only 50 run rows".
	got := PruneBackupObjectsScript(PruneBackupObjectsConfig{
		ObjectKeys: []string{"acme/2026-01-01/01HA.sql.gz"},
		Bucket:     "b",
		AccessKey:  "AK",
		SecretKey:  "SK",
	})
	if !strings.Contains(got, "::LAUNCH::prune_key::") {
		t.Errorf("prune script must emit per-key markers, got:\n%s", got)
	}
	if !strings.Contains(got, "::LAUNCH::prune_step::done") {
		t.Errorf("prune script must emit done marker, got:\n%s", got)
	}
}

func TestRestoreRedisChecksSnapshotBeforeStopping(t *testing.T) {
	dir := t.TempDir()
	script := RestoreBackupScript(RestoreBackupConfig{
		ContainerName: "cache", Engine: dockertypes.DatabaseEngineRedis,
	})
	script = strings.ReplaceAll(script, "/var/lib/launch/restore", dir+"/restore")
	for name, body := range map[string]string{
		"launch-agent": `while [ "$1" != --dest ]; do shift; done
printf 'bad snapshot' | gzip > "$2"`,
		"docker": `echo "$*" >> "$CALLS"
case "$1" in
  inspect) echo sha256:fixture ;;
  run) cat >/dev/null; exit 1 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	calls := filepath.Join(dir, "calls")
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "target was not changed") || strings.Contains(string(out), "restore_step::done") {
		t.Fatalf("bad snapshot should fail before ingestion: %v %s", err, out)
	}
	log, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(log), "\n") != 2 || !strings.Contains(string(log), "redis-check-rdb sha256:fixture /dev/stdin") {
		t.Fatalf("expected only image inspection and validation: %v %s", err, log)
	}
}
