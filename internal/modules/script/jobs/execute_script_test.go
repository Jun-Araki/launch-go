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
				require.Contains(t, dispatcher.LastExecution().Script, "exec sudo -n -- bash --")
			} else {
				require.Equal(t, "launch", dispatcher.LastExecution().AsUser)
				require.Equal(t, "echo original web", dispatcher.LastExecution().Script)
			}
		})
	}
}

type executionResultDispatcher func(*taskrunner.PendingTask) (*taskrunner.TaskResult, error)

func (run executionResultDispatcher) Run(_ context.Context, task *taskrunner.PendingTask) (*taskrunner.TaskResult, error) {
	return run(task)
}

func TestExecutionHandlesLegacyPayloadsAndUnavailableTargets(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, mutation, want string }{
		{"saved script", "", ""}, {"deleted script", "DELETE FROM scripts", "find script"},
		{"deleted server", "DELETE FROM servers", "find server"}, {"deleted execution", "DELETE FROM script_executions", "find execution"},
		{"wrong target", "UPDATE script_executions SET script_id='another'", "target does not match"},
		{"claim rejected", "CREATE TRIGGER reject_claim BEFORE UPDATE ON script_executions BEGIN SELECT RAISE(ABORT,'failure'); END", "claim execution"},
		{"claimed by another worker", "CREATE TRIGGER skip_claim BEFORE UPDATE ON script_executions BEGIN SELECT RAISE(IGNORE); END", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, dispatcher, db := executionFixture(t)
			job.Payload.Content = nil
			if tc.mutation != "" {
				require.NoError(t, db.Exec(tc.mutation).Error)
			}
			err := job.Handle(ctx)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
			if tc.mutation == "" {
				require.Equal(t, "echo edited", dispatcher.LastExecution().Script)
			} else {
				require.Zero(t, dispatcher.ExecutionCount())
			}
		})
	}
	job, _, _ := executionFixture(t)
	job.Deps.Dispatcher = nil
	require.ErrorContains(t, job.Handle(ctx), "dispatcher is unavailable")
}

func TestExecutionPersistsMonitorErrorsAndFailureOutput(t *testing.T) {
	for _, result := range []*taskrunner.TaskResult{nil, {Output: "partial", Error: errors.New("connection lost")}} {
		job, _, db := executionFixture(t)
		job.Deps.Dispatcher = executionResultDispatcher(func(*taskrunner.PendingTask) (*taskrunner.TaskResult, error) { return result, nil })
		require.NoError(t, job.Handle(context.Background()))
		var saved models.ScriptExecution
		require.NoError(t, db.First(&saved, 1).Error)
		require.Equal(t, models.ExecutionStatusFailed, saved.Status)
		require.Equal(t, 1, *saved.ExitCode)
		if result == nil {
			require.Contains(t, *saved.Output, "no result")
		} else {
			require.Equal(t, "partial\nconnection lost", *saved.Output)
		}
	}
	require.Equal(t, "before␀�after", boundedOutput("before\x00\xffafter"))
	prefix := strings.Repeat("a", maxStoredScriptOutput-1)
	require.Equal(t, prefix+"\n[Output truncated at 10 MiB]\n", boundedOutput(prefix+"✓"))
}

func TestWorkerHandlesPersistenceFailureAndLateFailureNotification(t *testing.T) {
	for _, sql := range []string{"SELECT RAISE(ABORT,'failed write')", "SELECT RAISE(IGNORE)"} {
		job, _, db := executionFixture(t)
		ctx := context.Background()
		require.NoError(t, db.Exec("UPDATE script_executions SET output='partial'").Error)
		require.NoError(t, db.Exec("CREATE TRIGGER refuse_update BEFORE UPDATE ON script_executions BEGIN "+sql+"; END").Error)
		job.Failed(ctx, errors.New("failure"))
		var saved models.ScriptExecution
		require.NoError(t, db.First(&saved, 1).Error)
		require.Equal(t, "partial", *saved.Output)
	}
	job, _, db := executionFixture(t)
	job.Deps.Dispatcher = executionResultDispatcher(func(task *taskrunner.PendingTask) (*taskrunner.TaskResult, error) {
		require.NoError(t, db.Exec("DROP TABLE script_executions").Error)
		task.GetOnOutput()("partial")
		return &taskrunner.TaskResult{}, nil
	})
	require.ErrorContains(t, job.Handle(context.Background()), "persist script result")
}
