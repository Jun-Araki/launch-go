package handlers

import (
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
)

func TestScriptExecutionObserversNeverStartRemoteCommands(t *testing.T) {
	for _, actor := range []struct {
		name   string
		role   string
		claims jwt.MapClaims
	}{
		{name: "member", role: "member"},
		{name: "read-only owner", role: "owner", claims: jwt.MapClaims{
			"read_only": true, "impersonation_sid": "spectate-session", "impersonator_id": "staff-user",
		}},
	} {
		for _, status := range []scriptmodels.ExecutionStatus{scriptmodels.ExecutionStatusPending, scriptmodels.ExecutionStatusFinished} {
			t.Run(actor.name+"/"+string(status), func(t *testing.T) {
				endpoint, db := socketAuthFixture(t, actor.role, true)
				require.NoError(t, db.Exec("CREATE TABLE scripts (id TEXT PRIMARY KEY, user_id TEXT, team_id TEXT, name TEXT, user TEXT, content TEXT)").Error)
				require.NoError(t, db.Exec("CREATE TABLE script_executions (id INTEGER PRIMARY KEY, script_id TEXT, server_id TEXT, status TEXT, exit_code INTEGER, output TEXT, started_at DATETIME, finished_at DATETIME, updated_at DATETIME)").Error)
				require.NoError(t, db.Exec("INSERT INTO scripts VALUES ('script-1', 'author-user', 'team-1', 'Shared script', 'root', 'echo hello')").Error)
				require.NoError(t, db.Exec("INSERT INTO script_executions (id, script_id, server_id, status) VALUES (1, 'script-1', 'server-1', ?)", status).Error)
				const output = "Previously stored output\n"
				if status == scriptmodels.ExecutionStatusFinished {
					require.NoError(t, db.Exec("UPDATE script_executions SET output = ?, exit_code = 0 WHERE id = 1", output).Error)
				}
				connection := dialAuthenticatedSocket(t, endpoint+"/scripts/execute", url.Values{"executionId": {"1"}}, actor.claims)
				_, message, err := connection.ReadMessage()
				require.NoError(t, err)
				if status == scriptmodels.ExecutionStatusPending {
					require.JSONEq(t, `{"type":"pending","status":"pending"}`, string(message))
				} else {
					require.JSONEq(t, `{"type":"output","output":"Previously stored output\n"}`, string(message))
					_, completed, err := connection.ReadMessage()
					require.NoError(t, err)
					require.JSONEq(t, `{"type":"completed","status":"finished","exit_code":0}`, string(completed))
				}
				var stored scriptmodels.ScriptExecution
				require.NoError(t, db.First(&stored, 1).Error)
				require.Equal(t, status, stored.Status)
				require.Nil(t, stored.StartedAt, "reading a socket must not start an unauthorized execution")
				require.Nil(t, stored.FinishedAt)
				if status == scriptmodels.ExecutionStatusPending {
					require.Nil(t, stored.Output)
					require.Nil(t, stored.ExitCode)
				} else {
					require.NotNil(t, stored.Output)
					require.Equal(t, output, *stored.Output)
				}
			})
		}
	}
}

func TestScriptExecutionStreamsWorkerUpdatesAndReconnects(t *testing.T) {
	endpoint, db := socketAuthFixture(t, "editor", true)
	require.NoError(t, db.Exec("CREATE TABLE scripts (id TEXT PRIMARY KEY, user_id TEXT, team_id TEXT, name TEXT, user TEXT, content TEXT)").Error)
	require.NoError(t, db.Exec("CREATE TABLE script_executions (id INTEGER PRIMARY KEY, script_id TEXT, server_id TEXT, status TEXT, exit_code INTEGER, output TEXT, started_at DATETIME, finished_at DATETIME, updated_at DATETIME)").Error)
	require.NoError(t, db.Exec("INSERT INTO scripts VALUES ('script-1', 'author-user', 'team-1', 'Shared script', 'root', 'echo hello')").Error)
	require.NoError(t, db.Exec("INSERT INTO script_executions (id, script_id, server_id, status) VALUES (1, 'script-1', 'server-1', 'pending')").Error)
	query := url.Values{"executionId": {"1"}}
	connection := dialAuthenticatedSocket(t, endpoint+"/scripts/execute", query, nil)
	_, pending, err := connection.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"pending","status":"pending"}`, string(pending))
	// An observer leaves before execution; the worker owns all state changes.
	require.NoError(t, connection.Close())
	require.NoError(t, db.Exec("UPDATE script_executions SET status = 'running', output = ? WHERE id = 1", "{\"type\":\"completed\"}\n").Error)
	observer := dialAuthenticatedSocket(t, endpoint+"/scripts/execute", query, nil)
	require.NoError(t, observer.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, output, err := observer.ReadMessage()
	require.NoError(t, err)
	var envelope map[string]any
	require.NoError(t, json.Unmarshal(output, &envelope))
	require.Equal(t, "output", envelope["type"])
	require.Equal(t, "{\"type\":\"completed\"}\n", envelope["output"])
	_, started, err := observer.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"started","status":"running"}`, string(started))
	require.NoError(t, db.Exec("UPDATE script_executions SET status = 'finished', output = ?, exit_code = 0 WHERE id = 1", "{\"type\":\"completed\"}\ndone\n").Error)
	_, delta, err := observer.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"output","output":"done\n"}`, string(delta))
	_, completed, err := observer.ReadMessage()
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"completed","status":"finished","exit_code":0}`, string(completed))
}

func TestExecutionObserverStopsOnFailureOrRevocation(t *testing.T) {
	for _, withOutput := range []bool{false, true} {
		cursor := scriptExecutionCursor{}
		execution := scriptmodels.ScriptExecution{Status: scriptmodels.ExecutionStatusRunning}
		if withOutput {
			output := "hello"
			execution.Output = &output
		}
		require.False(t, cursor.sendUpdates(&execution, func(map[string]any) bool { return false }))
		require.Zero(t, cursor.offset)
		require.Empty(t, cursor.status)
	}
	for _, withGate := range []bool{false, true} {
		endpoint, db := socketAuthFixture(t, "editor", withGate)
		query := url.Values{"executionId": {"1"}}
		observer := dialAuthenticatedSocket(t, endpoint+"/scripts/execute", query, nil)
		_, message, err := observer.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(message), `"type":"error"`)
		if !withGate {
			continue
		}
		require.NoError(t, db.Exec("CREATE TABLE scripts(id TEXT PRIMARY KEY,user_id TEXT,team_id TEXT)").Error)
		require.NoError(t, db.Exec("INSERT INTO scripts VALUES ('visible','owner','team-1')").Error)
		require.NoError(t, db.Exec("CREATE TABLE script_executions(id INTEGER PRIMARY KEY, script_id TEXT, server_id TEXT,status TEXT)").Error)
		require.NoError(t, db.Exec("INSERT INTO script_executions VALUES (1,'visible','server-1','running')").Error)
		observer = dialAuthenticatedSocket(t, endpoint+"/scripts/execute", query, nil)
		_, message, err = observer.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(message), `"started"`)
		require.NoError(t, db.Exec("DELETE FROM scripts").Error)
		_, message, err = observer.ReadMessage()
		require.NoError(t, err)
		require.Contains(t, string(message), "Execution not found")
	}
}
