package services

import (
	"context"
	"github.com/kkz6/launch-go/internal/modules/auth/dto"
	billingmodels "github.com/kkz6/launch-go/internal/modules/billing/models"
	billingrepos "github.com/kkz6/launch-go/internal/modules/billing/repositories"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestOrganisationIdentityChangesPreserveExistingSubscriptions(t *testing.T) {
	db := newTeamServiceTestDB(t)
	svc, source, destination := seedTeamDeletion(t, db)
	require.NoError(t, db.AutoMigrate(&billingmodels.Subscription{}))
	ctx := context.Background()
	repo := billingrepos.NewSubscriptionRepository(db)
	for i, kind := range billingmodels.TeamBillableTypes() {
		require.NoError(t, repo.Create(ctx, &billingmodels.Subscription{BillableType: kind, BillableID: source.ID, ProviderSubscriptionID: kind, ProductID: "paid-plan", Status: billingtypes.SubscriptionStatusActive, ID: uint(i + 1)}))
	}
	_, err := svc.UpdateTeam(ctx, "owner", source.ID, &dto.UpdateTeamRequest{Name: "Organisation name"})
	require.NoError(t, err)
	_, err = svc.SetLogo(ctx, "owner", source.ID, logoPNG(t, 32, 32))
	require.NoError(t, err)
	subscriptions, err := repo.FindByTeam(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, subscriptions, 2)
	for _, subscription := range subscriptions {
		require.Equal(t, source.ID, subscription.BillableID)
		require.Equal(t, "paid-plan", subscription.ProductID)
		require.True(t, subscription.IsActive())
	}
	other, err := repo.FindByTeam(ctx, destination.ID)
	require.NoError(t, err)
	require.Empty(t, other, "Another organisation must never inherit this subscription")
}
