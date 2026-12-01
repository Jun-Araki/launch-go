package tasks

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBothProvisionersInstallScopedSSH(t *testing.T) {
	for _, sources := range [][]string{nil, {}, {"192.0.2.4", "2001:db8::/64"}, {"0.0.0.0/0"}, {"192.0.2.1; touch /tmp/no"}} {
		fresh := ProvisionFreshServerConfig{SSHPort: 2222, ManagementSSHSources: sources}
		docker := ProvisionDockerServerConfig{SSHPort: 2222, ManagementSSHSources: sources}
		nativeScript := renderProvisionStep(types.ProvisionStepConfigureFirewall, fresh, 0, 0)
		require.Equal(t, nativeScript, renderDockerProvisionStep(types.ProvisionStepConfigureFirewall, docker, 0, 0))
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = strings.NewReader(nativeScript)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		switch {
		case sources == nil:
			assert.Contains(t, nativeScript, "sudo ufw allow 2222")
		case len(sources) == 2:
			assert.Contains(t, nativeScript, "apply 2222 192.0.2.4/32 2001:db8::/64")
			assert.NotContains(t, nativeScript, "sudo ufw allow 2222")
		default:
			assert.Contains(t, nativeScript, "Invalid management SSH")
			assert.NotContains(t, nativeScript, "ufw allow")
			assert.NotContains(t, nativeScript, "touch /tmp/no")
		}
	}
	for _, port := range []int{-1, 80, 443, 65536} {
		assert.True(t, provisionFirewall(port, []string{"192.0.2.7"}).Invalid)
	}
}

func TestSSHFirewallTransaction(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	cmd := exec.Command(python, "-B", "provision_ssh_firewall_test.py")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
