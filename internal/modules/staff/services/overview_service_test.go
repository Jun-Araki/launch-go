package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/database/serializers"
	authmodels "github.com/kkz6/launch-go/internal/modules/auth/models"
	billingmodels "github.com/kkz6/launch-go/internal/modules/billing/models"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	sitemodels "github.com/kkz6/launch-go/internal/modules/site/models"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	staffdto "github.com/kkz6/launch-go/internal/modules/staff/dto"
	"github.com/kkz6/launch-go/internal/modules/staff/repositories"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
)

const (
	productMonthlyA = "prod_monthly_a" // Compact, 699 cents/mo
	productMonthlyB = "prod_monthly_b" // Turbo, 699 cents/mo in these tests
)

func setupOverviewDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	// Subscription and Order both declare a composite index named idx_billable.
	// sqlite index names are database-global (MySQL scopes them per-table), so
	// migrating both in one DB trips a duplicate-index error on the second
	// table. Migrate each model independently and tolerate that specific
	// collision — the table itself is still created.
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	for _, model := range []any{
		&billingmodels.Subscription{},
		&billingmodels.Order{},
		&authmodels.Team{},
		&authmodels.User{},
		&authmodels.PlatformInvitation{},
		&servermodels.Server{},
		&servermodels.Task{},
		&sitemodels.Site{},
		&sitemodels.Deployment{},
	} {
		err := db.AutoMigrate(model)
		if err != nil && !strings.Contains(err.Error(), "already exists") {
			require.NoError(t, err)
		}
	}

	return db
}

func ptrTime(tm time.Time) *time.Time { return &tm }

