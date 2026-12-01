package config

import (
	"fmt"
	"net/netip"
	"strings"

	pkgconfig "github.com/kkz6/launch-go/internal/pkg/config"
)

const managementSSHEnv = "LAUNCHCTL_SSH_MANAGEMENT_CIDRS"

// ManagementSSHSources snapshots the configured SSH egress networks when a server is enrolled.
func ManagementSSHSources() ([]string, error) {
	raw := pkgconfig.GetEnvOrDefaultDirect(managementSSHEnv, pkgconfig.GetEnv(managementSSHEnv))
	return ParseManagementSSHSources(strings.Split(raw, ","))
}

// ParseManagementSSHSources accepts host addresses and networks in either IP family.
// Reject host bits instead of silently opening a wider network than the one entered.
func ParseManagementSSHSources(values []string) ([]string, error) {
	if len(values) == 0 || (len(values) == 1 && strings.TrimSpace(values[0]) == "") {
		return nil, fmt.Errorf("%s must contain Launchctl's SSH egress addresses before provisioning a server", managementSSHEnv)
	}
	sources := make([]string, 0, len(values))
	seen := make(map[netip.Prefix]bool, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			ip, err := netip.ParseAddr(value)
			if err != nil || ip.Zone() != "" {
				return nil, fmt.Errorf("invalid management SSH source %q: expected an IP address or network prefix", value)
			}
			prefix = netip.PrefixFrom(ip, ip.BitLen())
		}
		ip := prefix.Addr()
		if prefix.Bits() == 0 || !ip.IsGlobalUnicast() || ip.Is4In6() || prefix != prefix.Masked() {
			return nil, fmt.Errorf("invalid management SSH source %q: use a unicast host or a network prefix with no host bits", value)
		}
		if !seen[prefix] {
			sources = append(sources, prefix.String())
			seen[prefix] = true
		}
	}
	return sources, nil
}
