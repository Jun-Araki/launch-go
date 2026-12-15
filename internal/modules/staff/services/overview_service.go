package services

import (
	"context"
	"strings"
	"time"

	authmodels "github.com/kkz6/launch-go/internal/modules/auth/models"
	billingmodels "github.com/kkz6/launch-go/internal/modules/billing/models"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	sitemodels "github.com/kkz6/launch-go/internal/modules/site/models"
	staffdto "github.com/kkz6/launch-go/internal/modules/staff/dto"
	"gorm.io/gorm"
)

const (
	overviewRecentPaymentsLimit = 10
	overviewRecentSignupsLimit  = 6
	overviewTrendMonths         = 6
	// overviewAttentionWindow is how far ahead trial endings, and how far back
	// deployments and failures, are counted.
	overviewAttentionWindow = 7 * 24 * time.Hour
	// otherPlanID groups subscriptions whose product matches no configured plan.
	otherPlanID      = "other"
	overviewCurrency = "USD"
)

// SetPlans injects the plan catalogue, with Polar product ids from config,
// used to price MRR and group subscriptions by plan. Plans without a product
// id are skipped. Without any plans MRR is 0.
func (s *Service) SetPlans(plans []billingmodels.Plan) {
	s.plans = make([]billingmodels.Plan, 0, len(plans))
	for _, plan := range plans {
		if plan.MonthlyID != "" {
			s.plans = append(s.plans, plan)
		}
	}
}

// tally gathers many independent figures and keeps the first query error, so
// the overview checks for failure once rather than after every query.
type tally struct{ err error }

// do runs fn unless an earlier step failed.
func (t *tally) do(fn func() error) {
	if t.err == nil {
		t.err = fn()
	}
}

// count runs a count query unless an earlier step failed.
func (t *tally) count(query *gorm.DB) int64 {
	var n int64
	t.do(func() error { return query.Count(&n).Error })
	return n
}

// Overview computes the revenue/MRR dashboard from existing billing data.
// `now` is injected so month-boundary math is testable; the handler passes
// time.Now(). Month boundaries are derived from now's location: the first
// instant of the current month, the previous month, and the six-month trend
// window. The "this month" window is [startThisMonth, now]; "last month" is
// [startLastMonth, startThisMonth).
func (s *Service) Overview(ctx context.Context, now time.Time) (*staffdto.AdminOverview, error) {
	startThisMonth := startOfMonth(now)
	startLastMonth := startThisMonth.AddDate(0, -1, 0)

	overview := &staffdto.AdminOverview{
		Currency:       overviewCurrency,
		RecentPayments: []staffdto.RecentPayment{},
		RevenueTrend:   []staffdto.RevenueMonth{},
		PlanBreakdown:  []staffdto.OverviewPlan{},
		SignupTrend:    []staffdto.CountMonth{},
		RecentSignups:  []staffdto.RecentSignup{},
	}

	if err := s.populateSubscriptionCounts(ctx, overview, now, startThisMonth); err != nil {
		return nil, err
	}

	if err := s.populateRevenue(ctx, overview, now, startThisMonth, startLastMonth); err != nil {
		return nil, err
	}

	if err := s.populateRecentPayments(ctx, overview); err != nil {
		return nil, err
	}

	if err := s.populateRevenueTrend(ctx, overview, startThisMonth); err != nil {
		return nil, err
	}

	t := &tally{}
	t.do(func() error { return s.populatePlanMix(ctx, overview, now) })
	s.populateAttention(ctx, t, overview, now)
	s.populateUsers(ctx, t, overview, startThisMonth, startLastMonth)
	s.populatePlatform(ctx, t, overview, now)
	if t.err != nil {
		return nil, t.err
	}

	return overview, nil
}

