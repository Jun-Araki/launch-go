package handlers

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestScriptObserverRechecksSharingAndServerTeam(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	for _, query := range []string{
		"CREATE TABLE servers (id TEXT PRIMARY KEY, team_id TEXT)",
		"CREATE TABLE scripts (id TEXT PRIMARY KEY, user_id TEXT, team_id TEXT)",
		"CREATE TABLE script_executions (id INTEGER PRIMARY KEY, script_id TEXT, server_id TEXT, status TEXT, output TEXT)",
		"INSERT INTO servers VALUES ('server', 'team')",
		"INSERT INTO scripts VALUES ('script', 'owner', 'team')",
		"INSERT INTO script_executions VALUES (1, 'script', 'server', 'running', 'visible output')",
	} {
		require.NoError(t, db.Exec(query).Error)
	}
	handler := &ScriptExecutionHandler{Base: Base{DB: db}}
	execution, err := handler.findVisibleExecution(1, "member", "team")
	require.NoError(t, err)
	require.Equal(t, "visible output", *execution.Output)

	// An existing observer must lose access as soon as a shared script becomes personal.
	require.NoError(t, db.Exec("UPDATE scripts SET team_id = NULL").Error)
	require.NoError(t, db.Exec("UPDATE script_executions SET output = 'private output'").Error)
	_, err = handler.findVisibleExecution(1, "member", "team")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	execution, err = handler.findVisibleExecution(1, "owner", "team")
	require.NoError(t, err)
	require.Equal(t, "private output", *execution.Output)

	// The script owner also loses access when the server leaves the active team.
	require.NoError(t, db.Exec("UPDATE servers SET team_id = 'other-team'").Error)
	_, err = handler.findVisibleExecution(1, "owner", "team")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = handler.findVisibleExecution(1, "owner", "other-team")
	require.NoError(t, err)

	// Sharing with a different team never overrides the server boundary.
	require.NoError(t, db.Exec("UPDATE scripts SET team_id = 'team'").Error)
	_, err = handler.findVisibleExecution(1, "owner", "other-team")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}
