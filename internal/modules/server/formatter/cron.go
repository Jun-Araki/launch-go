package formatter

import (
	"fmt"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"

	"github.com/kkz6/launch-go/internal/modules/server/models"
)

// CronFileContents generates the cron file contents for a cron job.
// Format: expression user command >> logfile 2>&1
func CronFileContents(cron *models.Cron) string {
	command := cron.GetCommand()
	logPath := cron.GetLogPath()
	if cron.Source() != "command" {
		command = "/bin/bash -- " + taskrunner.ShellQuote(cron.ScriptPath())
	}
	return fmt.Sprintf("%s %s %s >> %s 2>&1\n",
		cron.Expression,
		cron.User,
		command,
		taskrunner.ShellQuote(logPath),
	)
}
