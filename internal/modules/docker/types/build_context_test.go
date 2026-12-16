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
		"apps/-legacy":  "apps/-legacy",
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
		// A leading "-" would be parsed as an option by docker and nixpacks.
		"-",
		"--no-cache",
		"-apps/api",
		"./--pull",
		strings.Repeat("a", 513),
	}
	for _, raw := range cases {
		if got, err := NormalizeBuildContext(raw); err == nil {
			t.Errorf("NormalizeBuildContext(%q) = %q, want error", raw, got)
		}
	}
}

func TestResolveBuildContext(t *testing.T) {
	cases := map[string]string{
		"":          ".",
		".":         ".",
		"apps/api":  "apps/api",
		"apps/api/": "apps/api",
	}
	for stored, want := range cases {
		got, err := ResolveBuildContext(stored)
		if err != nil {
			t.Errorf("ResolveBuildContext(%q) returned error: %v", stored, err)
			continue
		}
		if got != want {
			t.Errorf("ResolveBuildContext(%q) = %q, want %q", stored, got, want)
		}
	}
}

// A stored value that is not a plain relative path is refused. Falling back to
// the repo root would build from the wrong folder without saying so.
func TestResolveBuildContext_InvalidIsAnError(t *testing.T) {
	for _, stored := range []string{"../escape", "a b", "--pull", "/etc"} {
		if got, err := ResolveBuildContext(stored); err == nil {
			t.Errorf("ResolveBuildContext(%q) = %q, want error", stored, got)
		}
	}
}

// Without an explicit dockerfile_path the Dockerfile is the one inside the
// build context. No context keeps the repo-root Dockerfile, so existing apps
// are unaffected.
func TestDefaultDockerfilePath(t *testing.T) {
	cases := map[string]string{
		"":         "Dockerfile",
		".":        "Dockerfile",
		"apps/api": "apps/api/Dockerfile",
	}
	for buildContext, want := range cases {
		if got := DefaultDockerfilePath(buildContext); got != want {
			t.Errorf("DefaultDockerfilePath(%q) = %q, want %q", buildContext, got, want)
		}
	}
}
