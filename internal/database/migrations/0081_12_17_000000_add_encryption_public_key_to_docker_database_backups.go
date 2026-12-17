package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0081_12_17_000000_add_encryption_public_key_to_docker_database_backups",
		Name:      "Add optional age public key column to docker_database_backups",
		Timestamp: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		Up:        addEncryptionPublicKeyToDockerDatabaseBackupsUp,
	})
}

// addEncryptionPublicKeyToDockerDatabaseBackupsUp lets a backup config carry
// an age recipient. Nullable with no default: NULL means "upload the dump
// unencrypted", which is what every existing row keeps doing. An age X25519
// recipient is 62 characters; 128 leaves room without inviting other content.
//
// IF NOT EXISTS keeps the migration idempotent: a database that already has
// the column (added under this migration's earlier ID, before it was
// renumbered behind main) must not fail on it.
func addEncryptionPublicKeyToDockerDatabaseBackupsUp(db *gorm.DB) error {
	return db.Exec(
		"ALTER TABLE docker_database_backups " +
			"ADD COLUMN IF NOT EXISTS encryption_public_key VARCHAR(128) NULL",
	).Error
}
