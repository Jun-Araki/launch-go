package services

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/oklog/ulid/v2"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/script/dto"
	"github.com/kkz6/launch-go/internal/modules/script/jobs"
	"github.com/kkz6/launch-go/internal/modules/script/models"
	servermodels "github.com/kkz6/launch-go/internal/modules/server/models"
	servertypes "github.com/kkz6/launch-go/internal/modules/server/types"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

// ScriptService handles business logic for scripts
type ScriptService struct {
	*BaseService
}

// NewScriptService creates a new script service
func NewScriptService(deps *ServiceDeps) *ScriptService {
	return &ScriptService{
		BaseService: NewBaseService(deps),
	}
}

// List returns all scripts accessible to the user
func (s *ScriptService) List(ctx context.Context, userID, teamID string) ([]models.Script, error) {
	return s.Repos().Script().FindByUserOrTeam(ctx, userID, teamID)
}

// Get returns a script by ID if user has access
func (s *ScriptService) Get(ctx context.Context, scriptID, userID, teamID string) (*models.Script, error) {
	script, err := s.Repos().Script().FindByID(ctx, scriptID)
	if err != nil {
		return nil, err
	}

	// Check access
	if !scriptAccessible(script, userID, teamID) {
		return nil, fiberutil.NotFound()
	}

	return script, nil
}

// Create creates a new script
func (s *ScriptService) Create(ctx context.Context, userID string, req *dto.CreateScriptRequest) (*models.Script, error) {
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Content) == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "Script name and content are required")
	}
	script := &models.Script{
		UserID:  userID,
		TeamID:  req.TeamID,
		Name:    req.Name,
		RunAs:   req.RunAs,
		Content: req.Content,
	}

	if err := s.Repos().Script().Create(ctx, script); err != nil {
		return nil, err
	}

	return script, nil
}

// Update updates a script
func (s *ScriptService) Update(ctx context.Context, scriptID, userID, teamID string, req *dto.UpdateScriptRequest) (*models.Script, error) {
	script, err := s.Get(ctx, scriptID, userID, teamID)
	if err != nil {
		return nil, err
	}

	// Only owner can update
	if script.UserID != userID {
		return nil, fiber.NewError(fiber.StatusForbidden, "Only the script owner can update it")
	}

	if req.TeamID != nil && *req.TeamID != teamID {
		return nil, fiber.NewError(fiber.StatusForbidden, "Scripts can only be shared with the current team")
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" || req.Content != nil && strings.TrimSpace(*req.Content) == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "Script name and content cannot be empty")
	}
	updates := make(map[string]any)
	if req.Name != nil {
		updates["name"] = *req.Name
	}

	if req.RunAs != nil {
		updates["user"] = string(*req.RunAs)
	}

	if req.Content != nil {
		updates["content"] = *req.Content
	}

	if req.TeamIDSet || req.TeamID != nil {
		updates["team_id"] = req.TeamID
	}

	if len(updates) > 0 {
		if err := s.Repos().Script().UpdateFields(ctx, scriptID, updates); err != nil {
			return nil, err
		}
	}

	return s.Repos().Script().FindByID(ctx, scriptID)
}

// Delete deletes a script
func (s *ScriptService) Delete(ctx context.Context, scriptID, userID, teamID string) error {
	script, err := s.Get(ctx, scriptID, userID, teamID)
	if err != nil {
		return err
	}

	// Only owner can delete
	if script.UserID != userID {
		return fiber.NewError(fiber.StatusForbidden, "Only the script owner can delete it")
	}

	var active int64
	if err := s.DB().WithContext(ctx).Model(&models.ScriptExecution{}).Where("script_id = ? AND status IN ?", scriptID, []models.ExecutionStatus{models.ExecutionStatusPending, models.ExecutionStatusRunning}).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return fiber.NewError(fiber.StatusConflict, "Wait for active executions to finish before deleting this script")
	}
	return s.Repos().Script().Delete(ctx, scriptID)
}