func TestOverview(t *testing.T) {
	db := setupOverviewDB(t)
	repo := repositories.NewRegistry(db)
	svc := NewService(repo)

	// Inject a fixed plan catalogue so the test does not depend on config. The
	// plan without a product id is skipped.
	svc.SetPlans([]billingmodels.Plan{
		{ID: "compact", Name: "Compact Plan", MonthlyID: productMonthlyA, MonthlyPricing: 699},
		{ID: "turbo", Name: "Turbo Plan", MonthlyID: productMonthlyB, MonthlyPricing: 699},
		{ID: "hobby", Name: "Hobby Plan", MonthlyPricing: 199},
	})

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	startThisMonth := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	startLastMonth := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	twoMonthsAgo := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)

	team := authmodels.Team{Name: "Acme Inc"}
	team.ID = "team_acme00000000000000000"
	require.NoError(t, db.Create(&team).Error)

	team2 := authmodels.Team{Name: "Globex"}
	team2.ID = "team_globex0000000000000000"
	require.NoError(t, db.Create(&team2).Error)

	// Subscriptions: 2 active (monthly + yearly plan) + 1 on_trial.
	subs := []billingmodels.Subscription{
		{
			BillableType:           billingmodels.BillableTypeTeam,
			BillableID:             team.ID,
			Type:                   "default",
			ProviderSubscriptionID: "sub_active_monthly",
			Status:                 billingtypes.SubscriptionStatusActive,
			ProductID:              productMonthlyA,
			CreatedAt:              startThisMonth.Add(2 * time.Hour), // MTD
		},
		{
			BillableType:           billingmodels.BillableTypeTeamLegacy,
			BillableID:             team2.ID,
			Type:                   "default",
			ProviderSubscriptionID: "sub_active_turbo",
			Status:                 billingtypes.SubscriptionStatusActive,
			ProductID:              productMonthlyB,
			CreatedAt:              twoMonthsAgo, // not MTD
		},
		{
			BillableType:           billingmodels.BillableTypeTeam,
			BillableID:             team.ID,
			Type:                   "default",
			ProviderSubscriptionID: "sub_trial",
			Status:                 billingtypes.SubscriptionStatusOnTrial,
			ProductID:              productMonthlyA,
			TrialEndsAt:            ptrTime(now.Add(7 * 24 * time.Hour)),
			CreatedAt:              startThisMonth.Add(3 * time.Hour), // MTD
		},
		// A cancelled sub updated this month -> CancelledMTD = 1.
		{
			BillableType:           billingmodels.BillableTypeTeam,
			BillableID:             team.ID,
			Type:                   "default",
			ProviderSubscriptionID: "sub_cancelled",
			Status:                 billingtypes.SubscriptionStatusCancelled,
			ProductID:              productMonthlyA,
			CreatedAt:              twoMonthsAgo,
			UpdatedAt:              startThisMonth.Add(time.Hour),
		},
	}
	require.NoError(t, db.Create(&subs).Error)

	// Orders.
	orders := []billingmodels.Order{
		// This month, paid: 699 + 2000 = 2699
		newOrder(team.ID, "ord_tm_1", 699, "USD", billingtypes.OrderStatusPaid, now.Add(-2*time.Hour)),
		newOrder(team2.ID, "ord_tm_2", 2000, "USD", billingtypes.OrderStatusPaid, startThisMonth.Add(5*time.Hour)),
		// Last month, paid: 8388
		newOrder(team2.ID, "ord_lm_1", 8388, "USD", billingtypes.OrderStatusPaid, startLastMonth.Add(2*24*time.Hour)),
		// Two months ago, paid: 500
		newOrder(team.ID, "ord_old_1", 500, "USD", billingtypes.OrderStatusPaid, twoMonthsAgo),
		// Not paid - excluded everywhere.
		newOrder(team.ID, "ord_pending", 9999, "USD", billingtypes.OrderStatusPending, now.Add(-time.Hour)),
		newOrder(team.ID, "ord_refunded", 1234, "USD", billingtypes.OrderStatusRefunded, now.Add(-time.Hour)),
	}
	require.NoError(t, db.Create(&orders).Error)

	ov, err := svc.Overview(context.Background(), now)
	require.NoError(t, err)
	require.NotNil(t, ov)

	// MRR prices active and trialing subscriptions: Compact (active + trial)
	// and Turbo (active), 699 each.
	assert.Equal(t, int64(699+699+699), ov.MRRCents)
	assert.Equal(t, []staffdto.OverviewPlan{
		{PlanID: "compact", Name: "Compact Plan", Subscriptions: 2, MRRCents: 1398},
		{PlanID: "turbo", Name: "Turbo Plan", Subscriptions: 1, MRRCents: 699},
	}, ov.PlanBreakdown)

	// Active = status active only; trial = on_trial with future trial end.
	assert.Equal(t, int64(2), ov.ActiveSubscriptions)
	assert.Equal(t, int64(1), ov.TrialSubscriptions)

	// New subs MTD: 2 created this month (active monthly + trial).
	assert.Equal(t, int64(2), ov.NewSubscriptionsMTD)

	// Cancelled MTD: 1.
	assert.Equal(t, int64(1), ov.CancelledMTD)

	// Total revenue = sum of all paid orders = 699+2000+8388+500 = 11587.
	assert.Equal(t, int64(699+2000+8388+500), ov.TotalRevenueCents)

	// This month revenue = 699 + 2000 = 2699.
	assert.Equal(t, int64(2699), ov.RevenueThisMonthCents)

	// Last month revenue = 8388.
	assert.Equal(t, int64(8388), ov.RevenueLastMonthCents)

	// Currency = dominant among paid orders = USD.
	assert.Equal(t, "USD", ov.Currency)

	// Recent payments: latest paid orders, DESC by ordered_at; team name resolved.
	require.NotEmpty(t, ov.RecentPayments)
	assert.Equal(t, 4, len(ov.RecentPayments)) // only paid orders
	// Most recent paid order is ord_tm_1 (now-2h).
	assert.Equal(t, int64(699), ov.RecentPayments[0].Total)
	assert.Equal(t, "Acme Inc", ov.RecentPayments[0].TeamName)
	assert.Equal(t, team.ID, ov.RecentPayments[0].TeamID)
	// Ordering is descending by ordered_at.
	for i := 1; i < len(ov.RecentPayments); i++ {
		prev := ov.RecentPayments[i-1].OrderedAt
		cur := ov.RecentPayments[i].OrderedAt
		require.NotNil(t, prev)
		require.NotNil(t, cur)
		assert.False(t, cur.After(*prev), "recent payments must be ordered_at DESC")
	}

	// Revenue trend: last 6 months ascending, ending with current month.
	require.Len(t, ov.RevenueTrend, 6)
	assert.Equal(t, "2026-01", ov.RevenueTrend[0].Month)
	assert.Equal(t, "2026-06", ov.RevenueTrend[5].Month)
	assert.Equal(t, int64(2699), ov.RevenueTrend[5].Total) // June
	assert.Equal(t, int64(8388), ov.RevenueTrend[4].Total) // May
	assert.Equal(t, int64(500), ov.RevenueTrend[3].Total)  // April
	assert.Equal(t, int64(0), ov.RevenueTrend[2].Total)    // March
}

