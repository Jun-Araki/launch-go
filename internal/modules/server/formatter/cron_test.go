package formatter

import (
	"strings"
	"testing"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/stretchr/testify/require"
)

func TestCronScriptUsesManagedFileOutsideCrontab(t *testing.T) {
	cron := &models.Cron{User: "deploy", Expression: "*/5 * * * *", ScriptContent: "printf '%s\\n' \"{{server_name}}\"\necho done"}
	cron.ID = "01JCRON"
	contents := CronFileContents(cron)
	require.Contains(t, contents, "*/5 * * * * deploy /bin/bash -- '/var/lib/launchctl/cron/01JCRON.sh'")
	require.NotContains(t, contents, "printf")
	require.Equal(t, 1, strings.Count(contents, "\n"))
}
