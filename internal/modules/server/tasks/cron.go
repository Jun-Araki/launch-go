package tasks

import (
	"fmt"
	"strings"

	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

const (
	UploadCronTaskType = "server:upload_cron"
	DeleteCronTaskType = "server:delete_cron"
)

type UploadCronConfig struct {
	Path              string
	Contents          string
	LogPath           string
	User              string
	ScriptPath        string
	ScriptContent     string
	ElevatePrivileges bool
}

// UploadCron installs a snapshot separately from /etc/cron.d. In particular,
// newlines, percent signs and heredoc delimiters in user scripts remain literal.
func UploadCron(config UploadCronConfig) *taskrunner.BaseTask {
	quote := taskrunner.ShellQuote
	var script strings.Builder
	script.WriteString("#!/bin/bash\nset -euo pipefail\numask 077\n")
	fmt.Fprintf(&script, "CRON_PATH=%s\nLOG_PATH=%s\nRUN_USER=%s\n", quote(config.Path), quote(config.LogPath), quote(config.User))
	script.WriteString(`# A system or provider account may lack its Launch log home on a fresh host.
# Only bootstrap the immediate child of / or /home. Create everything below
# that boundary as the scheduled account.
case "$LOG_PATH" in
    /home/"$RUN_USER"/*) log_home="/home/$RUN_USER" ;;
    /ubuntu/*) log_home=/ubuntu ;;
    *) log_home='' ;;
esac
if [ -n "$log_home" ] && [ ! -e "$log_home" ] && [ ! -L "$log_home" ]; then
    install -d -m 750 -o "$RUN_USER" -- "$log_home"
fi
runuser -u "$RUN_USER" -- sh -ec '
    umask 077
    mkdir -p -- "$(dirname -- "$1")"
    : >> "$1"
    chmod 600 "$1"
' sh "$LOG_PATH"
CRON_TEMP=$(mktemp "${CRON_PATH}.XXXXXX")
SCRIPT_TEMP=''
trap 'rm -f -- "$CRON_TEMP" ${SCRIPT_TEMP:+"$SCRIPT_TEMP"}' EXIT
`)
	if config.ScriptPath != "" && config.ScriptContent != "" {
		fmt.Fprintf(&script, "SCRIPT_PATH=%s\n", quote(config.ScriptPath))
		script.WriteString(`SCRIPT_DIR=$(dirname -- "$SCRIPT_PATH")
install -d -m 755 -o root -g root -- "$SCRIPT_DIR"
SCRIPT_TEMP=$(mktemp "${SCRIPT_PATH}.XXXXXX")
`)
		fmt.Fprintf(&script, "printf '%%s\\n' %s > \"$SCRIPT_TEMP\"\n", quote(config.ScriptContent))
		script.WriteString(`bash -n "$SCRIPT_TEMP"
chown -- "$RUN_USER" "$SCRIPT_TEMP"
chmod 400 "$SCRIPT_TEMP"
mv -f -- "$SCRIPT_TEMP" "$SCRIPT_PATH"
`)
	}
	fmt.Fprintf(&script, "printf '%%s\\n' %s > \"$CRON_TEMP\"\n", quote(strings.TrimRight(config.Contents, "\n")))
	script.WriteString("chown root:root \"$CRON_TEMP\"\nchmod 644 \"$CRON_TEMP\"\nmv -f -- \"$CRON_TEMP\" \"$CRON_PATH\"\n")
	if config.ScriptPath != "" && config.ScriptContent == "" {
		fmt.Fprintf(&script, "rm -f -- %s\n", quote(config.ScriptPath))
	}
	script.WriteString("echo \"Cron file uploaded successfully\"\n")
	contents := script.String()
	if config.ElevatePrivileges {
		contents = taskrunner.AsRootScript(contents)
	}
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Upload Cron File"),
		taskrunner.WithScript(contents),
		taskrunner.WithTimeoutSeconds(30),
	)
}

type DeleteCronConfig struct {
	Path              string
	ScriptPath        string
	ElevatePrivileges bool
}

func DeleteCron(config DeleteCronConfig) *taskrunner.BaseTask {
	script := "#!/bin/bash\nset -euo pipefail\n\nrm -f -- " + taskrunner.ShellQuote(config.Path) + "\n"
	if config.ScriptPath != "" {
		script += "rm -f -- " + taskrunner.ShellQuote(config.ScriptPath) + "\n"
	}
	script += "echo \"Cron file deleted successfully\"\n"
	if config.ElevatePrivileges {
		script = taskrunner.AsRootScript(script)
	}
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Delete Cron File"),
		taskrunner.WithScript(script),
		taskrunner.WithTimeoutSeconds(30),
	)
}
