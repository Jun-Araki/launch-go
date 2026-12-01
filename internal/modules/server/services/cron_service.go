package services

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/pkg/cronutil"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	pkgjobs "github.com/kkz6/launch-go/internal/pkg/jobs"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/util"
	"gorm.io/gorm"

	"github.com/hibiken/asynq"

	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	"github.com/kkz6/launch-go/internal/pkg/launch/activity"
)

const defaultCronUser = "root"

// ListCrons lists all visible cron jobs for a server. Signature matches
// IndexNestedFunc.
func (s *Service) ListCrons(ctx context.Context, serverID, teamID string) ([]dto.CronResponse, error) {
	if _, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID); err != nil {
		return nil, err
	}
	crons, err := s.repos.Cron().FindVisibleByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]dto.CronResponse, len(crons))
	for i := range crons {
		out[i] = dto.ToCronResponse(&crons[i])
	}
	return out, nil
}

// CreateCron creates a new cron job and returns the response DTO.
// Signature matches CreateNestedFunc.
func (s *Service) CreateCron(ctx context.Context, serverID, teamID, userID string, req *dto.CreateCronRequest) (dto.CronResponse, error) {
	cron, err := s.createCron(ctx, serverID, teamID, userID, req)
	if err != nil {
		return dto.CronResponse{}, err
	}
	return dto.ToCronResponse(cron), nil
}

// CreateCronRaw is the model-returning entrypoint preserved for
// cross-module callers (e.g. site provisioning). HTTP handlers should
// use CreateCron (DTO-returning).
func (s *Service) CreateCronRaw(ctx context.Context, serverID, teamID string, req *dto.CreateCronRequest) (*models.Cron, error) {
	return s.createCron(ctx, serverID, teamID, "", req)
}

func (s *Service) createCron(ctx context.Context, serverID, teamID, userID string, req *dto.CreateCronRequest) (*models.Cron, error) {
	server, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID)
	if err != nil {
		return nil, err
	}
	if req.SiteID != nil {
		var count int64
		if err := s.DB().WithContext(ctx).Table("sites").
			Where("id = ? AND server_id = ? AND uninstallation_requested_at IS NULL", *req.SiteID, server.ID).
			Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, fiberutil.NotFound("Site not found")
		}
	}

	user := defaultCronUser
	if req.User != "" {
		user = req.User
	}

	frequency := ""
	if req.Frequency != nil {
		frequency = *req.Frequency
	}

	cron := &models.Cron{
		SiteID:     req.SiteID,
		User:       user,
		Expression: req.Expression,
		Command:    dbtype.EncryptedString(req.Command),
		Frequency:  frequency,
		Hidden:     false,
	}
	cron.ID = util.NewULID()
	cron.ServerID = serverID
	if err := s.setCronSource(ctx, cron, req.Command, req.ScriptID, req.ScriptContent, userID, teamID, req.User == ""); err != nil {
		return nil, err
	}
	if err := validateCron(cron, server); err != nil {
		return nil, err
	}

	if err := s.repos.Cron().Create(ctx, cron); err != nil {
		return nil, err
	}

	if err := s.dispatchCronInstallJob(server, cron); err != nil {
		_ = s.repos.Cron().Delete(ctx, cron.ID)
		return nil, err
	}

	activity.RecordWithLog(ctx, "server", "created", userID, cron, "Cron job was created")
	s.BroadcastToTeam(server.TeamID, "cron.created", map[string]interface{}{
		"id":        cron.ID,
		"server_id": serverID,
	})

	return cron, nil
}

