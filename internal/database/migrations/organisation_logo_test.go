package migrations

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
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

func TestOrganisationLogoMigrationUsesNullableNativeBinaryStorage(t *testing.T) {
	model, err := schema.Parse(&organisationLogoMigration{}, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(t, err)
	field := model.LookUpField("logo_data")
	require.NotNil(t, field)
	require.False(t, field.NotNull, "existing organisations must not require a logo")
	for _, tc := range []struct {
		dialector gorm.Dialector
		typeName  string
	}{
		{mysql.New(mysql.Config{}), "mediumblob"},
		{postgres.New(postgres.Config{}), "bytea"},
		{sqlite.Open(":memory:"), "blob"},
	} {
		t.Run(tc.dialector.Name(), func(t *testing.T) {
			require.Equal(t, tc.typeName, tc.dialector.DataTypeOf(field))
		})
	}
}
