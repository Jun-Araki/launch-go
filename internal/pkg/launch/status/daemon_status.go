package status

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

const CheckDaemonStatusTaskType = "common:check_daemon_status"

const daemonStatusScript = `set -euo pipefail

# supervisorctl exits 3 when it successfully reports at least one process in a
# non-running state. That is health data, not a failure of this status check.
# Preserve genuine supervisor errors while allowing the parser to report
# stopped/FATAL workers to the caller.
for attempt in {1..12}; do
    set +e
    supervisor_output=$(supervisorctl status 2>&1)
    supervisor_exit=$?
    set -e

    if [ "$supervisor_exit" -ne 0 ] && [ "$supervisor_exit" -ne 3 ]; then
        printf '%s\n' "$supervisor_output" >&2
        exit "$supervisor_exit"
    fi
    if [ -z "${startup_program:-}" ] || [ "$attempt" -eq 12 ]; then
        break
    fi

    # Wait through Supervisor's start window and retries before persisting the
    # status. Stop waiting once this program is running or a process is FATAL.
    if awk -v program="$startup_program" -v expected="$startup_processes" '
        $1 == program || index($1, program ":") == 1 {
            running += ($2 == "RUNNING")
            fatal += ($2 == "FATAL")
        }
        END { exit !(running >= expected || fatal > 0) }
    ' <<< "$supervisor_output"; then
        break
    fi
    sleep 1
done

# Parse the captured supervisor output.
while read -r line; do
    if [ -z "$line" ]; then
        continue
    fi

    # Parse the line: program_name STATUS description
    # Example: daemon-01jvcrnjtmqpxgjasd485tjqym:daemon-01jvcrnjtmqpxgjasd485tjqym_00   RUNNING   pid 12345, uptime 2:30:15
    # Or: 01jvcrnjtmqpxgjasd485tjqym:01jvcrnjtmqpxgjasd485tjqym_00   RUNNING   pid 12345, uptime 2:30:15

    # Extract program name (first field before spaces)
    program_name=$(echo "$line" | awk '{print $1}')

    # Extract daemon ID from program name (format: {id}:{id}_00 or daemon-{id}:daemon-{id}_00)
    # The ID is everything before the colon
    daemon_id=$(echo "$program_name" | cut -d':' -f1)

    # Extract status (RUNNING, STOPPED, STARTING, FATAL, etc.)
    status=$(echo "$line" | awk '{print $2}')

    # Extract description (everything after status)
    description=$(echo "$line" | sed 's/^[^ ]*[ ]*[^ ]*[ ]*//')

    # Extract PID if running
    pid=""
    uptime_seconds=0
    error=""

    if [ "$status" = "RUNNING" ]; then
        # Description format: pid 12345, uptime 2:30:15
        pid=$(printf '%s\n' "$description" | sed -n 's/.*pid \([0-9][0-9]*\).*/\1/p')

        # Parse uptime (format: H:MM:SS or D days, H:MM:SS or D day, H:MM:SS)
        uptime_str=$(printf '%s\n' "$description" | sed -n 's/.*uptime //p')
        uptime_str=${uptime_str:-0:0:0}

        # Convert uptime to seconds
        # Handle "X day(s), H:MM:SS" format
        if [[ "$uptime_str" =~ ([0-9]+)\ day.*,\ *([0-9]+):([0-9]+):([0-9]+) ]]; then
            days=${BASH_REMATCH[1]}
            hours=${BASH_REMATCH[2]}
            mins=${BASH_REMATCH[3]}
            secs=${BASH_REMATCH[4]}
            uptime_seconds=$((10#$days * 86400 + 10#$hours * 3600 + 10#$mins * 60 + 10#$secs))
        # Handle "H:MM:SS" format
        elif [[ "$uptime_str" =~ ^([0-9]+):([0-9]+):([0-9]+)$ ]]; then
            hours=${BASH_REMATCH[1]}
            mins=${BASH_REMATCH[2]}
            secs=${BASH_REMATCH[3]}
            uptime_seconds=$((10#$hours * 3600 + 10#$mins * 60 + 10#$secs))
        fi
    else
        # For non-running states, description might contain error info
        error=$(echo "$description" | sed 's/^[ ]*//')
    fi

    # Escape special characters for JSON
    description_escaped=$(echo "$description" | sed 's/"/\\"/g' | sed 's/\\/\\\\/g')
    error_escaped=$(echo "$error" | sed 's/"/\\"/g' | sed 's/\\/\\\\/g')

    # Output JSON (one per line)
    printf '{"daemon_id":"%s","status":"%s","pid":"%s","uptime_seconds":%d,"description":"%s","error":"%s"}\n' \
        "$daemon_id" "$status" "$pid" "$uptime_seconds" "$description_escaped" "$error_escaped"
done <<< "$supervisor_output"

echo "===STATUS_CHECK_COMPLETE==="`

