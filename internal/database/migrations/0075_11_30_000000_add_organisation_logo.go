package migrations

import (
	"time"

	"gorm.io/gorm"
)

type organisationLogoMigration struct {
	LogoData []byte `gorm:"column:logo_data;size:98304"`
}

func (organisationLogoMigration) TableName() string { return "teams" }

// Keep thumbnails in the database, so deployment replicas need no shared disk.
// GORM uses nullable BYTEA on PostgreSQL and MEDIUMBLOB on MySQL for this size.
func addOrganisationLogo(db *gorm.DB) error {
	if db.Migrator().HasColumn("teams", "logo_data") {
		return nil
	}
	return db.Migrator().AddColumn(&organisationLogoMigration{}, "LogoData")
}

func init() {
	Register(Migration{ID: "0075_11_30_000000_add_organisation_logo", Name: "Add bounded organisation logo thumbnails", Timestamp: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Up: addOrganisationLogo})
}