// populatePlanMix prices every active and trialing team subscription by its
// plan, giving MRR and the per-plan breakdown. Configured plans are listed in
// catalogue order even when empty. Products that match no plan are grouped as
// "other" and add nothing to MRR.
func (s *Service) populatePlanMix(ctx context.Context, overview *staffdto.AdminOverview, now time.Time) error {
	groups, err := s.repos.OverviewPlanCounts(ctx, now)
	if err != nil {
		return err
	}

	breakdown := make([]staffdto.OverviewPlan, 0, len(s.plans)+1)
	byProduct := make(map[string]int, len(s.plans))
	byPlan := make(map[string]int, len(s.plans))
	for i, plan := range s.plans {
		byProduct[plan.MonthlyID] = i
		byPlan[plan.ID] = i
		breakdown = append(breakdown, staffdto.OverviewPlan{PlanID: plan.ID, Name: plan.Name})
	}

	other := staffdto.OverviewPlan{PlanID: otherPlanID, Name: "Other"}
	for _, group := range groups {
		i, known := byProduct[group.ProductID]
		if group.InvitedPlanID != "" {
			i, known = byPlan[group.InvitedPlanID]
		}
		if !known {
			other.Subscriptions += group.Count
			continue
		}
		revenue := s.plans[i].MonthlyPricing * group.Count
		breakdown[i].Subscriptions += group.Count
		breakdown[i].MRRCents += revenue
		overview.MRRCents += revenue
	}
	if other.Subscriptions > 0 {
		breakdown = append(breakdown, other)
	}

	overview.PlanBreakdown = breakdown
	return nil
}

// populateAttention counts subscriptions that need follow-up: payments past
// due, and trials that end within the attention window.
func (s *Service) populateAttention(ctx context.Context, t *tally, overview *staffdto.AdminOverview, now time.Time) {
	subscriptions := func() *gorm.DB {
		return s.repos.DB().WithContext(ctx).
			Model(&billingmodels.Subscription{}).
			Where("billable_type IN ?", billingmodels.TeamBillableTypes())
	}

	overview.PastDueSubscriptions = t.count(subscriptions().Where("status IN ?",
		[]billingtypes.SubscriptionStatus{
			billingtypes.SubscriptionStatusPastDue,
			billingtypes.SubscriptionStatusUnpaid,
		}))
	overview.TrialsEndingSoon = t.count(subscriptions().Where(
		"status = ? AND trial_ends_at > ? AND trial_ends_at <= ?",
		billingtypes.SubscriptionStatusOnTrial, now, now.Add(overviewAttentionWindow)))
}

// populateUsers fills the user totals, the six-month sign-up trend, and the
// newest accounts.
func (s *Service) populateUsers(ctx context.Context, t *tally, overview *staffdto.AdminOverview, startThisMonth, startLastMonth time.Time) {
	users := func() *gorm.DB {
		return s.repos.DB().WithContext(ctx).Model(&authmodels.User{})
	}

	overview.TotalUsers = t.count(users())
	overview.NewUsersThisMonth = t.count(users().Where("created_at >= ?", startThisMonth))
	overview.NewUsersLastMonth = t.count(users().Where("created_at >= ? AND created_at < ?", startLastMonth, startThisMonth))

	for i := overviewTrendMonths - 1; i >= 0; i-- {
		monthStart := startThisMonth.AddDate(0, -i, 0)
		overview.SignupTrend = append(overview.SignupTrend, staffdto.CountMonth{
			Month: monthStart.Format("2006-01"),
			Count: t.count(users().Where("created_at >= ? AND created_at < ?", monthStart, monthStart.AddDate(0, 1, 0))),
		})
	}

	var recent []authmodels.User
	t.do(func() error {
		return users().Order("created_at DESC").Limit(overviewRecentSignupsLimit).Find(&recent).Error
	})
	for i := range recent {
		overview.RecentSignups = append(overview.RecentSignups, staffdto.RecentSignup{
			ID:        recent[i].ID,
			Name:      recent[i].Name,
			Email:     recent[i].Email,
			CreatedAt: recent[i].CreatedAt,
		})
	}
}