func TestOverview_EmptyDefaultsToUSD(t *testing.T) {
	db := setupOverviewDB(t)
	svc := NewService(repositories.NewRegistry(db))

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	ov, err := svc.Overview(context.Background(), now)
	require.NoError(t, err)
	assert.Equal(t, "USD", ov.Currency)
	assert.Equal(t, int64(0), ov.MRRCents)
	assert.Equal(t, int64(0), ov.TotalRevenueCents)
	assert.Empty(t, ov.RecentPayments)
	assert.Len(t, ov.RevenueTrend, 6)
	assert.Empty(t, ov.PlanBreakdown)
	assert.Len(t, ov.SignupTrend, 6)
	assert.Empty(t, ov.RecentSignups)
	assert.Equal(t, staffdto.OverviewPlatform{}, ov.Platform)
}

func TestOverview_CountsOnlyUSDOrders(t *testing.T) {
	db := setupOverviewDB(t)
	svc := NewService(repositories.NewRegistry(db))

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	team := authmodels.Team{Name: "Indigital"}
	team.ID = "team_indigital000000000000"
	require.NoError(t, db.Create(&team).Error)

	orders := []billingmodels.Order{
		newOrder(team.ID, "ord_usd_lower", 699, "usd", billingtypes.OrderStatusPaid, now.Add(-time.Hour)),
		newOrder(team.ID, "ord_usd_upper", 199, "USD", billingtypes.OrderStatusPaid, now.Add(-2*time.Hour)),
		newOrder(team.ID, "ord_inr_1", 80983, "INR", billingtypes.OrderStatusPaid, now.Add(-3*time.Hour)),
		newOrder(team.ID, "ord_inr_2", 50000, "inr", billingtypes.OrderStatusPaid, now.AddDate(0, -1, 0)),
		newOrder(team.ID, "ord_inr_3", 50000, "INR", billingtypes.OrderStatusPaid, now.AddDate(0, -8, 0)),
	}
	require.NoError(t, db.Create(&orders).Error)

	ov, err := svc.Overview(context.Background(), now)
	require.NoError(t, err)

	assert.Equal(t, "USD", ov.Currency)
	assert.Equal(t, int64(898), ov.TotalRevenueCents)
	assert.Equal(t, int64(898), ov.RevenueThisMonthCents)
	assert.Equal(t, int64(898), ov.RevenueTrend[5].Total)
	assert.Zero(t, ov.RevenueLastMonthCents)
	assert.Zero(t, ov.RevenueTrend[4].Total)
	require.Len(t, ov.RecentPayments, len(orders))
	for i, order := range orders {
		assert.Equal(t, strings.ToUpper(order.Currency), ov.RecentPayments[i].Currency)
		assert.Equal(t, order.Total, ov.RecentPayments[i].Total)
	}
}

func TestOverview_RecoversOnlyUnambiguousInvitedTrialPlans(t *testing.T) {
	db := setupOverviewDB(t)
	svc := NewService(repositories.NewRegistry(db))
	svc.SetPlans(billingmodels.PlansFromConfig("", "prod_compact", "prod_turbo"))
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(30 * 24 * time.Hour)

	for _, id := range []string{"legacy", "ambiguous", "provider", "explicit", "pending", "different-end", "organisation", "foreign"} {
		user := authmodels.User{Name: id, Email: id + "@example.test"}
		require.NoError(t, db.Create(&user).Error)
		team := authmodels.Team{UserID: user.ID, Name: id, PersonalTeam: id != "organisation"}
		require.NoError(t, db.Create(&team).Error)

		invite := seedInvitation(t, db, func(p *authmodels.PlatformInvitation) {
			p.Email, p.PlanID, p.TrialEndsAt = strings.ToUpper(user.Email), "compact", end
			if id == "foreign" {
				p.Email = "another-owner@example.test"
			}
			if id != "pending" {
				p.AcceptedAt = &now
			}
		})
		if id == "ambiguous" {
			seedInvitation(t, db, func(p *authmodels.PlatformInvitation) {
				p.Email, p.PlanID, p.TrialEndsAt, p.AcceptedAt = invite.Email, "turbo", end, &now
			})
		}
		sub := billingmodels.Subscription{
			BillableID: team.ID, BillableType: billingmodels.BillableTypeTeam,
			Type: "default", ProviderSubscriptionID: "trial:" + team.ID,
			Status: billingtypes.SubscriptionStatusOnTrial, TrialEndsAt: &end,
		}
		switch id {
		case "provider":
			sub.ProviderSubscriptionID = "polar-subscription"
		case "explicit":
			sub.ProductID = "prod_turbo"
		case "different-end":
			sub.TrialEndsAt = ptrTime(end.Add(time.Hour))
		}
		require.NoError(t, db.Create(&sub).Error)
	}

	overview, err := svc.Overview(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, overview.ActiveSubscriptions)
	assert.EqualValues(t, 8, overview.TrialSubscriptions)
	assert.EqualValues(t, 2699, overview.MRRCents)
	assert.Equal(t, []staffdto.OverviewPlan{
		{PlanID: "compact", Name: "Compact Plan", Subscriptions: 1, MRRCents: 699},
		{PlanID: "turbo", Name: "Turbo Plan", Subscriptions: 1, MRRCents: 2000},
		{PlanID: "other", Name: "Other", Subscriptions: 6},
	}, overview.PlanBreakdown)
}

