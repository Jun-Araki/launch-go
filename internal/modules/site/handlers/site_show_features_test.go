package handlers

import (
	"encoding/json"
	"github.com/valyala/fasthttp"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/repositories"
	"github.com/kkz6/launch-go/internal/modules/site/services"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	fiberctx "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/service"
)

func TestShowSiteIdentifiesManuallyConfiguredWorker(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&models.Site{}, &models.Deployment{}, &models.Queue{}, &servermodels.Cron{}, &servermodels.Daemon{}))
	site := models.Site{Address: "example.test", Type: sitetypes.SiteTypeLaravel, Path: "/srv/example"}
	site.TeamID, site.ServerID = "team", "01HF7YAT000000000000000000"
	require.NoError(t, db.Create(&site).Error)
	worker := models.Queue{Command: "php artisan queue:work", User: "launch", StopSignal: "TERM"}
	worker.SiteID, worker.ServerID, worker.TeamID = site.ID, site.ServerID, site.TeamID
	require.NoError(t, db.Create(&worker).Error)
	log := zerolog.Nop()
	handler := NewSiteHandler(services.NewSiteService(&services.ServiceDeps{ModuleDeps: service.ModuleDeps[*repositories.Registry]{Dependencies: service.Dependencies{DB: db, Logger: &log}, Repos: repositories.NewRegistry(db)}}))
	app := fiber.New()
	app.Get("/servers/:serverId/sites/:id", func(c *fiber.Ctx) error { return handler.Show(&fiberctx.Request{Ctx: c, TeamID: site.TeamID}) })
	var req fasthttp.Request
	req.SetRequestURI("/servers/" + site.ServerID + "/sites/" + site.ID)
	var ctx fasthttp.RequestCtx
	ctx.Init(&req, nil, nil)
	app.Handler()(&ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var body struct {
		Data struct {
			ManualFeatureResources map[string]string `json:"manual_feature_resources"`
		}
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body))
	require.Equal(t, map[string]string{"queue": "queues"}, body.Data.ManualFeatureResources)
}
