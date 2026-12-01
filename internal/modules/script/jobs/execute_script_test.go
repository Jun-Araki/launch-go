package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/modules/script/repositories"
	serverrepos "github.com/kkz6/launch-go/internal/modules/server/repositories"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
)

func executionFixture(t *testing.T) (*ExecuteScriptJob, *taskrunner.FakeDispatcher, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	for _, statement := range []string{
		"CREATE TABLE servers (id TEXT PRIMARY KEY, team_id TEXT, name TEXT, status TEXT, connected BOOLEAN, provisioned_at DATETIME, username TEXT, provider TEXT, public_ipv4 TEXT)",
		"CREATE TABLE services (id TEXT PRIMARY KEY, server_id TEXT)",
		"CREATE TABLE scripts (id TEXT PRIMARY KEY, user_id TEXT, team_id TEXT, name TEXT, user TEXT, content TEXT, created_at DATETIME, updated_at DATETIME)",
		"CREATE TABLE script_executions (id INTEGER PRIMARY KEY, script_id TEXT, server_id TEXT, batch_id TEXT, user TEXT, status TEXT, exit_code INTEGER, output TEXT, started_at DATETIME, finished_at DATETIME, created_at DATETIME, updated_at DATETIME)",
		"INSERT INTO scripts VALUES ('script', 'author', 'team', 'Current script', 'root', 'echo edited', NULL, NULL)",
		"INSERT INTO script_executions (id, script_id, server_id, status) VALUES (1, 'script', 'server', 'pending')",
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.Exec("INSERT INTO servers VALUES ('server', 'team', 'web', 'running', 1, ?, 'launch', 'custom', '127.0.0.1')", time.Now()).Error)
	log, dispatcher := zerolog.Nop(), taskrunner.NewFakeDispatcher()
	content := "echo original {{server_name}}"
	job := &ExecuteScriptJob{
		Deps:    &JobDeps{Deps: &pkgjobs.Deps{DB: db, Logger: &log, Dispatcher: dispatcher}, Repos: repositories.NewRegistry(db), ServerRepos: serverrepos.NewRegistry(db)},
		Payload: ExecuteScriptPayload{ExecutionID: 1, ScriptID: "script", ServerID: "server", TeamID: "team", Content: &content, Name: "Original script"},
	}
	return job, dispatcher, db
}

func TestWorkerExecutesSnapshotOnlyOnceWithoutBrowser(t *testing.T) {
	job, dispatcher, db := executionFixture(t)
	require.NoError(t, db.Exec("DELETE FROM scripts").Error)
	require.NoError(t, job.Handle(context.Background()))
	require.NoError(t, job.Handle(context.Background()))
	require.Equal(t, 1, dispatcher.ExecutionCount())
	require.Equal(t, "echo original web", dispatcher.LastExecution().Script)
	require.False(t, dispatcher.LastExecution().Background)
	var saved models.ScriptExecution
	require.NoError(t, db.First(&saved, 1).Error)
	require.Equal(t, models.ExecutionStatusFinished, saved.Status)
	require.NotNil(t, saved.StartedAt)
	require.NotNil(t, saved.FinishedAt)
}

func TestWorkerPreservesCommandFailureOutput(t *testing.T) {
	job, dispatcher, db := executionFixture(t)
	dispatcher.SetDefaultFailure(7, "installation rejected\n")
	require.NoError(t, job.Handle(context.Background()))
	job.Failed(context.Background(), errors.New("late queue failure"))
	var saved models.ScriptExecution
	require.NoError(t, db.First(&saved, 1).Error)
	require.Equal(t, models.ExecutionStatusFailed, saved.Status)
	require.Equal(t, 7, *saved.ExitCode)
	require.Equal(t, "installation rejected\n", *saved.Output)
}

func TestWorkerPreservesLongInstallationLogs(t *testing.T) {
	job, dispatcher, db := executionFixture(t)
	output := strings.Repeat("installing package\n", 8192)
	dispatcher.SetDefaultFailure(7, output)
	require.NoError(t, job.Handle(context.Background()))
	var saved models.ScriptExecution
	require.NoError(t, db.First(&saved, 1).Error)
	require.Equal(t, models.ExecutionStatusFailed, saved.Status)
	require.Equal(t, 7, *saved.ExitCode)
	require.Equal(t, output, *saved.Output)
	require.NotNil(t, saved.FinishedAt)
}

func TestWorkerRejectsServerBeforeDispatch(t *testing.T) {
	for _, update := range []string{"team_id = 'other'", "connected = 0", "provisioned_at = NULL", "status = 'deleting'"} {
		t.Run(update, func(t *testing.T) {
			job, dispatcher, db := executionFixture(t)
			require.NoError(t, db.Exec("UPDATE servers SET "+update).Error)
			err := job.Handle(context.Background())
			require.Error(t, err)
			job.Failed(context.Background(), err)
			require.Equal(t, 0, dispatcher.ExecutionCount())
			var saved models.ScriptExecution
			require.NoError(t, db.First(&saved, 1).Error)
			require.Equal(t, models.ExecutionStatusFailed, saved.Status)
		})
	}
}

type streamingDispatcher struct {
	db *gorm.DB
	t  *testing.T
}

func (d streamingDispatcher) Run(_ context.Context, task *taskrunner.PendingTask) (*taskrunner.TaskResult, error) {
	task.GetOnOutput()("first\n")
	var saved models.ScriptExecution
	require.NoError(d.t, d.db.First(&saved, 1).Error)
	require.Equal(d.t, models.ExecutionStatusRunning, saved.Status)
	require.Equal(d.t, "first\n", *saved.Output)
	task.GetOnOutput()("first\nsecond\n")
	return &taskrunner.TaskResult{Output: "first\nsecond\n", ExitCode: 0}, nil
}

func TestWorkerPersistsStreamingOutputBeforeCompletion(t *testing.T) {
	job, _, db := executionFixture(t)
	job.Deps.Dispatcher = streamingDispatcher{db: db, t: t}
	require.NoError(t, job.Handle(context.Background()))
	var saved models.ScriptExecution
	require.NoError(t, db.First(&saved, 1).Error)
	require.Equal(t, "first\nsecond\n", *saved.Output)
	require.Equal(t, models.ExecutionStatusFinished, saved.Status)
}

func TestRootScriptsElevateAWSLoginButLocalScriptsDoNot(t *testing.T) {
	for _, runAs := range []string{"root", "local"} {
		t.Run(runAs, func(t *testing.T) {
			job, dispatcher, db := executionFixture(t)
			require.NoError(t, db.Exec("UPDATE servers SET provider = 'aws'").Error)
			require.NoError(t, db.Exec("UPDATE script_executions SET user = ?", runAs).Error)
			require.NoError(t, job.Handle(context.Background()))
			if runAs == "root" {
				require.Equal(t, "ubuntu", dispatcher.LastExecution().AsUser)
				require.Contains(t, dispatcher.LastExecution().Script, "exec sudo -n -- bash -c")
			} else {
				require.Equal(t, "launch", dispatcher.LastExecution().AsUser)
				require.Equal(t, "echo original web", dispatcher.LastExecution().Script)
			}
		})
	}
}
