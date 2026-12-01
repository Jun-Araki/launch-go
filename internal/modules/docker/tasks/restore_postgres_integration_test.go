package tasks

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

// LAUNCH_TEST_POSTGRES_IMAGE=pgvector/pgvector:pg16 go test ./internal/modules/docker/tasks -run TestRestoreRealPostgres -v
// The fixture starts its own PostgreSQL inside one disposable container, with
// no network access or published ports and no connection to existing databases.
func TestRestoreRealPostgres(t *testing.T) {
	image := os.Getenv("LAUNCH_TEST_POSTGRES_IMAGE")
	if image == "" {
		t.Skip("set LAUNCH_TEST_POSTGRES_IMAGE to validate restore against an isolated PostgreSQL instance")
	}
	root := t.TempDir()
	script := RestoreBackupScript(RestoreBackupConfig{
		RunID: "postgres-fixture", ContainerName: "selected-container", Engine: dockertypes.DatabaseEnginePostgres,
		Username: "postgres", Password: "fixture-only", Database: "restore_target",
		ObjectKey: "snapshot.gz", Bucket: "fixture-bucket",
	})
	require.NoError(t, os.WriteFile(filepath.Join(root, "restore.sh"), []byte(script), 0o600))
	name := fmt.Sprintf("launch-restore-postgres-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Only the uniquely named fixture can be removed, including after a timeout.
		_ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name, "--network", "none", "-i",
		"--mount", "type=bind,source="+root+",target=/fixture,readonly", image, "bash", "-s")
	cmd.Stdin = strings.NewReader(postgresRestoreFixture)
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "PostgreSQL fixture timed out: %s", output)
	require.NoError(t, err, "PostgreSQL restore fixture failed: %s", output)
	require.Contains(t, string(output), "POSTGRES_RESTORE_VALIDATION_PASSED")
	t.Log(string(output))
}

