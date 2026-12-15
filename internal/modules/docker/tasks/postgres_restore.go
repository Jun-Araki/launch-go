package tasks

import "fmt"

func postgresRestorePreflight(cfg RestoreBackupConfig) string {
	return fmt.Sprintf(`
PG_STAGE="launch_restore_${TMP_DIR##*.}"
PG_STAGE_CREATED=0
postgres_exec() {
  docker exec -i -e PGPASSWORD=%s "$CONTAINER" "$@"
}
cleanup_engine() {
  if [ "$PG_STAGE_CREATED" -eq 1 ]; then
    if ! postgres_exec dropdb -U %s -- "$PG_STAGE"; then
      echo "Could not remove temporary PostgreSQL database $PG_STAGE; remove it after checking no restore is running." >&2
    fi
  fi
}
echo 'Validating PostgreSQL snapshot in a temporary database...'
postgres_exec psql -X --set=ON_ERROR_STOP=on -U %s -d postgres --command="CREATE DATABASE \"$PG_STAGE\" TEMPLATE template0 ALLOW_CONNECTIONS false"
PG_STAGE_CREATED=1
postgres_exec psql -X --set=ON_ERROR_STOP=on -U %s -d postgres --command="REVOKE CONNECT, TEMPORARY ON DATABASE \"$PG_STAGE\" FROM PUBLIC"
postgres_exec psql -X --set=ON_ERROR_STOP=on -U %s -d postgres --command="ALTER DATABASE \"$PG_STAGE\" ALLOW_CONNECTIONS true"
postgres_exec psql -X --set=ON_ERROR_STOP=on -U %s -d "$PG_STAGE" < "$TMP_UNZIP"
postgres_exec pg_dump -U %s --clean --if-exists "$PG_STAGE" > "${TMP_DIR}/postgres-restore.sql"
test -s "${TMP_DIR}/postgres-restore.sql"
postgres_exec dropdb -U %s -- "$PG_STAGE"
PG_STAGE_CREATED=0
TMP_UNZIP="${TMP_DIR}/postgres-restore.sql"
`, shellEscapeArg(cfg.Password), shellEscapeArg(cfg.Username), shellEscapeArg(cfg.Username),
		shellEscapeArg(cfg.Username), shellEscapeArg(cfg.Username),
		shellEscapeArg(cfg.Username), shellEscapeArg(cfg.Username), shellEscapeArg(cfg.Username))
}
