package services

import (
	"context"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/modules/billing/models"
	"github.com/kkz6/launch-go/internal/modules/billing/repositories"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
)

func TestSubscriptionActionsRequireOrganisation(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&models.Subscription{}))
	require.NoError(t, db.Create(&models.Subscription{
		ID: 1, BillableID: "", BillableType: models.BillableTypeTeam,
		ProviderSubscriptionID: "orphaned", Status: billingtypes.SubscriptionStatusActive,
	}).Error)
	log := zerolog.Nop()
	service := NewBillingService(repositories.NewRegistry(db), nil, &Config{}, &log)
	ctx := context.Background()
	subscription, err := service.GetSubscriptionByID(ctx, "", "1")
	require.Nil(t, subscription)
	require.ErrorIs(t, err, ErrSubscriptionNotFound)
	require.ErrorIs(t, service.CancelSubscription(ctx, "", "1"), ErrSubscriptionNotFound)
	require.ErrorIs(t, service.ResumeSubscription(ctx, "", "1"), ErrSubscriptionNotFound)
}

func TestSubscriptionLookupPreservesDatabaseErrors(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	log := zerolog.Nop()
	service := NewBillingService(repositories.NewRegistry(db), nil, &Config{}, &log)
	ctx := context.Background()
	subscription, err := service.GetSubscriptionByID(ctx, "org-a", "1")
	require.Nil(t, subscription)
	for _, lookupErr := range []error{
		err,
		service.CancelSubscription(ctx, "org-a", "1"),
		service.ResumeSubscription(ctx, "org-a", "1"),
	} {
		require.ErrorContains(t, lookupErr, "database is closed")
		require.NotErrorIs(t, lookupErr, ErrSubscriptionNotFound)
	}
}
