package types

import (
	"strings"
	"testing"
)

func TestNormalizeBuildContext_Valid(t *testing.T) {
	cases := map[string]string{
		"":              "",
		"   ":           "",
		".":             "",
		"./":            "",
		"apps/api":      "apps/api",
		"  apps/api  ":  "apps/api",
		"./apps/api":    "apps/api",
		"apps/api/":     "apps/api",
		"./apps/web//":  "apps/web",
		"services/a_b":  "services/a_b",
		"pkg/v1.2/app":  "pkg/v1.2/app",
		"my-app":        "my-app",
		".config/build": ".config/build",
	}
	for raw, want := range cases {
		got, err := NormalizeBuildContext(raw)
		if err != nil {
			t.Errorf("NormalizeBuildContext(%q) returned error: %v", raw, err)
			continue
		}
		if got != want {
			t.Errorf("NormalizeBuildContext(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The value lands in a committed workflow file and a shell script, so
// anything that could leave the repository or break out of the YAML scalar
// or the shell word must be rejected.
func TestNormalizeBuildContext_Invalid(t *testing.T) {
	cases := []string{
		"/etc",
		"..",
		"../other",
		"apps/../../etc",
		"apps//api",
		"apps/./api",
		"apps/api name",
		"apps/api\nrun: evil",
		"apps/$(id)",
		"apps/`id`",
		"apps/api;ls",
		"apps/${{ secrets.X }}",
		"apps/api#",
		"apps:api",
		`apps\api`,
		strings.Repeat("a", 513),
	}
	for _, raw := range cases {
		if got, err := NormalizeBuildContext(raw); err == nil {
			t.Errorf("NormalizeBuildContext(%q) = %q, want error", raw, got)
		}
	}
}

func TestBuildContextOrDefault(t *testing.T) {
	cases := map[string]string{
		"":          ".",
		".":         ".",
		"apps/api":  "apps/api",
		"apps/api/": "apps/api",
		"../escape": ".",
		"a b":       ".",
	}
	for stored, want := range cases {
		if got := BuildContextOrDefault(stored); got != want {
			t.Errorf("BuildContextOrDefault(%q) = %q, want %q", stored, got, want)
		}
	}
}
