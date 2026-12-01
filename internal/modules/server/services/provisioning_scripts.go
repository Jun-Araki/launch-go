package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	scriptmodels "github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/modules/server/dto"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

// snapshotProvisioningScripts validates before creating the server or allocating
// any provider resources. A team cannot read another user's personal scripts.
func (s *Service) snapshotProvisioningScripts(ctx context.Context, teamID, userID string, requests []dto.ProvisioningScriptRequest) (dbtype.JSONSlice[models.ProvisioningScript], error) {
	if len(requests) > 20 {
		return nil, fiberutil.Validation("A server can have at most 20 setup scripts")
	}
	var snapshots dbtype.JSONSlice[models.ProvisioningScript]
	for i, request := range requests {
		if (request.ScriptID != "" && request.Content != "") || (request.ScriptID == "" && strings.TrimSpace(request.Content) == "") {
			return nil, fiberutil.Validation("Each setup step must select a saved script or contain an inline script")
		}
		step := models.ProvisioningScript{
			StepID:   fmt.Sprintf("setup_script_%d", i+1),
			ScriptID: request.ScriptID,
			Name:     strings.TrimSpace(request.Name),
			RunAs:    request.RunAs,
			Content:  request.Content,
		}
		if request.ScriptID != "" {
			var script scriptmodels.Script
			err := s.DB().WithContext(ctx).
				Where("id = ? AND (((team_id IS NULL OR team_id = '') AND user_id = ?) OR (team_id = ? AND team_id <> ''))", request.ScriptID, userID, teamID).
				First(&script).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, fiberutil.Validation("A selected setup script is unavailable")
			}
			if err != nil {
				return nil, fmt.Errorf("load setup script: %w", err)
			}
			step.Name = script.Name
			step.Content = script.Content
			if step.RunAs == "" {
				step.RunAs = script.RunAs.String()
			}
		}
		if step.Name == "" {
			step.Name = fmt.Sprintf("Setup script %d", i+1)
		}
		if step.RunAs == "" {
			step.RunAs = "root"
		}
		if step.RunAs != "root" && step.RunAs != "local" {
			return nil, fiberutil.Validation("Setup scripts must run as root or the server user")
		}
		if len(step.Name) > 255 || strings.ContainsAny(step.Name, "\r\n\x00") {
			return nil, fiberutil.Validation("Setup script names must be one line and at most 255 characters")
		}
		if strings.TrimSpace(step.Content) == "" || len(step.Content) > 262144 || strings.ContainsRune(step.Content, '\x00') {
			return nil, fiberutil.Validation("Setup scripts must contain Bash code and be at most 256 KiB")
		}
		// The Linux host must not receive CRLF line endings from a pasted script.
		step.Content = strings.ReplaceAll(step.Content, "\r\n", "\n")
		snapshots = append(snapshots, step)
	}
	return snapshots, nil
}
