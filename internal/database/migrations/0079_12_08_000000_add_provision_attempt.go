package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0079_12_08_000000_add_provision_attempt",
		Name:      "Track server provisioning attempts and cloud creation outcomes",
		Timestamp: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC),
		Up:        addProvisionAttempt,
	})
}

func addProvisionAttempt(db *gorm.DB) error {
	if !db.Migrator().HasColumn("servers", "provision_attempt") {
		if err := db.Exec("ALTER TABLE servers ADD COLUMN provision_attempt BIGINT NOT NULL DEFAULT 0").Error; err != nil {
			return err
		}
	}
	if !db.Migrator().HasColumn("servers", "cloud_create_state") {
		return db.Exec("ALTER TABLE servers ADD COLUMN cloud_create_state VARCHAR(16) NOT NULL DEFAULT ''").Error
	}
	return nil
}
