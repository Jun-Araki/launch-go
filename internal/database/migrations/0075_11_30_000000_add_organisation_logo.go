package migrations

import (
	"gorm.io/gorm"
	"time"
)

// Keep thumbnails in the database, so deployment replicas need no shared disk.
// PostgreSQL requires bytea; MySQL and SQLite accept blob.
func addOrganisationLogo(db *gorm.DB) error {
	if db.Migrator().HasColumn("teams", "logo_data") {
		return nil
	}
	kind := "BLOB"
	if db.Dialector.Name() == "mysql" {
		kind = "MEDIUMBLOB"
	}
	if db.Dialector.Name() == "postgres" {
		kind = "BYTEA"
	}
	return db.Exec("ALTER TABLE teams ADD COLUMN logo_data " + kind + " NULL").Error
}

func init() {
	Register(Migration{ID: "0075_11_30_000000_add_organisation_logo", Name: "Add bounded organisation logo thumbnails", Timestamp: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Up: addOrganisationLogo})
}
