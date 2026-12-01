package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagementSSHSources(t *testing.T) {
	t.Setenv(managementSSHEnv, " 192.0.2.6,2001:db8::c,192.0.2.6/32,10.24.0.0/24 ")
	sources, err := ManagementSSHSources()
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.6/32", "2001:db8::c/128", "10.24.0.0/24"}, sources)

	for _, input := range []string{"", "0.0.0.0/0", "::/0", "0.0.0.0", "::", "127.0.0.1", "ff00::/8", "fe80::1%en0", "::ffff:192.0.2.6", "192.0.2.6/24", "example.org", "192.0.2.1,"} {
		t.Run(input, func(t *testing.T) {
			t.Setenv(managementSSHEnv, input)
			_, err := ManagementSSHSources()
			require.Error(t, err)
		})
	}
	_, err = ParseManagementSSHSources(nil)
	require.Error(t, err)
}
