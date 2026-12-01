package repositories

import (
	"context"
	"time"

	"gorm.io/gorm"

	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"

	"github.com/kkz6/launch-go/internal/modules/script/dto"
	"github.com/kkz6/launch-go/internal/modules/script/models"
	"github.com/kkz6/launch-go/internal/pkg/repository"
)

// ScriptExecutionRepository handles database operations for script executions
type ScriptExecutionRepository struct {
	repository.Base[models.ScriptExecution]
}

// NewScriptExecutionRepository creates a new execution repository
func NewScriptExecutionRepository(db *gorm.DB) *ScriptExecutionRepository {
	return &ScriptExecutionRepository{
		Base: repository.NewBase[models.ScriptExecution](db),
	}
}

// Create creates a new execution record
func (r *ScriptExecutionRepository) Create(ctx context.Context, execution *models.ScriptExecution) error {
	return r.DB.WithContext(ctx).Omit("Server", "Script").Create(execution).Error
}

// FindByID finds an execution by ID
func (r *ScriptExecutionRepository) FindByID(ctx context.Context, id uint64) (*models.ScriptExecution, error) {
	var execution models.ScriptExecution

	err := r.DB.WithContext(ctx).
		Preload("Server").
		First(&execution, id).Error

	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, fiberutil.NotFound()
		}

		return nil, err
	}

	return &execution, nil
}

// FindByScript finds all executions for a script
func (r *ScriptExecutionRepository) FindByScript(ctx context.Context, scriptID string) ([]models.ScriptExecution, error) {
	var executions []models.ScriptExecution

	err := r.DB.WithContext(ctx).
		Where("script_id = ?", scriptID).
		Preload("Server").
		Order("created_at DESC").
		Find(&executions).Error

	return executions, err
}

// FindByBatch finds all executions in a batch
func (r *ScriptExecutionRepository) FindByBatch(ctx context.Context, batchID string) ([]models.ScriptExecution, error) {
	var executions []models.ScriptExecution

	err := r.DB.WithContext(ctx).
		Where("batch_id = ?", batchID).
		Preload("Server").
		Order("created_at ASC").
		Find(&executions).Error

	return executions, err
}

// UpdateFields updates specific fields of an execution
func (r *ScriptExecutionRepository) UpdateFields(ctx context.Context, id uint64, fields map[string]any) error {
	return r.DB.WithContext(ctx).
		Model(&models.ScriptExecution{}).
		Where("id = ?", id).
		Updates(fields).Error
}

// Claim transitions a queued execution exactly once, including duplicate deliveries.
func (r *ScriptExecutionRepository) Claim(ctx context.Context, id uint64) (bool, error) {
	result := r.DB.WithContext(ctx).Model(&models.ScriptExecution{}).
		Where("id = ? AND status = ?", id, models.ExecutionStatusPending).
		Updates(map[string]any{"status": models.ExecutionStatusRunning, "started_at": time.Now()})
	return result.RowsAffected == 1, result.Error
}

// FindVisible returns history restricted to servers in the current team.
func (r *ScriptExecutionRepository) FindVisible(ctx context.Context, scriptID, teamID string, options dto.ExecutionListOptions) ([]models.ScriptExecution, error) {
	var executions []models.ScriptExecution
	query := r.DB.WithContext(ctx).Where("script_id = ?", scriptID).
		Where("server_id IN (?)", r.DB.Table("servers").Select("id").Where("team_id = ?", teamID))
	if options.BatchID != "" {
		query = query.Where("batch_id = ?", options.BatchID)
	} else {
		query = query.Limit(200)
	}
	if options.ServerID != "" {
		query = query.Where("server_id = ?", options.ServerID)
	}
	if options.Summary {
		query = query.Omit("output")
	}
	err := query.Preload("Server", func(db *gorm.DB) *gorm.DB { return db.Select("id", "name") }).Order("created_at DESC, id DESC").Find(&executions).Error
	return executions, err
}
