package services

import (
	"testing"

	"github.com/kkz6/launch-go/internal/modules/docker/dto"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
)

func btptr(b dockertypes.BuildType) *dockertypes.BuildType { return &b }

// Switching to a dockerfile build records the new path and reports a change.
func TestResolveBuildConfigChange_SetsDockerfilePath(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeNixpacks)
	newType, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{}, &dto.UpdateApplicationRequest{
		BuildType:      strptr("dockerfile"),
		DockerfilePath: strptr("  docker/Dockerfile  "),
	})
	if !changed {
		t.Fatal("expected changed=true")
	}
	if newType == nil || *newType != dockertypes.BuildTypeDockerfile {
		t.Errorf("build type = %v, want dockerfile", newType)
	}
	if got := cfg["dockerfile_path"]; got != "docker/Dockerfile" {
		t.Errorf("dockerfile_path = %v, want trimmed 'docker/Dockerfile'", got)
	}
}

// Switching to nixpacks drops a previously-set dockerfile path.
func TestResolveBuildConfigChange_NixpacksDropsPath(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	_, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"dockerfile_path": "docker/Dockerfile"}, &dto.UpdateApplicationRequest{
		BuildType: strptr("nixpacks"),
	})
	if !changed {
		t.Fatal("expected changed=true")
	}
	if _, ok := cfg["dockerfile_path"]; ok {
		t.Errorf("dockerfile_path should be removed for nixpacks, got %v", cfg["dockerfile_path"])
	}
}

// Unrelated build_config keys (the Advanced runtime knobs live here too) must
// survive a dockerfile-path edit.
func TestResolveBuildConfigChange_PreservesOtherKeys(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	_, cfg, _ := resolveBuildConfigChange(cur, dbtype.JSONMap{
		"dockerfile_path": "old/Dockerfile",
		"cpu_limit":       "0.5",
	}, &dto.UpdateApplicationRequest{
		DockerfilePath: strptr("new/Dockerfile"),
	})
	if cfg["cpu_limit"] != "0.5" {
		t.Errorf("cpu_limit should be preserved, got %v", cfg["cpu_limit"])
	}
	if cfg["dockerfile_path"] != "new/Dockerfile" {
		t.Errorf("dockerfile_path = %v, want new/Dockerfile", cfg["dockerfile_path"])
	}
}

// Re-submitting the same values is a no-op so we don't churn the workflow.
func TestResolveBuildConfigChange_NoChange(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	_, _, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"dockerfile_path": "docker/Dockerfile"}, &dto.UpdateApplicationRequest{
		BuildType:      strptr("dockerfile"),
		DockerfilePath: strptr("docker/Dockerfile"),
	})
	if changed {
		t.Error("expected changed=false when nothing differs")
	}
}

// Editing only the path while build type is omitted keeps the current
// dockerfile build type.
func TestResolveBuildConfigChange_PathOnlyKeepsType(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	newType, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"dockerfile_path": "a/Dockerfile"}, &dto.UpdateApplicationRequest{
		DockerfilePath: strptr("b/Dockerfile"),
	})
	if !changed || newType == nil || *newType != dockertypes.BuildTypeDockerfile || cfg["dockerfile_path"] != "b/Dockerfile" {
		t.Errorf("got type=%v path=%v changed=%v", newType, cfg["dockerfile_path"], changed)
	}
}

// Setting a build context stores the normalised value and reports a change,
// which is what marks a GitHub Actions workflow out of sync.
func TestResolveBuildConfigChange_SetsBuildContext(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	_, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"dockerfile_path": "apps/api/Dockerfile"}, &dto.UpdateApplicationRequest{
		BuildContext: strptr("  ./apps/api/  "),
	})
	if !changed {
		t.Fatal("expected changed=true")
	}
	if got := cfg["build_context"]; got != "apps/api" {
		t.Errorf("build_context = %v, want normalised 'apps/api'", got)
	}
	if got := cfg["dockerfile_path"]; got != "apps/api/Dockerfile" {
		t.Errorf("dockerfile_path = %v, want it preserved", got)
	}
}

// "." and "" both mean the repo root, which is stored as an absent key.
func TestResolveBuildConfigChange_RootClearsBuildContext(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	for _, root := range []string{"", ".", "./"} {
		_, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"build_context": "apps/api"}, &dto.UpdateApplicationRequest{
			BuildContext: strptr(root),
		})
		if !changed {
			t.Errorf("root %q: expected changed=true", root)
		}
		if _, ok := cfg["build_context"]; ok {
			t.Errorf("root %q: build_context should be removed, got %v", root, cfg["build_context"])
		}
	}
}

// The build context applies to nixpacks and auto builds as well, so a
// build-type switch must not drop it the way it drops the dockerfile path.
func TestResolveBuildConfigChange_BuildContextSurvivesTypeSwitch(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	for _, bt := range []string{"nixpacks", "auto"} {
		_, cfg, _ := resolveBuildConfigChange(cur, dbtype.JSONMap{
			"dockerfile_path": "apps/api/Dockerfile",
			"build_context":   "apps/api",
		}, &dto.UpdateApplicationRequest{BuildType: strptr(bt)})
		if cfg["build_context"] != "apps/api" {
			t.Errorf("%s: build_context = %v, want apps/api", bt, cfg["build_context"])
		}
	}
}

// An update that omits the build context leaves the stored one alone.
func TestResolveBuildConfigChange_OmittedBuildContextUnchanged(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	_, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{
		"dockerfile_path": "apps/api/Dockerfile",
		"build_context":   "apps/api",
	}, &dto.UpdateApplicationRequest{DockerfilePath: strptr("apps/api/Dockerfile")})
	if changed {
		t.Error("expected changed=false when nothing differs")
	}
	if cfg["build_context"] != "apps/api" {
		t.Errorf("build_context = %v, want apps/api", cfg["build_context"])
	}
}

// Switching to auto clears the build type to nil and drops the dockerfile path.
func TestResolveBuildConfigChange_AutoClearsType(t *testing.T) {
	cur := btptr(dockertypes.BuildTypeDockerfile)
	newType, cfg, changed := resolveBuildConfigChange(cur, dbtype.JSONMap{"dockerfile_path": "docker/Dockerfile"}, &dto.UpdateApplicationRequest{
		BuildType: strptr("auto"),
	})
	if !changed {
		t.Fatal("expected changed=true")
	}
	if newType != nil {
		t.Errorf("auto build type should be nil, got %v", *newType)
	}
	if _, ok := cfg["dockerfile_path"]; ok {
		t.Errorf("dockerfile_path should be dropped for auto, got %v", cfg["dockerfile_path"])
	}
}