// UpdateCron updates a cron job and returns the response DTO. Signature
// matches UpdateNestedFunc: (ctx, id, parentID, teamID, userID, req).
func (s *Service) UpdateCron(ctx context.Context, cronID, serverID, teamID, userID string, req *dto.UpdateCronRequest) (dto.CronResponse, error) {
	server, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID)
	if err != nil {
		return dto.CronResponse{}, err
	}

	cron, err := s.repos.Cron().FindByIDAndServer(ctx, cronID, serverID)
	if err != nil {
		return dto.CronResponse{}, err
	}

	if cron.IsInstalling() || cron.IsUninstalling() {
		return dto.CronResponse{}, fiberutil.Conflict("Wait for the current cron job operation to finish")
	}
	previous := *cron
	if req.User != nil {
		cron.User = *req.User
	}
	if req.Expression != nil {
		cron.Expression = *req.Expression
	}
	if req.Command != nil || req.ScriptID != nil || req.ScriptContent != nil {
		command := ""
		if req.Command != nil {
			command = *req.Command
		}
		if err := s.setCronSource(ctx, cron, command, req.ScriptID, req.ScriptContent, userID, teamID, false); err != nil {
			return dto.CronResponse{}, err
		}
	}
	if req.Frequency != nil {
		cron.Frequency = *req.Frequency
	}

	if err := validateCron(cron, server); err != nil {
		return dto.CronResponse{}, err
	}
	cron.InstalledAt = nil
	cron.InstallationFailedAt = nil
	// Claim the install state atomically, so concurrent editors cannot both
	// accept updates while a worker is applying the previous version.
	claim := s.DB().WithContext(ctx).Model(&models.Cron{}).
		Where("id = ? AND uninstallation_requested_at IS NULL AND (installed_at IS NOT NULL OR installation_failed_at IS NOT NULL)", cron.ID).
		Select("*").Updates(cron)
	if claim.Error != nil {
		return dto.CronResponse{}, claim.Error
	}
	if claim.RowsAffected != 1 {
		return dto.CronResponse{}, fiberutil.Conflict("Wait for the current cron job operation to finish")
	}
	if err := s.dispatchCronInstallJob(server, cron); err != nil {
		_ = s.repos.Cron().Update(ctx, &previous)
		return dto.CronResponse{}, err
	}

	activity.RecordWithLog(ctx, "server", "updated", userID, cron, "Cron job was updated")
	s.BroadcastToTeam(teamID, "cron.updated", map[string]interface{}{
		"id":        cron.ID,
		"server_id": serverID,
	})

	return dto.ToCronResponse(cron), nil
}

// DeleteCron deletes a cron job. Signature matches DeleteNestedFunc:
// (ctx, id, parentID, teamID, userID).
func (s *Service) DeleteCron(ctx context.Context, cronID, serverID, teamID, userID string) error {
	_ = userID
	server, err := s.repos.Server().FindByIDAndTeam(ctx, serverID, teamID)
	if err != nil {
		return err
	}

	cron, err := s.repos.Cron().FindByIDAndServer(ctx, cronID, serverID)
	if err != nil {
		return err
	}

	if cron.IsInstalling() || cron.IsUninstalling() {
		return fiberutil.Conflict("Wait for the current cron job operation to finish")
	}
	activity.RecordWithLog(ctx, "server", "deleted", "", cron, "Cron job deletion requested")

	// Failed installations may have created a script on the host. Claim the
	// same idle state as updates so an install cannot race with this cleanup.
	previous := *cron
	claim := s.DB().WithContext(ctx).Model(&models.Cron{}).
		Where("id = ? AND uninstallation_requested_at IS NULL AND (installed_at IS NOT NULL OR installation_failed_at IS NOT NULL)", cron.ID).
		Updates(map[string]any{"uninstallation_requested_at": time.Now(), "uninstallation_failed_at": nil})
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected != 1 {
		return fiberutil.Conflict("Wait for the current cron job operation to finish")
	}
	if err := s.dispatchCronUninstallJob(server, cron); err != nil {
		_ = s.repos.Cron().Update(ctx, &previous)
		return err
	}

	s.BroadcastToTeam(teamID, "cron.deleted", map[string]interface{}{
		"id":        cronID,
		"server_id": serverID,
	})
	return nil
}

func (s *Service) dispatchCronInstallJob(server *models.Server, cron *models.Cron) error {
	return s.MustDispatchWithOptions(func() (*asynq.Task, error) {
		return jobs.NewInstallCronTask(server.ID, cron.ID, nil)
	}, asynq.TaskID(pkgjobs.Dedup("install_cron", server.ID, cron.ID, util.NewULID())))
}

