package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0077_11_30_000000_add_cron_script_sources",
		Name:      "Add saved and inline script snapshots to cron jobs",
		Timestamp: time.Date(2026, 11, 30, 0, 0, 2, 0, time.UTC),
		Up:        addCronScriptSources,
	})
}

func addCronScriptSources(db *gorm.DB) error {
	contentType := "TEXT NULL"
	if db.Dialector.Name() == "mysql" {
		contentType = "LONGTEXT NULL"
	}
	for _, column := range []struct{ name, definition string }{
		{"script_id", "VARCHAR(26) NULL"},
		{"script_name", "VARCHAR(255) NOT NULL DEFAULT ''"},
		{"script_content", contentType},
	} {
		if !db.Migrator().HasColumn("crons", column.name) {
			if err := db.Exec("ALTER TABLE crons ADD COLUMN " + column.name + " " + column.definition).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
