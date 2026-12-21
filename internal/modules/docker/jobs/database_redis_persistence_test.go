package jobs

import (
	"context"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/database/serializers"
	dockermodels "github.com/kkz6/launch-go/internal/modules/docker/models"
	dockerrepos "github.com/kkz6/launch-go/internal/modules/docker/repositories"
	"github.com/kkz6/launch-go/internal/modules/docker/tasks"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	serverrepos "github.com/kkz6/launch-go/internal/modules/server/repositories"
	servertasks "github.com/kkz6/launch-go/internal/modules/server/tasks"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

const (
	aofJobTeamID     = "team00000000000000000000aof"
	aofJobServerID   = "server000000000000000000aof"
	aofJobProjectID  = "project00000000000000000aof"
	aofJobDatabaseID = "database0000000000000000aof"
)

// outputBeforeStop is what a run prints when one of the Redis checks
// stops it: the script started, and never reached the stop.
const outputBeforeStop = "::LAUNCH::db_step::pulling_image\n" +
	"::LAUNCH::db_step::checking_redis_persistence\n" +
	"Redis did not save a snapshot within 120 seconds (ERR Background save already in progress) — " +
	"the container was left as it is, with AOF on"

// outputAfterStop is a run that failed once the old container was gone.
const outputAfterStop = "::LAUNCH::db_step::pulling_image\n" +
	"::LAUNCH::db_step::checking_redis_persistence\n" +
	tasks.RunDatabaseStoppingMarker + "\n" +
	"::LAUNCH::db_step::starting_container\n" +
	"docker: Error response from daemon: network launch-network not found"

type aofJobFixture struct {
	db         *gorm.DB
	dispatcher *taskrunner.FakeDispatcher
	recorder   *dockerBackupRecordingBroadcaster
	deps       *JobDeps
}

func newAOFJobFixture(t *testing.T, build dbtype.JSONMap) aofJobFixture {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(
		sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"),
		&gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
			Logger:                                   logger.Default.LogMode(logger.Silent),
		},
	)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&servermodels.Server{},
		&servermodels.InstalledService{},
		&servermodels.Task{},
		&dockermodels.Project{},
		&dockermodels.Database{},
		&dockermodels.Deployment{},
		&dockermodels.ProjectEnvVar{},
		&dockermodels.DatabaseEnvVar{},
	))

	ip := "192.0.2.10"
	server := &servermodels.Server{
		BaseModel:  basemodels.BaseModel{ID: aofJobServerID},
		Name:       "docker-host",
		PublicIPv4: &ip,
		PrivateKey: dbtype.EncryptedString("test-private-key"),
	}
	server.TeamID = aofJobTeamID
	server.UserID = "user00000000000000000000001"
	require.NoError(t, db.Create(server).Error)

	project := &dockermodels.Project{
		BaseModel: basemodels.BaseModel{ID: aofJobProjectID},
		Name:      "production",
	}
	project.TeamID = aofJobTeamID
	project.ServerID = aofJobServerID
	require.NoError(t, db.Create(project).Error)

	database := &dockermodels.Database{
		BaseModel:     basemodels.BaseModel{ID: aofJobDatabaseID},
		ProjectID:     aofJobProjectID,
		Name:          "queue",
		Engine:        dockertypes.DatabaseEngineRedis,
		EngineVersion: "7",
		Status:        dockertypes.ApplicationStatusRunning,
		Credentials:   dbtype.EncryptedString(`{"Username":"default","Password":"pw"}`),
		BuildConfig:   build,
	}
	database.TeamID = aofJobTeamID
	database.ServerID = aofJobServerID
	require.NoError(t, db.Create(database).Error)

	nopLogger := zerolog.Nop()
	recorder := &dockerBackupRecordingBroadcaster{}
	dispatcher := taskrunner.NewFakeDispatcher()
	return aofJobFixture{
		db:         db,
		dispatcher: dispatcher,
		recorder:   recorder,
		deps: &JobDeps{
			Deps: &pkgjobs.Deps{
				DB:          db,
				Logger:      &nopLogger,
				Broadcaster: recorder,
				Dispatcher:  dispatcher,
			},
			Repos:       dockerrepos.NewRegistry(db),
			ServerRepos: serverrepos.NewRegistry(db),
			TaskRunnerDeps: &servertasks.TaskRunnerDeps{
				DB:          db,
				Dispatcher:  dispatcher,
				Logger:      &nopLogger,
				Broadcaster: recorder,
			},
		},
	}
}

func (f aofJobFixture) run(t *testing.T, was *RedisAppendOnlyState) {
	t.Helper()
	job := &RunDatabaseJob{Deps: f.deps, Payload: RunDatabasePayload{
		DatabaseID:         aofJobDatabaseID,
		ServerID:           aofJobServerID,
		TeamID:             aofJobTeamID,
		RedisAppendOnlyWas: was,
	}}
	require.NoError(t, job.Handle(context.Background()))
}

func (f aofJobFixture) stored(t *testing.T) dockermodels.Database {
	t.Helper()
	var row dockermodels.Database
	require.NoError(t, f.db.First(&row, "id = ?", aofJobDatabaseID).Error)
	return row
}

