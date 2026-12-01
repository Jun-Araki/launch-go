package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/site/dto"
	"github.com/kkz6/launch-go/internal/modules/site/jobs"
	"github.com/kkz6/launch-go/internal/modules/site/models"
	"github.com/kkz6/launch-go/internal/modules/site/repositories"
	sitetypes "github.com/kkz6/launch-go/internal/modules/site/types"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/service"
)

func TestQueueServiceStoresSitePHPBinaryInCommand(t *testing.T) {
	db, err := gorm.Open(
		sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"),
		&gorm.Config{
			DisableForeignKeyConstraintWhenMigrating: true,
			Logger:                                   gormlogger.Default.LogMode(gormlogger.Silent),
		},
	)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.Site{}, &models.Queue{}, &servermodels.Cron{}, &servermodels.Daemon{}))

	phpVersion := sitetypes.PhpVersion84
	site := &models.Site{
		BaseModel:  basemodels.BaseModel{ID: "site-1"},
		Address:    "example.test",
		Type:       sitetypes.SiteTypeLaravel,
		TLSSetting: sitetypes.TLSSettingAuto,
		User:       "launch",
		Path:       "/home/launch/example.test",
		WebFolder:  "public",
		PhpVersion: &phpVersion,
	}
	site.ServerID = "server-1"
	site.TeamID = "team-1"
	site.UserID = "user-1"
	require.NoError(t, db.Create(site).Error)

	logger := zerolog.Nop()
	deps := &ServiceDeps{
		ModuleDeps: service.ModuleDeps[*repositories.Registry]{
			Dependencies: service.Dependencies{
				DB:     db,
				Logger: &logger,
			},
			Repos: repositories.NewRegistry(db),
		},
	}
	queueService := NewQueueService(deps)
	_, err = queueService.Create(
		context.Background(),
		site.ID,
		site.ServerID,
		site.TeamID,
		"user-1",
		&dto.CreateQueueRequest{
			QueueConnection:       "redis",
			Queue:                 "default",
			RestSecondsOnEmpty:    3,
			MaxSecondsPerJob:      60,
			FailedJobDelaySeconds: 3,
		},
	)
	require.NoError(t, err)

	var queue models.Queue
	require.NoError(t, db.First(&queue).Error)
	require.Equal(
		t,
		"php8.4 /home/launch/example.test/repository/artisan queue:work",
		queue.Command,
	)
	featureService := NewFeatureService(deps)
	err = featureService.EnableFeature(context.Background(), site.ID, site.ServerID, site.TeamID, nil, jobs.FeatureQueue, EnableFeatureOptions{})
	require.ErrorContains(t, err, "already configured")
	var count int64
	require.NoError(t, db.Model(&models.Queue{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestListQueuesSchedulesOneHealthCheckForUncheckedInstalledWorkers(t *testing.T) {
	ctx := context.Background()
	siteService, db := siteDeleteFixture(t)
	attachSiteDeleteQueue(t, siteService)
	service := NewQueueService(siteService.ServiceDeps())
	service.Queue = siteService.Queue
	require.NoError(t, db.AutoMigrate(&models.Queue{}))
	now := time.Now()
	worker := models.Queue{
		Command: "php artisan queue:work", QueueName: "default", QueueConnection: "database",
		User: "launch", StopSignal: "TERM",
	}
	worker.SiteID, worker.ServerID, worker.TeamID = "site", "server", "team"
	worker.InstalledAt = &now
	require.NoError(t, db.Create(&worker).Error)

	_, err := service.List(ctx, "site", "server", "other-team")
	require.Error(t, err)
	names, err := service.Queue.Inspector().Queues()
	require.NoError(t, err)
	require.Empty(t, names)

	for range 2 {
		workers, err := service.List(ctx, "site", "server", "team")
		require.NoError(t, err)
		require.Len(t, workers, 1)
	}
	tasks, err := service.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, jobs.TypeSyncQueues, tasks[0].Type)
	var payload jobs.SyncQueuesPayload
	require.NoError(t, json.Unmarshal(tasks[0].Payload, &payload))
	require.Equal(t, "site", payload.SiteID)
	require.Equal(t, jobs.SyncQueuesTriggerStartup, payload.Trigger)
}
