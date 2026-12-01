package migrations

import (
	"time"

	"gorm.io/gorm"
)

func init() {
	Register(Migration{
		ID:        "0079_12_01_000000_add_firewall_rule_is_managed",
		Name:      "Identify Launchctl-managed SSH firewall rules",
		Timestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Up:        addFirewallRuleIsManaged,
	})
}

func addFirewallRuleIsManaged(db *gorm.DB) error {
	if db.Migrator().HasColumn("firewall_rules", "is_managed") {
		return nil
	}
	return db.Exec("ALTER TABLE firewall_rules ADD COLUMN is_managed BOOLEAN NOT NULL DEFAULT FALSE").Error
}