func (s *Service) dispatchCronUninstallJob(server *models.Server, cron *models.Cron) error {
	return s.MustDispatchWithOptions(func() (*asynq.Task, error) {
		return jobs.NewUninstallCronTask(server.ID, cron.ID, nil)
	}, asynq.TaskID(pkgjobs.Dedup("uninstall_cron", server.ID, cron.ID, util.NewULID())))
}

// CountCronsBySite counts cron jobs associated with a site.
func (s *Service) CountCronsBySite(ctx context.Context, siteID string) (int64, error) {
	return s.repos.Cron().CountBySite(ctx, siteID)
}

// setCronSource copies a reusable template rather than keeping a live dependency.
// Deleting or editing the template cannot silently alter a scheduled command.
func (s *Service) setCronSource(ctx context.Context, target *models.Cron, command string, scriptID, content *string, userID, teamID string, useScriptUser bool) error {
	sources := 0
	if strings.TrimSpace(command) != "" {
		sources++
	}
	if scriptID != nil {
		sources++
	}
	if content != nil {
		sources++
	}
	if sources != 1 {
		return fiberutil.BadRequest("Choose exactly one command, saved script, or inline script")
	}

	target.Command = ""
	target.ScriptID = nil
	target.ScriptName = ""
	target.ScriptContent = ""
	if scriptID != nil {
		if *scriptID == "" {
			return fiberutil.BadRequest("Select a saved script")
		}
		var script scriptmodels.Script
		// Personal scripts belong only to their author. Team scripts belong only
		// to the selected team, even if authored by this user in another team.
		err := s.DB().WithContext(ctx).Where("id = ? AND (team_id = ? OR ((team_id IS NULL OR team_id = '') AND user_id = ? AND user_id <> ''))", *scriptID, teamID, userID).First(&script).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fiberutil.NotFound("Script not found")
		}
		if err != nil {
			return err
		}
		target.ScriptID = &script.ID
		target.ScriptName = script.Name
		target.ScriptContent = dbtype.EncryptedString(strings.ReplaceAll(script.Content, "\r\n", "\n"))
		if useScriptUser {
			target.User = script.RunAs.String()
		}
	} else if content != nil {
		target.ScriptContent = dbtype.EncryptedString(strings.ReplaceAll(*content, "\r\n", "\n"))
	} else {
		target.Command = dbtype.EncryptedString(command)
	}
	if scriptID != nil || content != nil {
		target.Command = dbtype.EncryptedString("/bin/bash -- " + taskrunner.ShellQuote(target.ScriptPath()))
		body := target.ScriptContent.String()
		if strings.TrimSpace(body) == "" || len(body) > 1024*1024 || strings.ContainsRune(body, 0) {
			return fiberutil.BadRequest("Script content must be nonempty and no larger than 1 MiB")
		}
	}
	return nil
}

var cronUnixUser = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,31}\$?$`)

func validateCron(cron *models.Cron, server *models.Server) error {
	if cron.User == "local" {
		if server.Username == nil || *server.Username == "" {
			return fiberutil.BadRequest("Server has no local user")
		}
		cron.User = *server.Username
	}
	if !cronUnixUser.MatchString(cron.User) {
		return fiberutil.BadRequest("Invalid Unix user")
	}
	fields := strings.Fields(cron.Expression)
	if len(fields) != 5 || strings.ContainsAny(cron.Expression, "\r\n\x00?") {
		return fiberutil.BadRequest("Use a valid five-field cron expression")
	}
	cron.Expression = strings.Join(fields, " ")
	if cronutil.Validate(cron.Expression) != nil {
		return fiberutil.BadRequest("Use a valid five-field cron expression")
	}
	if cron.Source() == "command" && (strings.TrimSpace(cron.Command.String()) == "" || strings.ContainsAny(cron.Command.String(), "\r\n\x00")) {
		return fiberutil.BadRequest("Command must be a single line; use an inline script for multiple lines")
	}
	return nil
}
