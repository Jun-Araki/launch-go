package dto

import "time"

// RecentPayment is a single recent paid order surfaced on the overview
// dashboard. Currency is the order's own currency; Total is in cents.
type RecentPayment struct {
	TeamID    string     `json:"team_id"`
	TeamName  string     `json:"team_name"`
	Total     int64      `json:"total"`
	Currency  string     `json:"currency"`
	OrderedAt *time.Time `json:"ordered_at,omitempty"`
}

// RevenueMonth is one bucket of the revenue trend: the paid-order total for a
// calendar month, labelled "YYYY-MM".
type RevenueMonth struct {
	Month string `json:"month"`
	Total int64  `json:"total"`
}

// CountMonth is one bucket of a monthly count trend, labelled "YYYY-MM".
type CountMonth struct {
	Month string `json:"month"`
	Count int64  `json:"count"`
}

// OverviewPlan is one plan's share of the active and trialing subscriptions.
// Subscriptions on a product that matches no configured plan are grouped under
// the plan id "other".
type OverviewPlan struct {
	PlanID        string `json:"plan_id"`
	Name          string `json:"name"`
	Subscriptions int64  `json:"subscriptions"`
	MRRCents      int64  `json:"mrr_cents"`
}

// RecentSignup is one of the newest user accounts.
type RecentSignup struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Email     string     `json:"email"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// OverviewPlatform summarises the infrastructure customers run on the
// platform. Archived servers are left out; the seven-day counts cover the week
// before the overview was computed.
type OverviewPlatform struct {
	Servers             int64 `json:"servers"`
	ServersRunning      int64 `json:"servers_running"`
	ServersProvisioning int64 `json:"servers_provisioning"`
	ServersFailed       int64 `json:"servers_failed"`
	Sites               int64 `json:"sites"`
	Deployments7d       int64 `json:"deployments_7d"`
	Failures7d          int64 `json:"failures_7d"`
}

// AdminOverview is the Stripe-like revenue/MRR dashboard payload computed from
// existing billing data. All money fields are in cents.
type AdminOverview struct {
	Currency              string           `json:"currency"`
	MRRCents              int64            `json:"mrr_cents"`
	TotalRevenueCents     int64            `json:"total_revenue_cents"`
	ActiveSubscriptions   int64            `json:"active_subscriptions"`
	TrialSubscriptions    int64            `json:"trial_subscriptions"`
	PastDueSubscriptions  int64            `json:"past_due_subscriptions"`
	TrialsEndingSoon      int64            `json:"trials_ending_soon"`
	NewSubscriptionsMTD   int64            `json:"new_subscriptions_mtd"`
	CancelledMTD          int64            `json:"cancelled_mtd"`
	RevenueThisMonthCents int64            `json:"revenue_this_month_cents"`
	RevenueLastMonthCents int64            `json:"revenue_last_month_cents"`
	RecentPayments        []RecentPayment  `json:"recent_payments"`
	RevenueTrend          []RevenueMonth   `json:"revenue_trend"`
	PlanBreakdown         []OverviewPlan   `json:"plan_breakdown"`
	TotalUsers            int64            `json:"total_users"`
	NewUsersThisMonth     int64            `json:"new_users_this_month"`
	NewUsersLastMonth     int64            `json:"new_users_last_month"`
	SignupTrend           []CountMonth     `json:"signup_trend"`
	RecentSignups         []RecentSignup   `json:"recent_signups"`
	Platform              OverviewPlatform `json:"platform"`
}
