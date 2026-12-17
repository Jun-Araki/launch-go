package jobs

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	servertemplates "github.com/kkz6/launch-go/internal/modules/server/tasks/templates"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/signedurl"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/templates"
	"github.com/kkz6/launch-go/tests/testutil"
)

func TestProvisionJobRunsOnlyUnfinishedSetupScripts(t *testing.T) {
	if !templates.Has("server", "provision/configure_firewall.sh") {
		require.NoError(t, templates.Register("server", servertemplates.FS, nil))
	}
	previous := signedurl.GetDefaultSigner()
	signedurl.SetDefaultSigner(signedurl.NewSigner("test-key"))
	t.Cleanup(func() { signedurl.SetDefaultSigner(previous) })
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	for _, kind := range []string{"php", "docker"} {
		t.Run(kind, func(t *testing.T) {
			db := testutil.SQLite(t, &models.Server{}, &models.InstalledService{}, &models.Task{})
			logger := zerolog.Nop()
			server := models.Server{Name: "fixture", Type: &kind, Status: types.ServerStatusStarting}
			server.TeamID = "team"
			server.ProvisioningScripts = dbtype.JSONSlice[models.ProvisioningScript]{{StepID: "first", Name: "Completed setup", Content: "echo first"}, {StepID: "second", Name: "Remaining setup", Content: "echo second"}}
			server.CompletedProvisionSteps = dbtype.JSONStringSlice{"first"}
			require.NoError(t, db.Create(&server).Error)
			client := queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = client.Close() })
			job := ProvisionServerJob{
				Deps:    NewJobDepsWithParams(db, repositories.NewRegistry(db), &logger, nil, &taskrunner.Dispatcher{}, nil, client),
				Payload: ProvisionServerPayload{ServerID: server.ID, TeamID: server.TeamID},
			}
			ctx := context.Background()
			// The fixture has no SSH endpoint. Inspect the persisted script at the dispatch boundary.
			require.ErrorContains(t, job.Handle(ctx), "no public IP")
			var task models.Task
			require.NoError(t, db.Where("server_id = ?", server.ID).First(&task).Error)
			require.Contains(t, task.Script.String(), "Running setup script: Remaining setup")
			require.NotContains(t, task.Script.String(), "Running setup script: Completed setup")
		})
	}
}