// serverProvisioningStatuses are the states of a server that is still being
// set up.
var serverProvisioningStatuses = []servertypes.ServerStatus{
	servertypes.ServerStatusNew,
	servertypes.ServerStatusStarting,
	servertypes.ServerStatusProvisioning,
	servertypes.ServerStatusAwaitingConnection,
}

// populatePlatform summarises servers by status, sites, and the deployments
// and failures of the past week. Failures reuse the Failures tab's rules so the
// two never disagree.
func (s *Service) populatePlatform(ctx context.Context, t *tally, overview *staffdto.AdminOverview, now time.Time) {
	since := now.Add(-overviewAttentionWindow)
	db := s.repos.DB().WithContext(ctx)
	servers := func() *gorm.DB {
		return db.Model(&servermodels.Server{}).
			Where("archived_at IS NULL AND status <> ?", servertypes.ServerStatusArchived)
	}

	platform := &overview.Platform
	t.do(func() error {
		var err error
		platform.Failures7d, err = s.repos.CountFailuresBetween(ctx, since, now)
		return err
	})
	platform.Servers = t.count(servers())
	platform.ServersRunning = t.count(servers().Where("status = ?", servertypes.ServerStatusRunning))
	platform.ServersProvisioning = t.count(servers().Where("status IN ?", serverProvisioningStatuses))
	platform.ServersFailed = t.count(servers().Where("status = ?", servertypes.ServerStatusFailed))
	platform.Sites = t.count(db.Model(&sitemodels.Site{}))
	platform.Deployments7d = t.count(db.Model(&sitemodels.Deployment{}).Where("created_at BETWEEN ? AND ?", since, now))
}

// populateSubscriptionCounts fills the active/trial/new-MTD/cancelled-MTD
// counts. Active = status active. Trial = status on_trial with a future
// trial_ends_at. New MTD = created this month. Cancelled MTD = status cancelled
// with updated_at this month.
func (s *Service) populateSubscriptionCounts(ctx context.Context, overview *staffdto.AdminOverview, now, startThisMonth time.Time) error {
	teamTypes := billingmodels.TeamBillableTypes()

	countSubs := func(query string, args ...any) (int64, error) {
		var count int64
		err := s.repos.DB().WithContext(ctx).
			Model(&billingmodels.Subscription{}).
			Where("billable_type IN ?", teamTypes).
			Where(query, args...).
			Count(&count).Error
		return count, err
	}

	active, err := countSubs("status = ?", billingtypes.SubscriptionStatusActive)
	if err != nil {
		return err
	}
	overview.ActiveSubscriptions = active

	trial, err := countSubs("status = ? AND trial_ends_at > ?", billingtypes.SubscriptionStatusOnTrial, now)
	if err != nil {
		return err
	}
	overview.TrialSubscriptions = trial

	newMTD, err := countSubs("created_at >= ?", startThisMonth)
	if err != nil {
		return err
	}
	overview.NewSubscriptionsMTD = newMTD

	cancelledMTD, err := countSubs("status = ? AND updated_at >= ?", billingtypes.SubscriptionStatusCancelled, startThisMonth)
	if err != nil {
		return err
	}
	overview.CancelledMTD = cancelledMTD

	return nil
}

