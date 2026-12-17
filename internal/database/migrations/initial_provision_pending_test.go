package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestInitialProvisionMigrationLeavesExistingServersAlone(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	raw, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	require.Error(t, addInitialProvisionPending(db))
	require.NoError(t, db.Exec("CREATE TABLE servers (id TEXT PRIMARY KEY, status TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO servers VALUES ('old', 'new')").Error)
	require.NoError(t, addInitialProvisionPending(db))
	require.NoError(t, addInitialProvisionPending(db))
	var pending bool
	require.NoError(t, db.Raw("SELECT initial_provision_pending FROM servers WHERE id = 'old'").Scan(&pending).Error)
	require.False(t, pending)
	require.True(t, db.Migrator().HasIndex("servers", "idx_servers_initial_provision_pending"))
}
