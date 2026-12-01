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
			// Let the target account create and remove its own private file. The
			// SSH login may be the provider's sudo user instead of root.
			builder.WriteString("printf '%s' " + taskrunner.ShellQuote(base64.StdEncoding.EncodeToString([]byte(script.Content))) +
				" | sudo -n -H -u " + taskrunner.ShellQuote(user) +
				" -- env DEBIAN_FRONTEND=noninteractive bash -e -o pipefail -c " + taskrunner.ShellQuote(`cd -- "$HOME"
setup_file=$(mktemp /tmp/launch-setup.XXXXXXXX)
trap 'rm -f -- "$setup_file"' EXIT
base64 --decode > "$setup_file"
bash -e -o pipefail "$setup_file" </dev/null`) + "\n")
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
