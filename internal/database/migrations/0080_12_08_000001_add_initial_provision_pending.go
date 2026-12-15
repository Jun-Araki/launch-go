package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0080_12_08_000001_add_initial_provision_pending",
		Name:      "Track cloud servers waiting for their first provisioning job",
		Timestamp: time.Date(2026, 12, 8, 0, 0, 1, 0, time.UTC),
		Up:        addInitialProvisionPending,
	})
}

func addInitialProvisionPending(db *gorm.DB) error {
	if !db.Migrator().HasColumn("servers", "initial_provision_pending") {
		if err := db.Exec("ALTER TABLE servers ADD COLUMN initial_provision_pending BOOLEAN NOT NULL DEFAULT FALSE").Error; err != nil {
			return err
		}
	}
	return db.Exec("CREATE INDEX IF NOT EXISTS idx_servers_initial_provision_pending ON servers (id) WHERE initial_provision_pending").Error
}
