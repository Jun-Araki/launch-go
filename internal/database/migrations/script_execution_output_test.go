package migrations

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestScriptExecutionOutputMigrationUsesLargeMySQLColumn(t *testing.T) {
	db, err := gorm.Open(mysql.New(mysql.Config{SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing: true,
		DryRun:               true,
	})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	var statement string
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("capture_script_output_migration", func(tx *gorm.DB) {
		statement = tx.Statement.SQL.String()
	}))
	require.NoError(t, expandScriptExecutionOutput(db))
	require.Equal(t, "ALTER TABLE script_executions MODIFY COLUMN output LONGTEXT NULL", statement)
}

func TestScriptExecutionOutputMigrationPreservesExistingLogs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.Exec("CREATE TABLE script_executions (id INTEGER PRIMARY KEY, status TEXT, output TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO script_executions VALUES (1, 'finished', 'previous output')").Error)
	require.NoError(t, expandScriptExecutionOutput(db))
	require.NoError(t, expandScriptExecutionOutput(db))
	var saved struct{ Status, Output string }
	require.NoError(t, db.Table("script_executions").Where("id = 1").Take(&saved).Error)
	require.Equal(t, "finished", saved.Status)
	require.Equal(t, "previous output", saved.Output)
	output := strings.Repeat("installing packages\n", 8192)
	require.NoError(t, db.Exec("UPDATE script_executions SET output = ? WHERE id = 1", output).Error)
	require.NoError(t, db.Table("script_executions").Where("id = 1").Take(&saved).Error)
	require.Equal(t, output, saved.Output)
}