const postgresRestoreFixture = `set -euo pipefail
export PATH="/usr/lib/postgresql/${PG_MAJOR}/bin:$PATH"
export PGHOST=/tmp
install -d -m 700 -o postgres -g postgres /tmp/restore-pgdata
runuser -u postgres -- initdb -D /tmp/restore-pgdata --no-locale --auth=trust >/dev/null
runuser -u postgres -- pg_ctl -D /tmp/restore-pgdata -l /tmp/restore-pg.log -o "-k /tmp -h ''" -w start >/dev/null
trap 'runuser -u postgres -- pg_ctl -D /tmp/restore-pgdata -m immediate stop >/dev/null 2>&1 || true' EXIT
createdb -U postgres restore_target
createdb -U postgres unrelated
psql -X -U postgres -d unrelated -c 'CREATE TABLE untouched (id integer); INSERT INTO untouched VALUES (99);' >/dev/null
# Exercise a genuine legacy backup, not handwritten SQL into an empty target.
psql -X -U postgres -d restore_target -c 'CREATE ROLE snapshot_owner; CREATE ROLE snapshot_reader; CREATE TABLE restored_data (id integer PRIMARY KEY); INSERT INTO restored_data VALUES (42); ALTER TABLE restored_data OWNER TO snapshot_owner; GRANT SELECT ON restored_data TO snapshot_reader;' >/dev/null
psql -X -U postgres -d restore_target -c 'CREATE ROLE restricted_reader LOGIN; GRANT SELECT ON restored_data TO restricted_reader; REVOKE CONNECT ON DATABASE restore_target FROM PUBLIC;' >/dev/null
if psql -X -U restricted_reader -d restore_target -c 'SELECT * FROM restored_data' >/tmp/restricted-source.log 2>&1; then
  echo 'Restricted reader unexpectedly connected to source database'; exit 1
fi
grep -q 'permission denied for database' /tmp/restricted-source.log
pg_dump -U postgres restore_target | gzip > /tmp/valid.gz
psql -X -U postgres -d restore_target -c 'DELETE FROM restored_data; ALTER TABLE restored_data OWNER TO postgres; REVOKE SELECT ON restored_data FROM snapshot_reader; CREATE TABLE unrelated_table (id integer); INSERT INTO unrelated_table VALUES (99);' >/dev/null
printf '%s\n' 'CREATE TABLE partial_changes (id integer); INSERT INTO partial_changes VALUES (1); THIS IS INVALID SQL;' | gzip > /tmp/invalid.gz
mkdir -p /tmp/restore-bin
cat > /tmp/restore-bin/launch-agent <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
while (($#)); do
  if [[ "$1" == --dest ]]; then dest=$2; shift 2; else shift; fi
done
cp "$RESTORE_ARCHIVE" "$dest"
SCRIPT
cat > /tmp/restore-bin/docker <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
test "$1" = exec
shift
while (($#)); do
  case "$1" in
    -i) shift ;;
    -e) export "$2"; shift 2 ;;
    *) test "$1" = selected-container; shift; break ;;
  esac
done
if [[ "$1" == pg_dump ]]; then
  stage_db="${!#}"
  # The snapshot's table grant is restored, but the reader must still be
  # denied database access while this temporary copy exists.
  test "$(psql -X -A -t -U postgres -d "$stage_db" -c "SELECT has_table_privilege('restricted_reader', 'restored_data', 'SELECT')")" = t
  if psql -X -U restricted_reader -d "$stage_db" -c 'SELECT * FROM restored_data' >/tmp/restricted-stage.log 2>&1; then
    echo 'Snapshot staging database exposed data to a restricted reader' >&2; exit 1
  fi
  grep -q 'permission denied for database' /tmp/restricted-stage.log
  test "$(psql -X -A -t -U postgres -d "$stage_db" -c "SELECT has_database_privilege('restricted_reader', current_database(), 'TEMPORARY')")" = f
  printf '%s\n' "$stage_db" >> /tmp/stage-privacy-verified
fi
exec "$@"
SCRIPT
chmod 755 /tmp/restore-bin/*
export PATH="/tmp/restore-bin:$PATH"
# Without psql -X this startup file fails before a valid restore can run.
echo 'SELECT 1/0;' > /tmp/hostile.psqlrc
export PSQLRC=/tmp/hostile.psqlrc
export RESTORE_ARCHIVE=/tmp/valid.gz
if ! bash /fixture/restore.sh > /tmp/valid-restore.log 2>&1; then cat /tmp/valid-restore.log; exit 1; fi
grep -q '::LAUNCH::restore_step::done' /tmp/valid-restore.log
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM restored_data')" = 42
test -s /tmp/stage-privacy-verified
test "$(psql -X -A -t -U postgres -d restore_target -c "SELECT tableowner, has_table_privilege('snapshot_reader', 'restored_data', 'SELECT') FROM pg_tables WHERE tablename = 'restored_data'")" = 'snapshot_owner|t'
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM unrelated_table')" = 99
test -z "$(find /var/lib/launch/restore -mindepth 1 -print -quit)"
# The same snapshot is safe to restore again, replacing the matching table.
psql -X -U postgres -d restore_target -c 'UPDATE restored_data SET id = 7;' >/dev/null
if ! bash /fixture/restore.sh > /tmp/repeated-restore.log 2>&1; then cat /tmp/repeated-restore.log; exit 1; fi
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM restored_data')" = 42

export RESTORE_ARCHIVE=/tmp/invalid.gz
if bash /fixture/restore.sh > /tmp/invalid-restore.log 2>&1; then
  cat /tmp/invalid-restore.log >&2
  echo 'Invalid SQL falsely reported successful restore' >&2
  exit 1
fi
if grep -q '::LAUNCH::restore_step::done' /tmp/invalid-restore.log; then exit 1; fi
grep -q 'target was not changed' /tmp/invalid-restore.log
# Invalid SQL only reached the disposable staging database.
test "$(psql -X -A -t -U postgres -d restore_target -c "SELECT to_regclass('partial_changes') IS NULL")" = t
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM restored_data')" = 42

# A target-only dependency must block replacement and roll back earlier DROP
# statements, rather than deleting an unrelated view or leaving missing data.
psql -X -U postgres -d restore_target -c 'CREATE VIEW retained_view AS SELECT * FROM restored_data; UPDATE restored_data SET id = 7;' >/dev/null
export RESTORE_ARCHIVE=/tmp/valid.gz
if bash /fixture/restore.sh > /tmp/dependency-restore.log 2>&1; then
  cat /tmp/dependency-restore.log; echo 'Restore ignored a target-only dependency'; exit 1
fi
if grep -q '::LAUNCH::restore_step::done' /tmp/dependency-restore.log; then exit 1; fi
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM retained_view')" = 7
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT count(*) FROM pg_constraint WHERE conname = '\''restored_data_pkey'\''')" = 1
test "$(psql -X -A -t -U postgres -d unrelated -c 'SELECT id FROM untouched')" = 99
test "$(psql -X -A -t -U postgres -d restore_target -c 'SELECT id FROM unrelated_table')" = 99
test "$(psql -X -A -t -U postgres -d postgres -c "SELECT count(*) FROM pg_database WHERE datname LIKE 'launch_restore_%'")" = 0
test -z "$(find /var/lib/launch/restore -mindepth 1 -print -quit)"
echo POSTGRES_RESTORE_VALIDATION_PASSED
`
