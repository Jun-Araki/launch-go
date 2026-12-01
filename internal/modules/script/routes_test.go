package script

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/script/dto"
	"github.com/kkz6/launch-go/internal/modules/script/handlers"
	"github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/pkg/app"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/tests/testutil"
)

func TestScriptRoutesAndExecutionVisibility(t *testing.T) {
	db := testutil.SQLite(t, &models.Script{}, &models.ScriptExecution{})
	log := zerolog.Nop()
	module := NewModule(app.NewBuilder(app.Deps{DB: db, Logger: &log}))
	router := fiber.New()
	module.RegisterRoutes(router, func(c *fiber.Ctx) error { return c.Next() })
	routes := map[string]bool{}
	for _, r := range router.GetRoutes() {
		routes[r.Method+" "+r.Path] = true
	}
	require.True(t, routes["GET /script-executions/:id"])
	handler := handlers.NewScriptHandler(module.createService())
	probe := fiber.New()
	request := func(c *fiber.Ctx) *fiberutil.Request {
		return &fiberutil.Request{Ctx: c, TeamID: "team", UserID: "owner"}
	}
	script := &models.Script{Name: "Draft", Content: "pwd", RunAs: "local", UserID: "owner"}
	require.NoError(t, db.Create(script).Error)
	probe.Get("/scripts", func(c *fiber.Ctx) error { return handler.List(request(c)) })
	probe.Get("/scripts/:id", func(c *fiber.Ctx) error { return handler.Show(request(c)) })
	probe.Put("/scripts/:id", func(c *fiber.Ctx) error {
		name := "Updated"
		return handler.Update(request(c), &dto.UpdateScriptRequest{Name: &name})
	})
	probe.Post("/scripts/:id/execute", func(c *fiber.Ctx) error { return handler.Execute(request(c), &dto.ExecuteScriptRequest{}) })
	probe.Delete("/scripts/:id", func(c *fiber.Ctx) error { return handler.Delete(request(c)) })
	probe.Post("/scripts", func(c *fiber.Ctx) error {
		team := c.Query("team")
		return handler.Create(request(c), &dto.CreateScriptRequest{TeamID: &team, RunAs: "local", Name: "Disk usage", Content: "df -h"})
	})
	probe.Get("/scripts/:id/executions", func(c *fiber.Ctx) error { return handler.ListExecutions(request(c)) })
	probe.Get("/script-executions/:id", func(c *fiber.Ctx) error { return handler.GetExecution(request(c)) })
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/scripts", 200},
		{"GET", "/scripts/" + script.ID, 200},
		{"PUT", "/scripts/" + script.ID, 200},
		{"POST", "/scripts/" + script.ID + "/execute", 400},
		{"DELETE", "/scripts/" + script.ID, 204},
		{"GET", "/scripts/" + script.ID, 404},
		{"POST", "/scripts?team=another-team", 403}, {"POST", "/scripts?team=team", 201}, {"GET", "/scripts/missing/executions", 404}, {"GET", "/script-executions/42", 404}} {
		resp, err := probe.Test(httptest.NewRequest(tc.method, tc.path, nil))
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, tc.status, resp.StatusCode, tc.path+" "+string(body))
	}
}
