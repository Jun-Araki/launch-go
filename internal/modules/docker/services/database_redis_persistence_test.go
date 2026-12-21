package services

import (
	"context"
	"errors"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/docker/dto"
	"github.com/kkz6/launch-go/internal/modules/docker/models"
	"github.com/kkz6/launch-go/internal/modules/docker/repositories"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	pkgservice "github.com/kkz6/launch-go/internal/pkg/service"
)

const (
	aofTeamID    = "team-aof"
	aofServerID  = "server-aof"
	aofProjectID = "project-aof"
)

func newRedisPersistenceDeps(t *testing.T) (*ServiceDeps, *gorm.DB) {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Project{}, &models.Database{}))

	project := models.Project{Name: "production"}
	project.ID = aofProjectID
	project.TeamID = aofTeamID
	project.ServerID = aofServerID
	require.NoError(t, db.Create(&project).Error)

	mr := miniredis.RunT(t)
	queueClient := queue.NewClient(config.RedisConfig{Address: mr.Addr()})
	t.Cleanup(func() { _ = queueClient.Close() })

	nopLogger := zerolog.Nop()
	return &ServiceDeps{
		ModuleDeps: pkgservice.ModuleDeps[*repositories.Registry]{
			Dependencies: pkgservice.Dependencies{DB: db, Logger: &nopLogger, Queue: queueClient},
			Repos:        repositories.NewRegistry(db),
		},
	}, db
}

func createAOFTestDatabase(
	t *testing.T, db *gorm.DB, id string,
	engine dockertypes.DatabaseEngine, status dockertypes.ApplicationStatus,
	build dbtype.JSONMap,
) {
	t.Helper()
	row := models.Database{
		ProjectID:     aofProjectID,
		Name:          id,
		Engine:        engine,
		EngineVersion: "7",
		Status:        status,
		Credentials:   dbtype.EncryptedString(`{"Username":"default","Password":"pw"}`),
		BuildConfig:   build,
	}
	row.ID = id
	row.TeamID = aofTeamID
	row.ServerID = aofServerID
	require.NoError(t, db.Create(&row).Error)
}

func storedBuildConfig(t *testing.T, db *gorm.DB, id string) map[string]any {
	t.Helper()
	var row models.Database
	require.NoError(t, db.Where("id = ?", id).First(&row).Error)
	return map[string]any(row.BuildConfig)
}

func TestSetRedisAppendOnlyStoresSettingAndKeepsOtherKnobs(t *testing.T) {
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, dbtype.JSONMap{"restart_policy": "always"})
	service := NewDatabaseService(deps)

	resp, err := service.SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.NoError(t, err)
	require.Equal(t, true, resp.BuildConfig[dockertypes.BuildConfigRedisAppendOnly])

	stored := storedBuildConfig(t, db, "queue")
	require.True(t, dockertypes.RedisAppendOnlyEnabled(stored))
	require.Equal(t, "always", stored["restart_policy"])

	// Switching off records an explicit false, not an absent key: the run
	// script needs to know it has to take a snapshot on the way out.
	_, err = service.SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: false},
	)
	require.NoError(t, err)
	enabled, set := dockertypes.RedisAppendOnlySetting(storedBuildConfig(t, db, "queue"))
	require.False(t, enabled)
	require.True(t, set)
}

func TestSetRedisAppendOnlyRejectsOtherEngines(t *testing.T) {
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "customers", dockertypes.DatabaseEnginePostgres,
		dockertypes.ApplicationStatusRunning, nil)

	_, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "customers", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.ErrorContains(t, err, "only available for Redis")
	_, set := dockertypes.RedisAppendOnlySetting(storedBuildConfig(t, db, "customers"))
	require.False(t, set)
}

func TestSetRedisAppendOnlyRequiresRunningDatabase(t *testing.T) {
	// The switch is made inside the live Redis. A stopped one cannot write
	// its AOF from memory, and starting it with the flag would load nothing.
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusStopped, nil)

	_, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.ErrorContains(t, err, "Start the database")
	_, set := dockertypes.RedisAppendOnlySetting(storedBuildConfig(t, db, "queue"))
	require.False(t, set)
}

func TestSetRedisAppendOnlyPutsTheSettingBackWhenTheTaskCannotBeQueued(t *testing.T) {
	// Without a queued task nothing applies the setting, so it must not
	// stay stored: the restore guard and the toggle both read it.
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, dbtype.JSONMap{
			"restart_policy":                       "always",
			dockertypes.BuildConfigRedisAppendOnly: true,
		})
	require.NoError(t, deps.Queue.Close())

	_, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: false},
	)
	require.Error(t, err)

	stored := storedBuildConfig(t, db, "queue")
	require.True(t, dockertypes.RedisAppendOnlyEnabled(stored))
	require.Equal(t, "always", stored["restart_policy"])
}

