package services

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/script/dto"
	"github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/modules/script/repositories"
	serverrepos "github.com/kkz6/launch-go/internal/modules/server/repositories"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/service"
)

func scriptFixture(t *testing.T) (*ScriptService, *gorm.DB) {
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
		"INSERT INTO scripts VALUES ('personal', 'author', NULL, 'Personal', 'root', 'echo hello', NULL, NULL)",
		"INSERT INTO scripts VALUES ('team-script', 'someone', 'team', 'Team', 'root', 'echo hello', NULL, NULL)",
		"INSERT INTO scripts VALUES ('other-team-script', 'author', 'other-team', 'Other team', 'root', 'echo hello', NULL, NULL)",
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	for _, server := range []struct{ id, team string }{{"server", "team"}, {"other-server", "other-team"}} {
		require.NoError(t, db.Exec("INSERT INTO servers VALUES (?, ?, 'web', 'running', 1, ?, 'launch', 'custom', '127.0.0.1')", server.id, server.team, time.Now()).Error)
	}
	log := zerolog.Nop()
	svc := NewScriptService(&ServiceDeps{ModuleDeps: service.ModuleDeps[*repositories.Registry]{Dependencies: service.Dependencies{DB: db, Logger: &log}, Repos: repositories.NewRegistry(db)}, ServerRepos: serverrepos.NewRegistry(db)})
	return svc, db
}

func TestScriptVisibilityExcludesOwnTemplatesSharedWithAnotherTeam(t *testing.T) {
	svc, _ := scriptFixture(t)
	scripts, err := svc.List(context.Background(), "author", "team")
	require.NoError(t, err)
	require.Len(t, scripts, 2)
	for _, id := range []string{"personal", "team-script", "other-team-script"} {
		_, err := svc.Get(context.Background(), id, "author", "team")
		accessible, accessErr := svc.Repos().Script().CanAccess(context.Background(), id, "author", "team")
		require.NoError(t, accessErr)
		if id == "other-team-script" {
			require.True(t, fiberutil.IsNotFound(err))
			require.False(t, accessible)
		} else {
			require.NoError(t, err)
			require.True(t, accessible)
		}
	}
}

func TestExecutionAccessAndHistoryAreRestrictedToCurrentTeam(t *testing.T) {
	svc, db := scriptFixture(t)
	require.NoError(t, db.Exec("INSERT INTO script_executions (id, script_id, server_id, batch_id, status, output) VALUES (1, 'personal', 'server', 'batch-1', 'finished', 'team output'), (2, 'personal', 'other-server', 'batch-1', 'finished', 'other team secret'), (3, 'personal', 'server', 'batch-2', 'finished', 'different batch')").Error)
	_, err := svc.GetExecution(context.Background(), 2, "author", "team")
	require.True(t, fiberutil.IsNotFound(err))
	_, err = svc.GetExecution(context.Background(), 1, "stranger", "team")
	require.True(t, fiberutil.IsNotFound(err))
	history, err := svc.ListExecutions(context.Background(), "personal", "author", "team", dto.ExecutionListOptions{BatchID: "batch-1"})
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Equal(t, uint64(1), history[0].ID)
	require.Equal(t, "team output", *history[0].Output)
	history, err = svc.ListExecutions(context.Background(), "personal", "author", "team", dto.ExecutionListOptions{ServerID: "server", Summary: true})
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Nil(t, history[0].Output)
	require.Equal(t, "web", history[0].Server.Name)
	history, err = svc.ListExecutions(context.Background(), "personal", "author", "team", dto.ExecutionListOptions{ServerID: "other-server", Summary: true})
	require.NoError(t, err)
	require.Empty(t, history)
}

