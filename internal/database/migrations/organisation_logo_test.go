package migrations

import (
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"testing"
)

func TestOrganisationLogoMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT, image_path TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO teams VALUES ('existing', 'Existing organisation', 'https://example.com/legacy.png')").Error)
	require.NoError(t, addOrganisationLogo(db))
	require.NoError(t, addOrganisationLogo(db))
	var row struct {
		Name      string
		ImagePath string
		LogoData  []byte
	}
	require.NoError(t, db.Table("teams").Where("id = ?", "existing").Take(&row).Error)
	require.Equal(t, "Existing organisation", row.Name)
	require.Equal(t, "https://example.com/legacy.png", row.ImagePath)
	require.Empty(t, row.LogoData)
}
