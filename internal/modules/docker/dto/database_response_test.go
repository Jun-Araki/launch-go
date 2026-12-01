package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/docker/models"
	dockertypes "github.com/kkz6/launch-go/internal/modules/docker/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
)

func TestDatabaseListResponseIncludesNamespaceWithoutCredentials(t *testing.T) {
	for _, engine := range []dockertypes.DatabaseEngine{
		dockertypes.DatabaseEnginePostgres, dockertypes.DatabaseEngineMySQL,
		dockertypes.DatabaseEngineMariaDB, dockertypes.DatabaseEngineMongo,
	} {
		t.Run(string(engine), func(t *testing.T) {
			database := &models.Database{
				Name:        "Friendly display name",
				Engine:      engine,
				Credentials: dbtype.EncryptedString(`{"Username":"private-user","Password":"private-password","Database":"actual_database"}`),
			}
			response := ToDatabaseResponse(database, false)
			body, err := json.Marshal([]DatabaseResponse{*response})
			require.NoError(t, err)
			var list []map[string]any
			require.NoError(t, json.Unmarshal(body, &list))
			require.Equal(t, "Friendly display name", list[0]["name"])
			require.Equal(t, "actual_database", list[0]["database_name"])
			for _, field := range []string{"credentials", "username", "password"} {
				require.NotContains(t, list[0], field)
			}
			require.NotContains(t, string(body), "private-user")
			require.NotContains(t, string(body), "private-password")
		})
	}
}

func TestDatabaseDetailResponseIncludesNamespaceWithoutReveal(t *testing.T) {
	database := &models.Database{
		Engine:      dockertypes.DatabaseEnginePostgres,
		Credentials: dbtype.EncryptedString(`{"username":"private-user","password":"private-password","database":"actual_database"}`),
	}
	response := ToDatabaseResponse(database, false)
	body, err := json.Marshal(response)
	require.NoError(t, err)
	var detail map[string]any
	require.NoError(t, json.Unmarshal(body, &detail))
	require.Equal(t, "actual_database", detail["database_name"])
	require.NotContains(t, detail, "credentials")
	require.NotContains(t, string(body), "private-password")
}

func TestDatabaseResponseOmitsUnknownOrRedisNamespace(t *testing.T) {
	for _, tc := range []struct {
		name        string
		engine      dockertypes.DatabaseEngine
		credentials string
	}{
		{"missing credentials", dockertypes.DatabaseEngineMongo, ""},
		{"corrupt credentials", dockertypes.DatabaseEnginePostgres, `{"Database":"unfinished"`},
		{"empty namespace", dockertypes.DatabaseEnginePostgres, `{"Database":""}`},
		{"absent namespace", dockertypes.DatabaseEngineMongo, `{"Username":"private-user","Password":"private-password"}`},
		{"null namespace", dockertypes.DatabaseEngineMongo, `{"Database":null}`},
		{"invalid namespace type", dockertypes.DatabaseEngineMongo, `{"Database":42}`},
		{"redis", dockertypes.DatabaseEngineRedis, `{"Database":"0","Password":"private-password"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := ToDatabaseResponse(&models.Database{
				Name: "Not a namespace fallback", Engine: tc.engine, Credentials: dbtype.EncryptedString(tc.credentials),
			}, false)
			require.Nil(t, response.DatabaseName)
			body, err := json.Marshal(response)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(body, &payload))
			require.NotContains(t, payload, "database_name")
			require.NotContains(t, payload, "credentials")
			require.NotContains(t, string(body), "private-password")
		})
	}
}
