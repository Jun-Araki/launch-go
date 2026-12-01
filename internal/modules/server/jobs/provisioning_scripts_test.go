package jobs

import (
	"testing"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/stretchr/testify/require"
)

func TestProvisioningScriptsUseCurrentHostVariablesWithoutMutatingSnapshot(t *testing.T) {
	ip, username := "203.0.113.5", "launch"
	source := "echo '{{server_name}} {{ip_address}} {{username}}'"
	server := &models.Server{
		Name: "Fresh host", PublicIPv4: &ip, Username: &username,
		ProvisioningScripts: dbtype.JSONSlice[models.ProvisioningScript]{{StepID: "setup_script_1", Content: source}},
	}
	expanded := interpolateProvisioningScripts(server)
	require.Equal(t, "echo 'Fresh host 203.0.113.5 launch'", expanded[0].Content)
	require.Equal(t, source, server.ProvisioningScripts[0].Content)
	// A cloud retry can recreate the host with another IP. The original template
	// is expanded against that host instead of retaining the old address.
	ip = "203.0.113.6"
	retried := interpolateProvisioningScripts(server)
	require.Equal(t, "echo 'Fresh host 203.0.113.6 launch'", retried[0].Content)
	require.Equal(t, "echo 'Fresh host 203.0.113.5 launch'", expanded[0].Content)
}
