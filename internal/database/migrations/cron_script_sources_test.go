package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestCronScriptSourcesMigrationPreservesCommandsAndSnapshots(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.Exec("CREATE TABLE crons (id TEXT PRIMARY KEY, command TEXT NOT NULL)").Error)
	require.NoError(t, db.Exec("INSERT INTO crons (id, command) VALUES ('existing', 'echo original')").Error)
	require.NoError(t, addCronScriptSources(db))
	require.NoError(t, addCronScriptSources(db))
	var existing struct {
		Command       string
		ScriptID      *string
		ScriptName    string
		ScriptContent *string
	}
	require.NoError(t, db.Table("crons").Where("id = ?", "existing").Take(&existing).Error)
	require.Equal(t, "echo original", existing.Command)
	require.Nil(t, existing.ScriptID)
	require.Empty(t, existing.ScriptName)
	require.Nil(t, existing.ScriptContent)
	require.NoError(t, db.Exec("INSERT INTO crons (id, command, script_id, script_name, script_content) VALUES (?, ?, ?, ?, ?)", "script-cron", "/bin/bash /script.sh", "template", "Snapshot", "encrypted-body").Error)
	var saved struct {
		ScriptID      string
		ScriptName    string
		ScriptContent string
	}
	require.NoError(t, db.Table("crons").Where("id = ?", "script-cron").Take(&saved).Error)
	require.Equal(t, "template", saved.ScriptID)
	require.Equal(t, "Snapshot", saved.ScriptName)
	require.Equal(t, "encrypted-body", saved.ScriptContent)
}
