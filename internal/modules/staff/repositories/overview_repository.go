package repositories

import (
	"context"
	"time"

	billingmodels "github.com/kkz6/launch-go/internal/modules/billing/models"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
)

type OverviewPlanCount struct {
	ProductID     string
	InvitedPlanID string
	Count         int64
}

func (r *Registry) OverviewPlanCounts(ctx context.Context, now time.Time) ([]OverviewPlanCount, error) {
	db := r.db.WithContext(ctx)
	acceptedInvites := db.Table("platform_invitations AS invites").
		Select("teams.id AS team_id, invites.trial_ends_at, MIN(invites.plan_id) AS plan_id").
		Joins("JOIN users ON LOWER(users.email) = LOWER(invites.email)").
		Joins("JOIN teams ON teams.user_id = users.id AND teams.personal_team = ?", true).
		Where("invites.accepted_at IS NOT NULL AND invites.trial_ends_at > ?", now).
		Group("teams.id, invites.trial_ends_at").
		Having("COUNT(*) = 1")

	var groups []OverviewPlanCount
	err := db.Model(&billingmodels.Subscription{}).
		Select("subscriptions.product_id, invitation.plan_id AS invited_plan_id, COUNT(*) AS count").
		Joins(`LEFT JOIN (?) AS invitation ON invitation.team_id = subscriptions.billable_id
			AND invitation.trial_ends_at = subscriptions.trial_ends_at AND subscriptions.product_id = ''
			AND subscriptions.status = ? AND subscriptions.provider_subscription_id = CONCAT('trial:', subscriptions.billable_id)`,
			acceptedInvites, billingtypes.SubscriptionStatusOnTrial).
		Where("subscriptions.billable_type IN ?", billingmodels.TeamBillableTypes()).
		Where("(subscriptions.status = ? OR (subscriptions.status = ? AND subscriptions.trial_ends_at > ?))",
			billingtypes.SubscriptionStatusActive, billingtypes.SubscriptionStatusOnTrial, now).
		Group("subscriptions.product_id, invitation.plan_id").
		Scan(&groups).Error
	return groups, err
}
