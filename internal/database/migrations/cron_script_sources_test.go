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

type cronMySQLDialect struct{ gorm.Dialector }

func (cronMySQLDialect) Name() string { return "mysql" }

func TestScriptSchemaCanResumeAndReportsMissingTables(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, db.Exec("CREATE TABLE servers(id TEXT PRIMARY KEY)").Error)
	for _, m := range registeredMigrations {
		if m.ID == "0076_11_30_000000_add_provisioning_scripts_to_servers" {
			require.NoError(t, m.Up(db))
			require.NoError(t, m.Up(db))
		}
	}
	require.True(t, db.Migrator().HasColumn("servers", "provisioning_scripts"))
	require.Error(t, addCronScriptSources(db))
	require.NoError(t, db.Exec("CREATE TABLE crons(id TEXT PRIMARY KEY)").Error)
	db.Dialector = cronMySQLDialect{db.Dialector}
	require.NoError(t, addCronScriptSources(db))
	var definition string
	require.NoError(t, db.Raw("SELECT type FROM pragma_table_info('crons') WHERE name='script_content'").Scan(&definition).Error)
	require.Equal(t, "LONGTEXT", definition)
}