func TestExecuteValidatesEveryTargetBeforeCreatingRecords(t *testing.T) {
	for _, target := range []string{"other-server", "server", "missing"} {
		t.Run(target, func(t *testing.T) {
			svc, db := scriptFixture(t)
			_, err := svc.Execute(context.Background(), "personal", "author", "team", &dto.ExecuteScriptRequest{ServerIDs: []string{"server", target}})
			require.Error(t, err)
			var count int64
			require.NoError(t, db.Model(&models.ScriptExecution{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
	for _, update := range []string{"connected = 0", "provisioned_at = NULL", "status = 'stopped'"} {
		t.Run(update, func(t *testing.T) {
			svc, db := scriptFixture(t)
			require.NoError(t, db.Exec("UPDATE servers SET "+update+" WHERE id = 'server'").Error)
			_, err := svc.Execute(context.Background(), "personal", "author", "team", &dto.ExecuteScriptRequest{ServerIDs: []string{"server"}})
			require.ErrorContains(t, err, "connected and provisioned")
			var count int64
			require.NoError(t, db.Model(&models.ScriptExecution{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestExecuteRecordsQueueFailureInsteadOfPendingForever(t *testing.T) {
	svc, _ := scriptFixture(t)
	response, err := svc.Execute(context.Background(), "personal", "author", "team", &dto.ExecuteScriptRequest{ServerIDs: []string{"server"}})
	require.NoError(t, err)
	require.Len(t, response.Executions, 1)
	require.Equal(t, "failed", response.Executions[0].Status)
	require.Contains(t, *response.Executions[0].Output, "queue is unavailable")
	saved, err := svc.GetExecution(context.Background(), response.Executions[0].ID, "author", "team")
	require.NoError(t, err)
	require.Equal(t, models.ExecutionStatusFailed, saved.Status)
	require.NotNil(t, saved.FinishedAt)
}

func TestUpdateCanUnshareWithoutChangingSharingWhenOmitted(t *testing.T) {
	svc, db := scriptFixture(t)
	require.NoError(t, db.Exec("UPDATE scripts SET user_id = 'author' WHERE id = 'team-script'").Error)
	var rename dto.UpdateScriptRequest
	require.NoError(t, json.Unmarshal([]byte(`{"name":"Renamed"}`), &rename))
	updated, err := svc.Update(context.Background(), "team-script", "author", "team", &rename)
	require.NoError(t, err)
	require.Equal(t, "team", *updated.TeamID)
	var unshare dto.UpdateScriptRequest
	require.NoError(t, json.Unmarshal([]byte(`{"team_id":null}`), &unshare))
	updated, err = svc.Update(context.Background(), "team-script", "author", "team", &unshare)
	require.NoError(t, err)
	require.Nil(t, updated.TeamID)
}

func TestExecuteRollsBackBatchWhenARecordCannotBeCreated(t *testing.T) {
	svc, db := scriptFixture(t)
	require.NoError(t, db.Exec("UPDATE servers SET team_id = 'team' WHERE id = 'other-server'").Error)
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("reject_second_execution", func(tx *gorm.DB) {
		if execution, ok := tx.Statement.Dest.(*models.ScriptExecution); ok && execution.ServerID == "other-server" {
			tx.AddError(errors.New("storage unavailable"))
		}
	}))
	_, err := svc.Execute(context.Background(), "personal", "author", "team", &dto.ExecuteScriptRequest{ServerIDs: []string{"server", "other-server"}})
	require.ErrorContains(t, err, "storage unavailable")
	var count int64
	require.NoError(t, db.Model(&models.ScriptExecution{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestScriptMutationAccessAndActiveExecution(t *testing.T) {
	svc, db := scriptFixture(t)
	ctx := context.Background()
	_, err := svc.Create(ctx, "author", &dto.CreateScriptRequest{Name: "  ", Content: "echo ok"})
	require.Error(t, err)
	for _, raw := range []string{`[]`, `{"name":1}`} {
		var request dto.UpdateScriptRequest
		require.Error(t, json.Unmarshal([]byte(raw), &request))
	}
	other, blank := "other-team", " "
	for _, req := range []*dto.UpdateScriptRequest{{TeamIDSet: true, TeamID: &other}, {Name: &blank}} {
		_, err := svc.Update(ctx, "personal", "author", "team", req)
		require.Error(t, err)
	}
	_, err = svc.Update(ctx, "team-script", "author", "team", &dto.UpdateScriptRequest{})
	require.Error(t, err)
	require.Error(t, svc.Delete(ctx, "team-script", "author", "team"))
	_, err = svc.Execute(ctx, "personal", "author", "team", &dto.ExecuteScriptRequest{})
	require.Error(t, err)
	_, err = svc.GetExecution(ctx, 99, "author", "team")
	require.Error(t, err)
	execution := &models.ScriptExecution{ScriptID: "personal", ServerID: "server", Status: models.ExecutionStatusPending}
	require.NoError(t, svc.Repos().Execution().Create(ctx, execution))
	require.ErrorContains(t, svc.Delete(ctx, "personal", "author", "team"), "active executions")
	require.NoError(t, db.Exec("UPDATE script_executions SET status='finished'").Error)
	require.NoError(t, svc.Delete(ctx, "personal", "author", "team"))
	require.NoError(t, db.Exec("DROP TABLE script_executions").Error)
	require.Error(t, svc.Delete(ctx, "team-script", "someone", "team"))
}

func TestScriptDispatchAndFailurePersistence(t *testing.T) {
	svc, db := scriptFixture(t)
	ctx := context.Background()
	req := &dto.ExecuteScriptRequest{ServerIDs: []string{"server"}}
	svc.Queue = queue.NewClient(config.RedisConfig{Address: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = svc.Queue.Close() })
	result, err := svc.Execute(ctx, "personal", "author", "team", req)
	require.NoError(t, err)
	require.Equal(t, "pending", result.Executions[0].Status)
	svc.Queue = nil
	require.NoError(t, db.Exec("CREATE TRIGGER reject_failure BEFORE UPDATE ON script_executions BEGIN SELECT RAISE(ABORT, 'record unavailable'); END").Error)
	_, err = svc.Execute(ctx, "personal", "author", "team", req)
	require.ErrorContains(t, err, "record dispatch failure")
}