func TestSetRedisAppendOnlyStaysInsideTheProject(t *testing.T) {
	deps, db := newRedisPersistenceDeps(t)
	other := models.Project{Name: "staging"}
	other.ID = "project-other"
	other.TeamID = aofTeamID
	other.ServerID = aofServerID
	require.NoError(t, db.Create(&other).Error)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, nil)
	service := NewDatabaseService(deps)

	for _, c := range []struct{ name, databaseID, projectID string }{
		{"unknown project", "queue", "project-missing"},
		{"unknown database", "missing", aofProjectID},
		{"database of another project", "queue", other.ID},
	} {
		_, err := service.SetRedisAppendOnly(
			context.Background(), c.databaseID, c.projectID, aofServerID, aofTeamID, "user",
			&dto.SetRedisAppendOnlyRequest{Enabled: true},
		)
		require.Error(t, err, c.name)
	}
	_, set := dockertypes.RedisAppendOnlySetting(storedBuildConfig(t, db, "queue"))
	require.False(t, set)
}

func TestSetRedisAppendOnlyQueuesNothingWhenTheSettingCannotBeStored(t *testing.T) {
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, nil)
	require.NoError(t, db.Exec(`
		CREATE TRIGGER fail_database_update BEFORE UPDATE ON docker_databases
		BEGIN SELECT RAISE(ABORT, 'database unavailable'); END
	`).Error)
	// A closed queue fails any enqueue, so a task queued here would show.
	require.NoError(t, deps.Queue.Close())

	_, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.ErrorContains(t, err, "database unavailable")
}

func TestSetRedisAppendOnlyReturnsTheQueueErrorWhenPuttingTheSettingBackFails(t *testing.T) {
	// The first write adds the key; the write that would put the old map
	// back has no key, and is refused.
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, dbtype.JSONMap{"restart_policy": "always"})
	require.NoError(t, db.Exec(`
		CREATE TRIGGER fail_setting_revert BEFORE UPDATE ON docker_databases
		WHEN NEW.build_config NOT LIKE '%redis_appendonly%'
		BEGIN SELECT RAISE(ABORT, 'database unavailable'); END
	`).Error)
	require.NoError(t, deps.Queue.Close())

	_, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "database unavailable",
		"the caller must see why the task was not queued")
}

func TestSetRedisAppendOnlyAnswersWithTheLoadedRowWhenTheReloadFails(t *testing.T) {
	deps, db := newRedisPersistenceDeps(t)
	createAOFTestDatabase(t, db, "queue", dockertypes.DatabaseEngineRedis,
		dockertypes.ApplicationStatusRunning, nil)
	// Every read after the setting is stored fails: that is the reload.
	stored := false
	require.NoError(t, db.Callback().Update().After("gorm:update").Register(
		"mark_setting_stored", func(*gorm.DB) { stored = true },
	))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(
		"fail_reload", func(tx *gorm.DB) {
			if stored {
				_ = tx.AddError(errors.New("database unavailable"))
			}
		},
	))

	resp, err := NewDatabaseService(deps).SetRedisAppendOnly(
		context.Background(), "queue", aofProjectID, aofServerID, aofTeamID, "user",
		&dto.SetRedisAppendOnlyRequest{Enabled: true},
	)
	require.NoError(t, err, "the task is queued, so the request succeeded")
	require.Equal(t, "queue", resp.ID)
	require.True(t, stored)
}

func TestRedisRestoreBlockedByAOF(t *testing.T) {
	aofOn := dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: true}
	aofOff := dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false}
	cases := []struct {
		name    string
		target  models.Database
		blocked bool
	}{
		{"redis with AOF on", models.Database{Engine: dockertypes.DatabaseEngineRedis, BuildConfig: aofOn}, true},
		{"redis with AOF off", models.Database{Engine: dockertypes.DatabaseEngineRedis, BuildConfig: aofOff}, false},
		{"redis never configured", models.Database{Engine: dockertypes.DatabaseEngineRedis}, false},
		// The key means nothing on another engine.
		{"postgres with a stray key", models.Database{Engine: dockertypes.DatabaseEnginePostgres, BuildConfig: aofOn}, false},
	}
	for _, c := range cases {
		err := redisRestoreBlockedByAOF(&c.target)
		if c.blocked {
			require.ErrorContains(t, err, "AOF persistence on", c.name)
		} else {
			require.NoError(t, err, c.name)
		}
	}
}
