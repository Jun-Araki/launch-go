package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0076_11_30_000000_add_provisioning_scripts_to_servers",
		Name:      "Save ordered server provisioning script snapshots",
		Timestamp: time.Date(2026, 11, 30, 0, 0, 1, 0, time.UTC),
		Up: func(db *gorm.DB) error {
			if db.Migrator().HasColumn("servers", "provisioning_scripts") {
				return nil
			}
			return db.Exec("ALTER TABLE servers ADD COLUMN provisioning_scripts JSON NULL").Error
		},
	})
}