// Execute executes a script on multiple servers
func (s *ScriptService) Execute(ctx context.Context, scriptID, userID, teamID string, req *dto.ExecuteScriptRequest) (*dto.ExecuteScriptResponse, error) {
	script, err := s.Get(ctx, scriptID, userID, teamID)
	if err != nil {
		return nil, err
	}

	if len(req.ServerIDs) == 0 {
		return nil, fiber.NewError(fiber.StatusBadRequest, "Select at least one server")
	}
	// Validate servers exist and user has access, store them for later use
	servers := make(map[string]*servermodels.Server)
	for _, serverID := range req.ServerIDs {
		if _, exists := servers[serverID]; exists {
			return nil, fiber.NewError(fiber.StatusBadRequest, "Each server can only be selected once")
		}
		server, err := s.ServerRepos().Server().FindByID(ctx, serverID)
		if err != nil {
			return nil, fiberutil.NotFound()
		}

		if server.TeamID != teamID {
			return nil, fiberutil.NotFound()
		}

		if !server.IsProvisioned() || !server.Connected || server.Status != servertypes.ServerStatusRunning {
			return nil, fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("Server %s must be connected and provisioned before running scripts", server.Name))
		}
		servers[serverID] = server
	}

	// Generate batch ID
	batchID := ulid.Make().String()

	// Determine run-as user type (default from script, can be overridden per execution)
	runAs := script.RunAs
	if req.RunAs != nil {
		runAs = *req.RunAs
	}

	// Create the whole batch before dispatching anything. If persistence fails,
	// callers can safely retry without an invisible partial batch already running.
	records := make([]*models.ScriptExecution, 0, len(req.ServerIDs))
	if err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, serverID := range req.ServerIDs {
			execution := &models.ScriptExecution{
				ScriptID: scriptID, ServerID: serverID, BatchID: &batchID,
				RunAs: &runAs, Status: models.ExecutionStatusPending, Server: servers[serverID],
			}
			if err := tx.Omit("Server", "Script").Create(execution).Error; err != nil {
				return err
			}
			records = append(records, execution)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to create execution batch: %w", err)
	}
	executions := make([]*dto.ScriptExecutionResponse, 0, len(records))
	for _, execution := range records {
		serverID := execution.ServerID

		// Persist failures too so every requested target has an honest terminal state.
		task, dispatchErr := jobs.NewExecuteScriptTask(execution.ID, scriptID, serverID, teamID, script)
		if dispatchErr == nil {
			if s.Queue == nil {
				dispatchErr = fmt.Errorf("script worker queue is unavailable")
			} else {
				dispatchErr = s.EnqueueTask(task)
			}
		}
		if dispatchErr != nil {
			message, finished := "Failed to queue script: "+dispatchErr.Error(), time.Now()
			execution.Status, execution.Output, execution.FinishedAt = models.ExecutionStatusFailed, &message, &finished
			if err := s.Repos().Execution().UpdateFields(context.WithoutCancel(ctx), execution.ID, map[string]any{
				"status": execution.Status, "output": message, "finished_at": finished,
			}); err != nil {
				return nil, fmt.Errorf("record dispatch failure: %w", err)
			}
		}

		executions = append(executions, dto.ToExecutionResponse(execution))
	}

	return &dto.ExecuteScriptResponse{
		BatchID:    batchID,
		Executions: executions,
	}, nil
}

// GetExecution returns a single execution
func (s *ScriptService) GetExecution(ctx context.Context, executionID uint64, userID, teamID string) (*models.ScriptExecution, error) {
	execution, err := s.Repos().Execution().FindByID(ctx, executionID)
	if err != nil {
		return nil, err
	}
	if execution.Server == nil || execution.Server.TeamID != teamID {
		return nil, fiberutil.NotFound()
	}
	if _, err := s.Get(ctx, execution.ScriptID, userID, teamID); err != nil {
		return nil, err
	}
	return execution, nil
}

// ListExecutions never exposes a script's output from another team.
func (s *ScriptService) ListExecutions(ctx context.Context, scriptID, userID, teamID string, batchIDs ...string) ([]models.ScriptExecution, error) {
	if _, err := s.Get(ctx, scriptID, userID, teamID); err != nil {
		return nil, err
	}
	batchID := ""
	if len(batchIDs) > 0 {
		batchID = batchIDs[0]
	}
	return s.Repos().Execution().FindVisible(ctx, scriptID, teamID, batchID)
}

func scriptAccessible(script *models.Script, userID, teamID string) bool {
	if script.TeamID != nil && *script.TeamID != "" {
		return *script.TeamID == teamID
	}
	return script.UserID == userID
}
