package jobs

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
)

// The deploy job hands the stored build context to the script template next to
// the Dockerfile path. An application without one leaves it empty, which the
// template treats as the repo root.
func TestHydrateSourceConfig_GitBuildContext(t *testing.T) {
	app := &models.Application{
		SourceType:   dockertypes.SourceTypeGit,
		SourceConfig: dbtype.JSONMap{"repo": "https://github.com/acme/mono", "branch": "main"},
		BuildConfig:  dbtype.JSONMap{"dockerfile_path": "docker/api.Dockerfile", "build_context": "apps/api"},
	}
	var cfg tasks.DeployConfig
	hydrateSourceConfig(&cfg, app)
	assert.Equal(t, "apps/api", cfg.BuildContext)
	assert.Equal(t, "docker/api.Dockerfile", cfg.DockerfilePath)

	app.BuildConfig = dbtype.JSONMap{}
	cfg = tasks.DeployConfig{}
	hydrateSourceConfig(&cfg, app)
	assert.Empty(t, cfg.BuildContext)
}
