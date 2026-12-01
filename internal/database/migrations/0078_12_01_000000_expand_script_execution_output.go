package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0078_12_01_000000_expand_script_execution_output",
		Name:      "Allow bounded script output larger than MySQL TEXT",
		Timestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Up:        expandScriptExecutionOutput,
	})
}

func expandScriptExecutionOutput(db *gorm.DB) error {
	// The original column is TEXT, which only holds 64 KiB on MySQL. Script
	// output is bounded to 10 MiB by the worker. PostgreSQL and SQLite TEXT
	// already support that amount without changing the existing column.
	if db.Dialector.Name() == "mysql" {
		return db.Exec("ALTER TABLE script_executions MODIFY COLUMN output LONGTEXT NULL").Error
	}
	return nil
}
