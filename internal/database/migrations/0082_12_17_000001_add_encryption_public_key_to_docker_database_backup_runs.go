package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0082_12_17_000001_add_encryption_public_key_to_docker_database_backup_runs",
		Name:      "Record the age public key each docker database backup run was encrypted to",
		Timestamp: time.Date(2026, 12, 17, 0, 0, 1, 0, time.UTC),
		Up:        addEncryptionPublicKeyToDockerDatabaseBackupRunsUp,
	})
}

// addEncryptionPublicKeyToDockerDatabaseBackupRunsUp lets a run remember the
// age recipient its object was encrypted to. The backup configuration only
// holds the current key, so once that key is replaced an older run would
// otherwise say "encrypted" without saying which private key opens it.
// NULL means the run was uploaded unencrypted, or predates this column.
func addEncryptionPublicKeyToDockerDatabaseBackupRunsUp(db *gorm.DB) error {
	return db.Exec(
		"ALTER TABLE docker_database_backup_runs " +
			"ADD COLUMN IF NOT EXISTS encryption_public_key VARCHAR(128) NULL",
	).Error
}