func (f aofJobFixture) failedEvent(t *testing.T) map[string]any {
	t.Helper()
	for _, call := range f.recorder.calls {
		if call.event == "docker.database.failed" {
			data, ok := call.data.(map[string]any)
			require.True(t, ok)
			return data
		}
	}
	t.Fatal("docker.database.failed was not broadcast")
	return nil
}

func TestRunDatabaseJobPutsTheAOFSettingBackWhenTheRunLeftTheContainerAlone(t *testing.T) {
	// The toggle stored false on a database that ran with AOF on. The
	// run could not take its snapshot and stopped before the container
	// was changed.
	fixture := newAOFJobFixture(t, dbtype.JSONMap{
		dockertypes.BuildConfigRedisAppendOnly: false,
		"restart_policy":                       "always",
	})
	fixture.dispatcher.SetDefaultFailure(1, outputBeforeStop)

	fixture.run(t, &RedisAppendOnlyState{Set: true, Enabled: true})

	row := fixture.stored(t)
	// The container still runs, with AOF on, and the row says so: a
	// restore into it is refused again.
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	require.True(t, dockertypes.RedisAppendOnlyEnabled(row.BuildConfig))
	require.Equal(t, "always", row.BuildConfig["restart_policy"])

	event := fixture.failedEvent(t)
	require.Equal(t, "running", event["status"])
	require.Contains(t, event["error"], "the container was left as it is")
}

func TestRunDatabaseJobStillReportsTheFailureWhenTheRowCannotBePutBack(t *testing.T) {
	fixture := newAOFJobFixture(t, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false})
	fixture.dispatcher.SetDefaultFailure(1, outputBeforeStop)
	// Only the write that puts the database back to running is refused.
	require.NoError(t, fixture.db.Exec(`
		CREATE TRIGGER fail_put_back BEFORE UPDATE ON docker_databases
		WHEN NEW.status = 'running'
		BEGIN SELECT RAISE(ABORT, 'database unavailable'); END
	`).Error)

	fixture.run(t, &RedisAppendOnlyState{Set: true, Enabled: true})

	event := fixture.failedEvent(t)
	require.Equal(t, "running", event["status"])
	require.Contains(t, event["error"], "the container was left as it is")
}

func TestRunDatabaseJobRemovesAnAOFSettingThatWasNeverChosenBefore(t *testing.T) {
	fixture := newAOFJobFixture(t, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: true})
	fixture.dispatcher.SetDefaultFailure(1, outputBeforeStop)

	fixture.run(t, &RedisAppendOnlyState{})

	row := fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	_, set := dockertypes.RedisAppendOnlySetting(row.BuildConfig)
	require.False(t, set)
}

func TestRunDatabaseJobKeepsTheAOFSettingOnceTheContainerWasStopped(t *testing.T) {
	// Past the stop the old container is gone. The next run has to
	// finish the change, so the setting stays and the database is failed.
	fixture := newAOFJobFixture(t, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: false})
	fixture.dispatcher.SetDefaultFailure(125, outputAfterStop)

	fixture.run(t, &RedisAppendOnlyState{Set: true, Enabled: true})

	row := fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusFailed, row.Status)
	enabled, set := dockertypes.RedisAppendOnlySetting(row.BuildConfig)
	require.True(t, set)
	require.False(t, enabled)
	require.Equal(t, "failed", fixture.failedEvent(t)["status"])
}

func TestRunDatabaseJobLeavesARestartAloneWithoutTouchingTheSetting(t *testing.T) {
	// A restart carries no previous setting. An untouched failure still
	// leaves the database running, and the setting is not rewritten.
	fixture := newAOFJobFixture(t, dbtype.JSONMap{dockertypes.BuildConfigRedisAppendOnly: true})
	fixture.dispatcher.SetDefaultFailure(1, outputBeforeStop)

	fixture.run(t, nil)

	row := fixture.stored(t)
	require.Equal(t, dockertypes.ApplicationStatusRunning, row.Status)
	require.True(t, dockertypes.RedisAppendOnlyEnabled(row.BuildConfig))
}

func TestRunDatabaseJobFailsARedisWithoutTheSettingAsBefore(t *testing.T) {
	// A Redis whose setting was never chosen has no checks in its
	// script, and its failures are reported the way they always were.
	fixture := newAOFJobFixture(t, nil)
	fixture.dispatcher.SetDefaultFailure(1, "::LAUNCH::db_step::pulling_image\npull access denied")

	fixture.run(t, nil)

	require.Equal(t, dockertypes.ApplicationStatusFailed, fixture.stored(t).Status)
}

func TestRunLeftContainerAlone(t *testing.T) {
	cases := []struct {
		name   string
		runErr error
		output string
		want   bool
	}{
		{"stopped at a Redis check", nil, outputBeforeStop, true},
		{"failed after the stop", nil, outputAfterStop, false},
		// No output means the script may never have been seen, or may
		// have run without its output arriving.
		{"no output", nil, "", false},
		{"transport error", context.DeadlineExceeded, outputBeforeStop, false},
	}
	for _, c := range cases {
		require.Equal(t, c.want, runLeftContainerAlone(c.runErr, c.output), c.name)
	}
}
