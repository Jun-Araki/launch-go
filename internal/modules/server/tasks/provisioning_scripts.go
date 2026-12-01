package tasks

import (
	"encoding/base64"
	"slices"
	"strings"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/markers"
)

// appendProvisioningScripts keeps each setup step in a separate Bash process:
// exit, cd, variables and traps in a user script cannot change the provisioner.
// Encode the body so pasted heredoc delimiters and quoting remain literal.
func appendProvisioningScripts(builder *strings.Builder, scripts []models.ProvisioningScript, completed []string, username string, currentStep *int, totalSteps int) {
	for _, script := range scripts {
		if !slices.Contains(completed, script.StepID) {
			user := "root"
			if script.RunAs == "local" {
				user = username
			}
			builder.WriteString("\n# === Custom setup script ===\n")
			builder.WriteString("printf '%s\\n' " + taskrunner.ShellQuote(markers.FormatStatus("Running setup script: "+script.Name)) + "\n")
			builder.WriteString("(\n")
			builder.WriteString("  LAUNCH_SETUP_FILE=$(mktemp /tmp/launch-setup.XXXXXXXX)\n")
			builder.WriteString("  trap 'rm -f -- \"$LAUNCH_SETUP_FILE\"' EXIT\n")
			builder.WriteString("  printf '%s' " + taskrunner.ShellQuote(base64.StdEncoding.EncodeToString([]byte(script.Content))) + " | base64 --decode > \"$LAUNCH_SETUP_FILE\"\n")
			builder.WriteString("  chmod 600 \"$LAUNCH_SETUP_FILE\"\n")
			builder.WriteString("  chown -- " + taskrunner.ShellQuote(user) + " \"$LAUNCH_SETUP_FILE\"\n")
			// Root provisioning may be in /root. Start in the selected user's
			// home and preserve noninteractive apt behaviour across sudo.
			builder.WriteString("  sudo -H -u " + taskrunner.ShellQuote(user) + " -- env DEBIAN_FRONTEND=noninteractive bash -e -o pipefail -c 'cd -- \"$HOME\"; exec bash -e -o pipefail \"$1\"' setup \"$LAUNCH_SETUP_FILE\"\n")
			builder.WriteString(")\n")
			// A script may finish with printf rather than a newline. Markers must
			// start on their own line for the progress reader to recognise them.
			builder.WriteString("printf '\\n'\n")
			builder.WriteString(markers.BashEchoStepCompleted(script.StepID) + "\n")
		}
		*currentStep = *currentStep + 1
		builder.WriteString(markers.BashEchoProgress((*currentStep*90)/totalSteps) + "\n")
	}
}

func provisioningTimeout(scriptCount int) int {
	if scriptCount > 0 {
		return 60 * 60
	}
	return 15 * 60
}
