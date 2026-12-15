package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestProvisionAttemptMigrationPreservesLegacyIdentity(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	raw, err := db.DB()
	require.NoError(t, err)
	defer raw.Close()
	require.NoError(t, db.Exec("CREATE TABLE servers (id TEXT PRIMARY KEY, provider_data TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO servers VALUES (?,?)", "old", `{"droplet_id":42}`).Error)
	require.NoError(t, addProvisionAttempt(db))
	require.NoError(t, addProvisionAttempt(db))
	var row struct {
		ProvisionAttempt               int64
		CloudCreateState, ProviderData string
	}
	require.NoError(t, db.Table("servers").Where("id = ?", "old").Take(&row).Error)
	require.Zero(t, row.ProvisionAttempt)
	require.Empty(t, row.CloudCreateState)
	require.JSONEq(t, `{"droplet_id":42}`, row.ProviderData)
}

func TestProvisionAttemptMigrationRequiresServersTable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	raw, err := db.DB()
	require.NoError(t, err)
	defer raw.Close()

	require.Error(t, addProvisionAttempt(db))
}
