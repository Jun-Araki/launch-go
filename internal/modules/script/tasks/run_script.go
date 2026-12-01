package tasks

import (
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

// RunScriptConfig holds configuration for running a script on a server
type RunScriptConfig struct {
	Name              string
	Content           string // The interpolated script content
	ElevatePrivileges bool   // The SSH login is non-root, but the selected execution user is root.
}

// RunScript creates a task to run a script on a server
func RunScript(cfg RunScriptConfig) taskrunner.Task {
	name := cfg.Name
	if name == "" {
		name = "Run Script"
	}

	content := cfg.Content
	if cfg.ElevatePrivileges {
		content = "#!/bin/bash\nexec sudo -n -- bash -c " + taskrunner.ShellQuote(content) + "\n"
	}
	return taskrunner.NewBaseTask(
		taskrunner.WithName(name),
		taskrunner.WithScript(content),
		taskrunner.WithTimeoutSeconds(3600), // 1 hour max
	)
}