// populateRevenue fills total/this-month/last-month paid revenue.
func (s *Service) populateRevenue(ctx context.Context, overview *staffdto.AdminOverview, now, startThisMonth, startLastMonth time.Time) error {
	total, err := s.sumPaidOrders(ctx, nil, time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	overview.TotalRevenueCents = total

	thisMonth, err := s.sumPaidOrders(ctx, &startThisMonth, startThisMonth, now)
	if err != nil {
		return err
	}
	overview.RevenueThisMonthCents = thisMonth

	lastMonth, err := s.sumPaidOrders(ctx, &startLastMonth, startLastMonth, startThisMonth)
	if err != nil {
		return err
	}
	overview.RevenueLastMonthCents = lastMonth

	return nil
}

func (s *Service) paidOrders(ctx context.Context) *gorm.DB {
	return s.repos.DB().WithContext(ctx).
		Model(&billingmodels.Order{}).
		Where("status = ? AND billable_type IN ?", billingtypes.OrderStatusPaid, billingmodels.TeamBillableTypes())
}

// sumPaidOrders sums Total over paid orders. When `window` is nil it sums all
// paid orders; otherwise it sums orders with ordered_at in [from, to).
func (s *Service) sumPaidOrders(ctx context.Context, window *time.Time, from, to time.Time) (int64, error) {
	query := s.paidOrders(ctx).Where("UPPER(currency) = ?", overviewCurrency)

	if window != nil {
		query = query.Where("ordered_at >= ? AND ordered_at < ?", from, to)
	}

	var total int64
	if err := query.Select("COALESCE(SUM(total), 0)").Scan(&total).Error; err != nil {
		return 0, err
	}

	return total, nil
}

// populateRecentPayments loads the latest paid orders and resolves team names.
func (s *Service) populateRecentPayments(ctx context.Context, overview *staffdto.AdminOverview) error {
	var orders []billingmodels.Order
	err := s.paidOrders(ctx).
		Order("ordered_at DESC").
		Limit(overviewRecentPaymentsLimit).
		Find(&orders).Error
	if err != nil {
		return err
	}

	if len(orders) == 0 {
		return nil
	}

	teamIDs := make([]string, 0, len(orders))
	for i := range orders {
		teamIDs = append(teamIDs, orders[i].BillableID)
	}

	teamNames, err := s.teamNamesByID(ctx, teamIDs)
	if err != nil {
		return err
	}

	payments := make([]staffdto.RecentPayment, 0, len(orders))
	for i := range orders {
		order := orders[i]
		orderedAt := order.OrderedAt
		payments = append(payments, staffdto.RecentPayment{
			TeamID:    order.BillableID,
			TeamName:  teamNames[order.BillableID],
			Total:     order.Total,
			Currency:  strings.ToUpper(order.Currency),
			OrderedAt: &orderedAt,
		})
	}

	overview.RecentPayments = payments
	return nil
}

// teamNamesByID resolves team display names for the given ids in one query.
func (s *Service) teamNamesByID(ctx context.Context, teamIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(teamIDs))
	if len(teamIDs) == 0 {
		return names, nil
	}

	var teams []authmodels.Team
	err := s.repos.DB().WithContext(ctx).
		Model(&authmodels.Team{}).
		Where("id IN ?", teamIDs).
		Find(&teams).Error
	if err != nil {
		return nil, err
	}

	for i := range teams {
		names[teams[i].ID] = teams[i].Name
	}

	return names, nil
}

// populateRevenueTrend builds the last six months of paid revenue ascending,
// each bucket labelled "YYYY-MM".
func (s *Service) populateRevenueTrend(ctx context.Context, overview *staffdto.AdminOverview, startThisMonth time.Time) error {
	trend := make([]staffdto.RevenueMonth, 0, overviewTrendMonths)

	for i := overviewTrendMonths - 1; i >= 0; i-- {
		monthStart := startThisMonth.AddDate(0, -i, 0)
		monthEnd := monthStart.AddDate(0, 1, 0)

		total, err := s.sumPaidOrders(ctx, &monthStart, monthStart, monthEnd)
		if err != nil {
			return err
		}

		trend = append(trend, staffdto.RevenueMonth{
			Month: monthStart.Format("2006-01"),
			Total: total,
		})
	}

	overview.RevenueTrend = trend
	return nil
}

// startOfMonth returns the first instant of now's calendar month, preserving
// the location.
func startOfMonth(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
}
