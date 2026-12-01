package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/tests/testutil"
)

func TestManagedFirewallFlagPreservesLegacyRows(t *testing.T) {
	db := testutil.SQLite(t)
	require.NoError(t, db.Exec("CREATE TABLE firewall_rules (name TEXT, port TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO firewall_rules (name, port) VALUES ('ssh', '22')").Error)
	require.NoError(t, addFirewallRuleIsManaged(db))
	require.NoError(t, addFirewallRuleIsManaged(db))
	var managed bool
	require.NoError(t, db.Table("firewall_rules").Select("is_managed").Where("name = 'ssh'").Scan(&managed).Error)
	require.False(t, managed)
}
