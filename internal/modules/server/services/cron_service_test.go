package services

import (
	"context"
	"testing"

	"github.com/kkz6/launch-go/internal/database/serializers"
	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
	scripttypes "github.com/kkz6/launch-go/internal/modules/script/types"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func cronFixture(t *testing.T) (*Service, *gorm.DB, models.Server) {
	t.Helper()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	svc, db, server := serverDeleteFixture(t, types.ProviderCustom)
	require.NoError(t, db.AutoMigrate(&models.Cron{}, &scriptmodels.Script{}))
	return svc, db, server
}

func TestCronSavedTemplateScopeSnapshotAndScheduleUpdate(t *testing.T) {
	svc, db, server := cronFixture(t)
	attachTestQueue(t, svc)
	local := "launch"
	server.Username = &local
	require.NoError(t, db.Save(&server).Error)
	script := scriptmodels.Script{BaseModel: basemodels.BaseModel{ID: "01JGLOBAL"}, UserID: "author", TeamID: &server.TeamID, Name: "Nightly maintenance", RunAs: scripttypes.RunAsUserLocal, Content: "echo {{server_name}}\nprintf '%s\\n' done"}
	require.NoError(t, db.Create(&script).Error)
	ctx := context.Background()
	result, err := svc.CreateCron(ctx, server.ID, server.TeamID, "teammate", &dto.CreateCronRequest{Expression: "0 2 * * *", ScriptID: &script.ID})
	require.NoError(t, err)
	require.Equal(t, "saved_script", result.Source)
	require.Equal(t, "launch", result.User)
	require.Equal(t, script.Content, result.ScriptContent)
	original := script.Content
	script.Content = "echo modified"
	require.NoError(t, db.Save(&script).Error)
	// Once installed, the queue no longer has the initial task. Updating the
	// schedule must explicitly enqueue a new installation.
	pending, err := svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Zero(t, pending[0].MaxRetry)
	require.NoError(t, svc.Queue.Inspector().DeleteTask(queue.QueueDefault, pending[0].ID))
	require.NoError(t, svc.repos.Cron().MarkAsInstalled(ctx, result.ID))
	expression := "0 3 * * *"
	updated, err := svc.UpdateCron(ctx, result.ID, server.ID, server.TeamID, "teammate", &dto.UpdateCronRequest{Expression: &expression})
	require.NoError(t, err)
	require.Equal(t, original, updated.ScriptContent)
	require.Equal(t, expression, updated.Expression)
	pending, err = svc.Queue.Inspector().ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	// Removing the source template does not remove or mutate its saved copy.
	require.NoError(t, db.Delete(&script).Error)
	stored, err := svc.repos.Cron().FindByID(ctx, result.ID)
	require.NoError(t, err)
	require.Equal(t, original, stored.ScriptContent.String())
	require.NoError(t, svc.repos.Cron().MarkAsInstalled(ctx, result.ID))
	body := "echo inline"
	updated, err = svc.UpdateCron(ctx, result.ID, server.ID, server.TeamID, "teammate", &dto.UpdateCronRequest{ScriptContent: &body})
	require.NoError(t, err)
	require.Equal(t, "inline_script", updated.Source)
	require.Nil(t, updated.ScriptID)
}

func TestCronRejectsForeignScriptsAndConflictingSources(t *testing.T) {
	svc, db, server := cronFixture(t)
	otherTeam := "other-team"
	for _, script := range []scriptmodels.Script{
		{BaseModel: basemodels.BaseModel{ID: "private"}, UserID: "other-user", Name: "private", RunAs: scripttypes.RunAsUserRoot, Content: "echo private"},
		{BaseModel: basemodels.BaseModel{ID: "other-team"}, UserID: "current-user", TeamID: &otherTeam, Name: "foreign", RunAs: scripttypes.RunAsUserRoot, Content: "echo team"},
	} {
		require.NoError(t, db.Create(&script).Error)
		_, err := svc.CreateCron(context.Background(), server.ID, server.TeamID, "current-user", &dto.CreateCronRequest{Expression: "* * * * *", ScriptID: &script.ID})
		require.Error(t, err)
	}
	body := "echo script"
	for _, req := range []dto.CreateCronRequest{
		{Expression: "* * * * *"},
		{Expression: "* * * * *", Command: "echo hi", ScriptContent: &body},
		{Expression: "* * * * *", Command: "echo hi\necho injected"},
		{Expression: "* * * * *\n* * * * *", Command: "echo hi"},
		{Expression: "99 * * * *", Command: "echo hi"},
		{Expression: "TZ=UTC", Command: "echo hi"},
		{Expression: "CRON_TZ=UTC 0 * * * *", Command: "echo hi"},
		{Expression: "0 0 ? * *", Command: "echo hi"},
		{Expression: "* * * * *", Command: "echo hi", User: "root; touch /tmp/owned"},
	} {
		_, err := svc.CreateCron(context.Background(), server.ID, server.TeamID, "current-user", &req)
		require.Error(t, err)
	}
	var count int64
	require.NoError(t, db.Model(&models.Cron{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestCronQueueFailureDoesNotReportSavedSchedule(t *testing.T) {
	svc, db, server := cronFixture(t)
	result := models.Cron{User: "root", Expression: "* * * * *", Command: "echo original"}
	result.ServerID = server.ID
	require.NoError(t, db.Create(&result).Error)
	require.NoError(t, svc.repos.Cron().MarkAsInstalled(context.Background(), result.ID))
	changed := "echo updated"
	_, err := svc.UpdateCron(context.Background(), result.ID, server.ID, server.TeamID, "author", &dto.UpdateCronRequest{Command: &changed})
	require.Error(t, err)
	stored, err := svc.repos.Cron().FindByID(context.Background(), result.ID)
	require.NoError(t, err)
	require.Equal(t, "echo original", stored.Command.String())
	require.Error(t, svc.DeleteCron(context.Background(), result.ID, server.ID, server.TeamID, "author"))
	stored, err = svc.repos.Cron().FindByID(context.Background(), result.ID)
	require.NoError(t, err)
	require.Nil(t, stored.UninstallationRequestedAt)
	_, err = svc.CreateCron(context.Background(), server.ID, server.TeamID, "author", &dto.CreateCronRequest{Expression: "* * * * *", Command: "echo new"})
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Model(&models.Cron{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestCronSourceSnapshotsEncryptsAndResolvesLocalUser(t *testing.T) {
	svc, db, server := cronFixture(t)
	username := "launch"
	server.Username = &username
	script := scriptmodels.Script{UserID: "owner", Name: "Personal script", RunAs: scripttypes.RunAsUserLocal, Content: "echo {{server_name}}\r\nprintf '%s\\n' '100%'"}
	require.NoError(t, db.Create(&script).Error)
	target := models.Cron{User: "root", Expression: "0 2 * * *"}
	target.ID = "snapshot"
	target.ServerID = server.ID
	require.NoError(t, svc.setCronSource(context.Background(), &target, "", &script.ID, nil, "owner", server.TeamID, true))
	require.NoError(t, validateCron(&target, &server))
	require.Equal(t, username, target.User)
	require.Equal(t, "saved_script", target.Source())
	require.NotContains(t, target.ScriptContent.String(), "\r")
	require.NoError(t, db.Create(&target).Error)
	var ciphertext string
	require.NoError(t, db.Raw("SELECT script_content FROM crons WHERE id = ?", target.ID).Scan(&ciphertext).Error)
	require.NotContains(t, ciphertext, "server_name")
	require.NoError(t, db.Delete(&script).Error)
	stored, err := svc.repos.Cron().FindByID(context.Background(), target.ID)
	require.NoError(t, err)
	require.Equal(t, target.ScriptContent, stored.ScriptContent)
}

func TestCronBusyOperationsCannotOverwriteOrDeletePendingInstall(t *testing.T) {
	svc, db, server := cronFixture(t)
	pending := models.Cron{User: "root", Expression: "* * * * *", Command: "echo original"}
	pending.ServerID = server.ID
	require.NoError(t, db.Create(&pending).Error)
	command := "echo changed"
	_, err := svc.UpdateCron(context.Background(), pending.ID, server.ID, server.TeamID, "author", &dto.UpdateCronRequest{Command: &command})
	require.ErrorContains(t, err, "Wait for the current cron job operation")
	require.ErrorContains(t, svc.DeleteCron(context.Background(), pending.ID, server.ID, server.TeamID, "author"), "Wait for the current cron job operation")
	stored, err := svc.repos.Cron().FindByID(context.Background(), pending.ID)
	require.NoError(t, err)
	require.Equal(t, "echo original", stored.Command.String())
}

func TestCronRejectsSitesOutsideTargetServerAndSitesBeingDeleted(t *testing.T) {
	svc, db, server := cronFixture(t)
	other := server
	other.ID = "other-server"
	require.NoError(t, db.Create(&other).Error)
	require.NoError(t, db.Exec("INSERT INTO sites (id, server_id) VALUES (?, ?)", "foreign-site", other.ID).Error)
	require.NoError(t, db.Exec("INSERT INTO sites (id, server_id, uninstallation_requested_at) VALUES (?, ?, CURRENT_TIMESTAMP)", "deleting-site", server.ID).Error)
	for _, siteID := range []string{"foreign-site", "deleting-site", "missing-site"} {
		_, err := svc.CreateCron(context.Background(), server.ID, server.TeamID, "author", &dto.CreateCronRequest{
			SiteID: &siteID, Expression: "* * * * *", Command: "echo maintenance",
		})
		require.ErrorContains(t, err, "Site not found")
	}
	var count int64
	require.NoError(t, db.Model(&models.Cron{}).Count(&count).Error)
	require.Zero(t, count)
}

func TestCronRejectsUnusableSourcesAndPreservesInstalledVersion(t *testing.T) {
	svc, db, server := cronFixture(t)
	attachTestQueue(t, svc)
	ctx := context.Background()
	cron, err := svc.CreateCronRaw(ctx, server.ID, server.TeamID, &dto.CreateCronRequest{Expression: "* * * * *", Command: "echo old"})
	require.NoError(t, err)
	require.NoError(t, svc.repos.Cron().MarkAsInstalled(ctx, cron.ID))
	empty, invalid := "", "bad user"
	for _, req := range []*dto.UpdateCronRequest{{ScriptContent: &empty}, {ScriptID: &empty}, {User: &invalid}} {
		_, err = svc.UpdateCron(ctx, cron.ID, server.ID, server.TeamID, "owner", req)
		require.Error(t, err)
	}
	local := models.Cron{User: "local"}
	require.ErrorContains(t, validateCron(&local, &models.Server{}), "no local user")
	require.NoError(t, db.Exec("DROP TABLE sites").Error)
	_, err = svc.CreateCronRaw(ctx, server.ID, server.TeamID, &dto.CreateCronRequest{SiteID: &server.ID})
	require.Error(t, err)
	require.NoError(t, db.Exec("DROP TABLE scripts").Error)
	_, err = svc.UpdateCron(ctx, cron.ID, server.ID, server.TeamID, "owner", &dto.UpdateCronRequest{ScriptID: &server.ID})
	require.Error(t, err)
	_, err = svc.snapshotProvisioningScripts(ctx, server.TeamID, "owner", []dto.ProvisioningScriptRequest{{ScriptID: server.ID}})
	require.ErrorContains(t, err, "load setup script")
	for _, action := range []string{"SELECT RAISE(IGNORE)", "SELECT RAISE(ABORT,'write failed')"} {
		require.NoError(t, db.Exec("CREATE TRIGGER block_claim BEFORE UPDATE ON crons BEGIN "+action+"; END").Error)
		_, err = svc.UpdateCron(ctx, cron.ID, server.ID, server.TeamID, "owner", &dto.UpdateCronRequest{})
		require.Error(t, err)
		require.Error(t, svc.DeleteCron(ctx, cron.ID, server.ID, server.TeamID, "owner"))
		require.NoError(t, db.Exec("DROP TRIGGER block_claim").Error)
	}
	require.NoError(t, svc.DeleteCron(ctx, cron.ID, server.ID, server.TeamID, "owner"))
}
