package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/repositories"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCronJobsUseRootPrivilegesForProviderLogin(t *testing.T) {
	for _, provider := range []types.ServerProvider{types.ProviderAWS, types.ProviderCustom} {
		t.Run(string(provider), func(t *testing.T) {
			require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
				DisableForeignKeyConstraintWhenMigrating: true, Logger: logger.Default.LogMode(logger.Silent),
			})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&models.Server{}, &models.Cron{}, &models.Task{}))
			ip := "192.0.2.10"
			server := models.Server{Name: "Cron host", Provider: provider, PublicIPv4: &ip, PrivateKey: dbtype.EncryptedString("fixture-private-key")}
			server.TeamID = "team"
			require.NoError(t, db.Create(&server).Error)
			cron := models.Cron{User: "root", Expression: "* * * * *", ScriptContent: "echo {{server_name}}"}
			cron.ID = "cron-job"
			cron.ServerID = server.ID
			cron.Command = dbtype.EncryptedString("/bin/bash -- " + taskrunner.ShellQuote(cron.ScriptPath()))
			require.NoError(t, db.Create(&cron).Error)
			fake := taskrunner.NewFakeDispatcher()
			log := zerolog.Nop()
			deps := NewJobDepsWithParams(db, repositories.NewRegistry(db), &log, nil, fake, nil, nil)
			install := InstallCronJob{Deps: deps, Payload: InstallCronPayload{ServerID: server.ID, CronID: cron.ID}}
			require.NoError(t, install.Handle(context.Background()))
			stored, err := deps.Repos.Cron().FindByID(context.Background(), cron.ID)
			require.NoError(t, err)
			require.True(t, stored.IsInstalled())
			require.NoError(t, db.Model(&cron).Update("uninstallation_requested_at", time.Now()).Error)
			require.NoError(t, install.Handle(context.Background()))
			require.Equal(t, 1, fake.ExecutionCount())
			require.Equal(t, cron.ScriptContent, stored.ScriptContent, "interpolation must not mutate the saved snapshot")
			require.Contains(t, fake.LastExecution().Script, "Cron host")
			uninstall := UninstallCronJob{Deps: deps, Payload: UninstallCronPayload{ServerID: server.ID, CronID: cron.ID}}
			require.NoError(t, uninstall.Handle(context.Background()))
			_, err = deps.Repos.Cron().FindByID(context.Background(), cron.ID)
			require.Error(t, err)
			require.Equal(t, 2, fake.ExecutionCount())
			for _, execution := range fake.Executions {
				require.Equal(t, server.RootUsername(), execution.AsUser)
				if provider == types.ProviderAWS {
					require.Contains(t, execution.Script, "exec sudo -n -- bash -c ")
				} else {
					require.NotContains(t, execution.Script, "exec sudo")
				}
			}
		})
	}
}