func TestOverview_PlanMixAttentionUsersAndPlatform(t *testing.T) {
	db := setupOverviewDB(t)
	svc := NewService(repositories.NewRegistry(db))
	// Compact has no product id configured, so it is left out of the mix.
	svc.SetPlans(billingmodels.PlansFromConfig("prod_hobby", "", "prod_turbo"))

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	sub := func(id, product string, status billingtypes.SubscriptionStatus, trialEndsAt *time.Time) billingmodels.Subscription {
		return billingmodels.Subscription{
			BillableType:           billingmodels.BillableTypeTeam,
			BillableID:             "team_" + id,
			Type:                   "default",
			ProviderSubscriptionID: id,
			Status:                 status,
			ProductID:              product,
			TrialEndsAt:            trialEndsAt,
		}
	}
	require.NoError(t, db.Create(&[]billingmodels.Subscription{
		sub("sub_hobby", "prod_hobby", billingtypes.SubscriptionStatusActive, nil),
		sub("sub_turbo_trial", "prod_turbo", billingtypes.SubscriptionStatusOnTrial, ptrTime(now.Add(3*24*time.Hour))),
		sub("sub_turbo_later", "prod_turbo", billingtypes.SubscriptionStatusOnTrial, ptrTime(now.Add(10*24*time.Hour))),
		sub("sub_legacy", "prod_legacy", billingtypes.SubscriptionStatusActive, nil),
		sub("sub_expired_trial", "prod_turbo", billingtypes.SubscriptionStatusOnTrial, ptrTime(now.Add(-time.Hour))),
		sub("sub_ending_now", "prod_turbo", billingtypes.SubscriptionStatusOnTrial, &now),
		sub("sub_undated_trial", "prod_turbo", billingtypes.SubscriptionStatusOnTrial, nil),
		sub("sub_past_due", "prod_hobby", billingtypes.SubscriptionStatusPastDue, nil),
		sub("sub_unpaid", "prod_hobby", billingtypes.SubscriptionStatusUnpaid, nil),
	}).Error)

	user := func(id, name string, createdAt time.Time) authmodels.User {
		return authmodels.User{
			BaseModel: basemodels.BaseModel{ID: id, CreatedAt: &createdAt},
			Name:      name,
			Email:     id + "@example.test",
		}
	}
	require.NoError(t, db.Create(&[]authmodels.User{
		user("u_this_month", "Maya", now.Add(-24*time.Hour)),
		user("u_last_month", "Daniel", time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)),
		user("u_old", "Priya", time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)),
	}).Error)

	recently := now.Add(-2 * 24 * time.Hour)
	longAgo := now.Add(-10 * 24 * time.Hour)
	server := func(id string, status servertypes.ServerStatus, updatedAt time.Time, archived bool) servermodels.Server {
		created := updatedAt
		srv := servermodels.Server{
			BaseModel: basemodels.BaseModel{ID: id, CreatedAt: &created, UpdatedAt: &updatedAt},
			Name:      id,
			Status:    status,
		}
		if archived {
			srv.ArchivedAt = &updatedAt
		}
		return srv
	}
	require.NoError(t, db.Create(&[]servermodels.Server{
		server("srv_running", servertypes.ServerStatusRunning, longAgo, false),
		server("srv_provisioning", servertypes.ServerStatusProvisioning, recently, false),
		server("srv_awaiting", servertypes.ServerStatusAwaitingConnection, recently, false),
		server("srv_failed_recent", servertypes.ServerStatusFailed, recently, false),
		server("srv_failed_old", servertypes.ServerStatusFailed, longAgo, false),
		server("srv_archived", servertypes.ServerStatusStopped, recently, true),
	}).Error)

	for i, createdAt := range []time.Time{recently, longAgo} {
		site := sitemodels.Site{BaseModel: basemodels.BaseModel{ID: []string{"site_a", "site_b"}[i], CreatedAt: &createdAt}}
		site.ServerID = "srv_running"
		site.TeamID = "team_a"
		require.NoError(t, db.Create(&site).Error)

		deployment := sitemodels.Deployment{
			BaseModel: basemodels.BaseModel{ID: []string{"dep_recent", "dep_old"}[i], CreatedAt: &createdAt, UpdatedAt: &createdAt},
			Status:    sitetypes.DeploymentStatusFinished,
		}
		deployment.SiteID = site.ID
		deployment.TeamID = site.TeamID
		require.NoError(t, db.Create(&deployment).Error)
	}

	ov, err := svc.Overview(context.Background(), now)
	require.NoError(t, err)

	hobby, turbo := billingmodels.PlansFromConfig("", "", "")[0], billingmodels.PlansFromConfig("", "", "")[2]
	assert.Equal(t, []staffdto.OverviewPlan{
		{PlanID: "hobby", Name: hobby.Name, Subscriptions: 1, MRRCents: hobby.MonthlyPricing},
		{PlanID: "turbo", Name: turbo.Name, Subscriptions: 2, MRRCents: 2 * turbo.MonthlyPricing},
		{PlanID: "other", Name: "Other", Subscriptions: 1},
	}, ov.PlanBreakdown)
	assert.Equal(t, hobby.MonthlyPricing+2*turbo.MonthlyPricing, ov.MRRCents)

	assert.Equal(t, int64(2), ov.TrialSubscriptions)
	assert.Equal(t, int64(2), ov.PastDueSubscriptions)
	assert.Equal(t, int64(1), ov.TrialsEndingSoon)

	assert.Equal(t, int64(3), ov.TotalUsers)
	assert.Equal(t, int64(1), ov.NewUsersThisMonth)
	assert.Equal(t, int64(1), ov.NewUsersLastMonth)
	assert.Equal(t, []staffdto.CountMonth{
		{Month: "2026-01"}, {Month: "2026-02"}, {Month: "2026-03", Count: 1},
		{Month: "2026-04"}, {Month: "2026-05", Count: 1}, {Month: "2026-06", Count: 1},
	}, ov.SignupTrend)
	require.Len(t, ov.RecentSignups, 3)
	assert.Equal(t, "Maya", ov.RecentSignups[0].Name)
	assert.Equal(t, "u_this_month@example.test", ov.RecentSignups[0].Email)
	assert.Equal(t, "Priya", ov.RecentSignups[2].Name)

	assert.Equal(t, staffdto.OverviewPlatform{
		Servers:             5,
		ServersRunning:      1,
		ServersProvisioning: 2,
		ServersFailed:       2,
		Sites:               2,
		Deployments7d:       1,
		Failures7d:          1,
	}, ov.Platform)
}

// The overview gathers many independent figures; the first query that fails
// is reported instead of a partly filled dashboard.
func TestOverview_ReportsAFailedQuery(t *testing.T) {
	for _, tt := range []struct {
		name  string
		table any
	}{
		{"recent signups", &authmodels.User{}},
		{"service installation failures", &servermodels.Task{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupOverviewDB(t)
			svc := NewService(repositories.NewRegistry(db))
			require.NoError(t, db.Migrator().DropTable(tt.table))

			ov, err := svc.Overview(context.Background(), time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
			require.Error(t, err)
			assert.Nil(t, ov)
		})
	}
}

func newOrder(teamID, providerID string, total int64, currency string, status billingtypes.OrderStatus, orderedAt time.Time) billingmodels.Order {
	return billingmodels.Order{
		BillableType:    billingmodels.BillableTypeTeam,
		BillableID:      teamID,
		Provider:        billingmodels.ProviderPolar,
		ProviderOrderID: providerID,
		CustomerID:      "cus_test",
		Identifier:      providerID,
		ProductID:       "prod_x",
		VariantID:       "var_x",
		Currency:        currency,
		Total:           total,
		Status:          status,
		OrderedAt:       orderedAt,
	}
}
