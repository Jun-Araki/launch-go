package docker

import (
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
)

func TestRedisAppendOnlyRoute(t *testing.T) {
	app, db := setupDockerRoutes(t)
	require.NoError(t, db.AutoMigrate(&models.Database{}))
	for _, row := range []struct {
		id     string
		engine dockertypes.DatabaseEngine
	}{
		{"redis-a", dockertypes.DatabaseEngineRedis},
		{"postgres-a", dockertypes.DatabaseEnginePostgres},
	} {
		database := models.Database{
			ProjectID:     "project-a",
			Name:          row.id,
			Engine:        row.engine,
			EngineVersion: "7",
			Status:        dockertypes.ApplicationStatusRunning,
			Credentials:   dbtype.EncryptedString(`{"Username":"default","Password":"pw"}`),
			BuildConfig:   dbtype.JSONMap{"restart_policy": "always"},
		}
		database.ID, database.TeamID, database.ServerID = row.id, "team-a", routeServerID
		require.NoError(t, db.Create(&database).Error)
	}
	path := func(id string) string {
		return routeProjectPath + "/databases/" + id + "/redis-appendonly"
	}

	for _, tc := range []struct {
		name, role, id, body string
		status               int
	}{
		{"not signed in", "anonymous", "redis-a", `{"enabled":true}`, fiber.StatusUnauthorized},
		{"viewer", "member", "redis-a", `{"enabled":true}`, fiber.StatusForbidden},
		{"malformed body", "owner", "redis-a", `{`, fiber.StatusBadRequest},
		{"not redis", "owner", "postgres-a", `{"enabled":true}`, fiber.StatusBadRequest},
		{"another project", "owner", "redis-a", `{"enabled":true}`, fiber.StatusNotFound},
		{"session without a user", roleWithoutUser, "redis-a", `{"enabled":true}`, fiber.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := path(tc.id)
			if tc.name == "another project" {
				p = strings.Replace(p, "project-a", "project-b", 1)
			}
			status, _ := dockerRequest(t, app, "POST", p, tc.body, tc.role)
			require.Equal(t, tc.status, status)
		})
	}

	t.Run("turn on", func(t *testing.T) {
		status, body := dockerRequest(t, app, "POST", path("redis-a"), `{"enabled":true}`, "owner")
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, "Redis persistence updated", body["message"])
		data := body["data"].(map[string]any)
		require.Equal(t, "redis-a", data["id"])
		build := data["build_config"].(map[string]any)
		require.Equal(t, true, build[dockertypes.BuildConfigRedisAppendOnly])
		require.Equal(t, "always", build["restart_policy"])
	})

	var stored models.Database
	require.NoError(t, db.First(&stored, "id = ?", "postgres-a").Error)
	_, set := dockertypes.RedisAppendOnlySetting(stored.BuildConfig)
	require.False(t, set, "a refused request must not store the setting")
}
