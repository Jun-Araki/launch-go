package services

import (
	"context"
	"testing"

	"github.com/kkz6/launch-go/internal/modules/docker/dto"
	"github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
)

func gitCreateRequest(buildContext *string) *dto.CreateApplicationRequest {
	return &dto.CreateApplicationRequest{
		SourceType: "git",
		Git: &dto.GitSourceInput{
			Repo:         "https://github.com/acme/mono",
			Branch:       "main",
			BuildContext: buildContext,
		},
	}
}

// Creating a git-source application stores the normalised build context.
// The repo root is stored as an absent key.
func TestBuildSourceConfig_StoresBuildContext(t *testing.T) {
	cases := []struct {
		name string
		raw  *string
		want any
	}{
		{"normalised", strptr("  ./apps/api/  "), "apps/api"},
		{"root", strptr("."), nil},
		{"empty", strptr(""), nil},
		{"omitted", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, buildConfig, err := buildSourceConfig(gitCreateRequest(tc.raw))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got, present := buildConfig["build_context"]
			if tc.want == nil {
				if present {
					t.Errorf("build_context = %v, want it absent", got)
				}
				return
			}
			if got != tc.want {
				t.Errorf("build_context = %v, want %v", got, tc.want)
			}
		})
	}
}

// A build context that leaves the repository or would be read as an option is
// rejected on create, before anything is stored.
func TestBuildSourceConfig_RejectsInvalidBuildContext(t *testing.T) {
	for _, raw := range []string{"../outside", "/etc", "--push", "apps/$(id)"} {
		_, _, buildConfig, err := buildSourceConfig(gitCreateRequest(strptr(raw)))
		if err == nil {
			t.Errorf("build_context %q: expected an error, got build_config %v", raw, buildConfig)
		}
	}
}

// The update path rejects an invalid build context before it reads or writes
// the stored build settings, so the service needs no repositories here.
func TestApplyBuildConfigUpdate_RejectsInvalidBuildContext(t *testing.T) {
	app := &models.Application{SourceType: dockertypes.SourceTypeGit}
	for _, raw := range []string{"../outside", "/etc", "--push"} {
		err := (&ApplicationService{}).applyBuildConfigUpdate(
			context.Background(), app, "team", "server",
			&dto.UpdateApplicationRequest{BuildContext: strptr(raw)},
		)
		if err == nil {
			t.Errorf("build_context %q: expected an error", raw)
		}
	}
}
