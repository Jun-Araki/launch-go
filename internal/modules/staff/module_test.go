package staff

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	authmodels "github.com/kkz6/launch-go/internal/modules/auth/models"
	billingmodels "github.com/kkz6/launch-go/internal/modules/billing/models"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	sitemodels "github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/pkg/app"
)

// The overview's MRR prices subscriptions by Polar product id, which only the
// config knows, so the module must hand the configured ids to the service.
func TestNewModulePricesMRRFromConfiguredPolarProducts(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	// Subscription and Order share an index name, which sqlite scopes per
	// database; the second table is still created.
	for _, model := range []any{
		&billingmodels.Subscription{}, &billingmodels.Order{}, &authmodels.Team{}, &authmodels.User{}, &authmodels.PlatformInvitation{},
		&servermodels.Server{}, &servermodels.Task{}, &sitemodels.Site{}, &sitemodels.Deployment{},
	} {
		if err := db.AutoMigrate(model); err != nil && !strings.Contains(err.Error(), "already exists") {
			require.NoError(t, err)
		}
	}
	for i, product := range []string{"prod_compact", "prod_unknown"} {
		require.NoError(t, db.Create(&billingmodels.Subscription{
			BillableType:           billingmodels.BillableTypeTeam,
			BillableID:             "team-1",
			Type:                   "default",
			ProviderSubscriptionID: []string{"sub_compact", "sub_unknown"}[i],
			Status:                 billingtypes.SubscriptionStatusActive,
			ProductID:              product,
		}).Error)
	}

	cfg := &config.Config{}
	cfg.Billing.Polar.ProductCompact = "prod_compact"
	log := zerolog.Nop()
	module := NewModule(app.NewBuilder(app.Deps{DB: db, Logger: &log, Config: cfg}))

	overview, err := module.service.Overview(context.Background(), time.Now())
	require.NoError(t, err)
	// Only the configured Compact product has a price; the unknown one adds 0.
	require.Equal(t, int64(699), overview.MRRCents)
}
