package tasks

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/markers"
	"github.com/stretchr/testify/require"
)

func TestProvisioningScriptsRunInOrderAndSkipCompleted(t *testing.T) {
	scripts := []models.ProvisioningScript{
		{StepID: "setup_script_1", Name: "Previous", RunAs: "root", Content: "echo must-not-repeat"},
		{StepID: "setup_script_2", Name: `Literal $(echo injected)`, RunAs: "local", Content: "cat <<'EOF'\nbody with \"quotes\" and $dollars\nEOF\nexit 0"},
		{StepID: "setup_script_3", Name: "Last", RunAs: "root", Content: "printf final-step"},
	}
	output, err := executeSetupScriptTest(t, scripts, []string{"setup_script_1"})
	require.NoError(t, err, output)
	require.NotContains(t, output, "must-not-repeat")
	require.Contains(t, output, `Running setup script: Literal $(echo injected)`)
	require.Contains(t, output, `body with "quotes" and $dollars`)
	require.Contains(t, output, markers.FormatStepCompleted("setup_script_2"))
	require.Contains(t, output, "final-step\n"+markers.FormatStepCompleted("setup_script_3"))
	require.Contains(t, output, "as-user:launch")
	require.Contains(t, output, "as-user:root")
	require.Less(t, strings.Index(output, "body with"), strings.Index(output, "final-step"))
}

func TestProvisioningScriptFailureStopsProvisioning(t *testing.T) {
	output, err := executeSetupScriptTest(t, []models.ProvisioningScript{
		{StepID: "setup_script_1", Name: "Fails", RunAs: "root", Content: "echo failure-output\nfalse\necho hidden-failure"},
		{StepID: "setup_script_2", Name: "Never", RunAs: "root", Content: "echo must-not-run"},
	}, nil)
	require.Error(t, err)
	require.Contains(t, output, "failure-output")
	require.NotContains(t, output, "hidden-failure")
	require.NotContains(t, output, "must-not-run")
	require.NotContains(t, output, markers.FormatStepCompleted("setup_script_1"))
}

func TestSetupScriptsIntegratedAfterServicesBeforeReady(t *testing.T) {
	steps := []models.ProvisioningScript{{StepID: "setup_script_1", Name: "Install extras", RunAs: "root", Content: "echo installed"}}
	fresh := testConfig()
	fresh.SoftwareStack = []types.Software{types.SoftwarePhp83}
	fresh.SetupScripts = steps
	docker := ProvisionDockerServerConfig{Username: "launch", SetupScripts: steps}
	for name, tc := range map[string]struct{ script, lastBaseStep string }{
		"php":    {ProvisionFreshServer(fresh).Script(), markers.FormatSoftwareInstalled("php83")},
		"docker": {ProvisionDockerServer(docker).Script(), markers.FormatStepCompleted("install_traefik")},
	} {
		t.Run(name, func(t *testing.T) {
			script := tc.script
			customPosition := strings.Index(script, "# === Custom setup script ===")
			require.Positive(t, customPosition)
			require.Positive(t, strings.Index(script, tc.lastBaseStep))
			require.Less(t, strings.Index(script, tc.lastBaseStep), customPosition)
			require.Less(t, customPosition, strings.Index(script, "# === Final Cleanup ==="))
			check := exec.Command("bash", "-n")
			check.Stdin = strings.NewReader(script)
			output, err := check.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
	require.Equal(t, time.Hour, ProvisionFreshServer(fresh).Timeout())
	require.Equal(t, time.Hour, ProvisionDockerServer(docker).Timeout())
	require.Equal(t, 15*time.Minute, ProvisionFreshServer(testConfig()).Timeout())
}

func executeSetupScriptTest(t *testing.T, scripts []models.ProvisioningScript, completed []string) (string, error) {
	t.Helper()
	var builder strings.Builder
	// Stub privilege changes; run the real Bash subprocess and temporary-file
	// lifecycle so quoting, exit handling and stdin content are exercised.
	builder.WriteString(`set -euo pipefail
chown() { :; }
sudo() {
  printf 'as-user:%s\n' "$3"
  shift 4
  "$@"
}
`)
	currentStep := 0
	appendProvisioningScripts(&builder, scripts, completed, "launch", &currentStep, len(scripts))
	cmd := exec.Command("bash")
	cmd.Stdin = strings.NewReader(builder.String())
	output, err := cmd.CombinedOutput()
	return string(output), err
}