// CheckDaemonStatus creates a task to check the status of all supervisor daemons.
// The output is JSON lines that can be parsed with ParseDaemonStatusOutput.
func CheckDaemonStatus() *taskrunner.BaseTask {
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Check Daemon Status"),
		taskrunner.WithScript("#!/bin/bash\n"+daemonStatusScript),
		taskrunner.WithTimeoutSeconds(60),
	)
}

// CheckDaemonStartup waits briefly for the configured processes to reach a settled state.
func CheckDaemonStartup(program string, processes int) *taskrunner.BaseTask {
	script := fmt.Sprintf("#!/bin/bash\nstartup_program=%s\nstartup_processes=%d\n", taskrunner.ShellQuote(program), max(1, processes))
	return taskrunner.NewBaseTask(
		taskrunner.WithName("Check Worker Startup"),
		taskrunner.WithScript(script+daemonStatusScript),
		taskrunner.WithTimeoutSeconds(30),
	)
}

// DaemonStatus represents a single daemon's status from supervisorctl
type DaemonStatus struct {
	DaemonID      string `json:"daemon_id"`
	Status        string `json:"status"`
	PID           string `json:"pid"`
	UptimeSeconds int    `json:"uptime_seconds"`
	Description   string `json:"description"`
	Error         string `json:"error"`
}

// ParseDaemonStatusOutput parses the JSON output from CheckDaemonStatus task
func ParseDaemonStatusOutput(output string) []DaemonStatus {
	var results []DaemonStatus

	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines and the completion marker
		if line == "" || line == "===STATUS_CHECK_COMPLETE===" {
			continue
		}

		// Try to parse as JSON
		if strings.HasPrefix(line, "{") {
			var status DaemonStatus
			if err := json.Unmarshal([]byte(line), &status); err == nil {
				results = append(results, status)
			}
		}
	}

	return results
}

// FormatDaemonUptime converts seconds to a human-readable uptime string for daemon status.
// Returns verbose format like "1 day, 2 hours" instead of compact "1d 2h".
func FormatDaemonUptime(seconds int) string {
	if seconds <= 0 {
		return ""
	}

	days := seconds / 86400
	hours := (seconds % 86400) / 3600
	minutes := (seconds % 3600) / 60
	secs := seconds % 60

	var parts []string
	if days > 0 {
		if days == 1 {
			parts = append(parts, "1 day")
		} else {
			parts = append(parts, fmt.Sprintf("%d days", days))
		}
	}
	if hours > 0 {
		if hours == 1 {
			parts = append(parts, "1 hour")
		} else {
			parts = append(parts, fmt.Sprintf("%d hours", hours))
		}
	}
	if minutes > 0 {
		if minutes == 1 {
			parts = append(parts, "1 minute")
		} else {
			parts = append(parts, fmt.Sprintf("%d minutes", minutes))
		}
	}
	if secs > 0 && len(parts) < 2 {
		// Only show seconds if we have less than 2 parts (for brevity)
		if secs == 1 {
			parts = append(parts, "1 second")
		} else {
			parts = append(parts, fmt.Sprintf("%d seconds", secs))
		}
	}

	if len(parts) == 0 {
		return "0 seconds"
	}

	return strings.Join(parts, ", ")
}
