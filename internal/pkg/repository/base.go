package repository

import (
	"context"
	"errors"

	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"gorm.io/gorm"
)

// Common repository errors for backwards compatibility.
// New code should use fiberutil.NotFound() etc. directly.
var (
	ErrNotFound = errors.New("record not found")
)

// Base provides common database operations using generics.
// Embed this in your repository to get common CRUD operations.
// Pass default preloads to automatically apply them to all read queries.
//
// Usage:
//
//	type ServerRepository struct {
//	    repository.Base[models.Server]
//	}
//
//	func NewServerRepository(db *gorm.DB) *ServerRepository {
//	    return &ServerRepository{
//	        Base: repository.NewBase[models.Server](db, "Services"),
//	    }
//	}
type Base[T any] struct {
	DB              *gorm.DB
	defaultPreloads []string
}

// NewBase creates a new Base repository with optional default preloads.
// Default preloads are automatically applied to all read queries.
func NewBase[T any](db *gorm.DB, defaultPreloads ...string) Base[T] {
	return Base[T]{DB: db, defaultPreloads: defaultPreloads}
}

// QueryCtx returns a context-scoped query with default preloads applied.
// Pass extra preloads to add additional relations beyond the defaults.
func (r *Base[T]) QueryCtx(ctx context.Context, extraPreloads ...string) *gorm.DB {
	query := r.DB.WithContext(ctx)
	for _, p := range r.defaultPreloads {
		query = query.Preload(p)
	}
	for _, p := range extraPreloads {
		query = query.Preload(p)
	}
	return query
}

// Create creates a new record
func (r *Base[T]) Create(ctx context.Context, entity *T) error {
	return r.DB.WithContext(ctx).Create(entity).Error
}

// FindByID finds a record by ID
func (r *Base[T]) FindByID(ctx context.Context, id string) (*T, error) {
	return FindOne[T](ctx, r.QueryCtx(ctx), WithID(id))
}

// FindByIDAndServer finds a record by ID and server ID
func (r *Base[T]) FindByIDAndServer(ctx context.Context, id, serverID string) (*T, error) {
	return FindOne[T](ctx, r.QueryCtx(ctx), WithID(id), WithServerID(serverID))
}

// FindByServer finds all records for a server
func (r *Base[T]) FindByServer(ctx context.Context, serverID string) ([]T, error) {
	return FindAll[T](ctx, r.QueryCtx(ctx), WithServerID(serverID), OrderByCreatedDesc())
}

// FindByTeam finds all records for a team
func (r *Base[T]) FindByTeam(ctx context.Context, teamID string) ([]T, error) {
	return FindAll[T](ctx, r.QueryCtx(ctx), WithTeamID(teamID), OrderByCreatedDesc())
}

// FindByUser finds all records for a user
func (r *Base[T]) FindByUser(ctx context.Context, userID string) ([]T, error) {
	return FindAll[T](ctx, r.QueryCtx(ctx), WithUserID(userID), OrderByCreatedDesc())
}

// Update updates a record
func (r *Base[T]) Update(ctx context.Context, entity *T) error {
	return r.DB.WithContext(ctx).Save(entity).Error
}

// UpdateFields updates specific fields of a record
func (r *Base[T]) UpdateFields(ctx context.Context, id string, fields map[string]interface{}) error {
	var entity T
	return r.DB.WithContext(ctx).
		Model(&entity).
		Where("id = ?", id).
		Updates(fields).Error
}

// Delete deletes a record by ID
func (r *Base[T]) Delete(ctx context.Context, id string) error {
	var entity T
	return r.DB.WithContext(ctx).Delete(&entity, "id = ?", id).Error
}

// Exists checks if a record exists by ID
func (r *Base[T]) Exists(ctx context.Context, id string) (bool, error) {
	return Exists[T](ctx, r.DB, WithID(id))
}

// ExistsByNameAndServer checks if a record exists with the given name on the server
func (r *Base[T]) ExistsByNameAndServer(ctx context.Context, name, serverID string) (bool, error) {
	return Exists[T](ctx, r.DB, WithName(name), WithServerID(serverID))
}

// FindByNameAndServer finds a record by name and server ID
func (r *Base[T]) FindByNameAndServer(ctx context.Context, name, serverID string) (*T, error) {
	return FindOne[T](ctx, r.QueryCtx(ctx), WithName(name), WithServerID(serverID))
}

// Count returns the total count of records
func (r *Base[T]) Count(ctx context.Context) (int64, error) {
	return Count[T](ctx, r.DB)
}

// CountByServer returns the count of records for a server
func (r *Base[T]) CountByServer(ctx context.Context, serverID string) (int64, error) {
	return Count[T](ctx, r.DB, WithServerID(serverID))
}

// Transaction executes a function within a database transaction
func (r *Base[T]) Transaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return r.DB.WithContext(ctx).Transaction(fn)
}

// Query returns the underlying DB for custom queries
func (r *Base[T]) Query(ctx context.Context) *gorm.DB {
	return r.DB.WithContext(ctx)
}

// WithPreload returns a query with preloaded relations
func (r *Base[T]) WithPreload(ctx context.Context, relations ...string) *gorm.DB {
	query := r.DB.WithContext(ctx)
	for _, rel := range relations {
		query = query.Preload(rel)
	}
	return query
}

// FindByIDOrFail finds a record by ID or returns a 404 error
func (r *Base[T]) FindByIDOrFail(ctx context.Context, id string) (*T, error) {
	return FindOneOrFail[T](ctx, r.QueryCtx(ctx), WithID(id))
}

// FindByIDAndServerOrFail finds a record by ID and server ID or returns a 404 error
func (r *Base[T]) FindByIDAndServerOrFail(ctx context.Context, id, serverID string) (*T, error) {
	return FindOneOrFail[T](ctx, r.QueryCtx(ctx), WithID(id), WithServerID(serverID))
}

// FirstOrFail executes a query and returns a 404 error if not found
func (r *Base[T]) FirstOrFail(ctx context.Context, query *gorm.DB) (*T, error) {
	return FindOneOrFail[T](ctx, query)
}

// MustFind is an alias for FindByIDOrFail (more idiomatic Go naming)
func (r *Base[T]) MustFind(ctx context.Context, id string) (*T, error) {
	return r.FindByIDOrFail(ctx, id)
}

// FindByIDAndTeam finds a record by ID and team ID with optional extra preloads
func (r *Base[T]) FindByIDAndTeam(ctx context.Context, id, teamID string, preloads ...string) (*T, error) {
	return FindOne[T](ctx, r.QueryCtx(ctx, preloads...), WithID(id), WithTeamID(teamID))
}

// FindByIDAndTeamOrFail finds a record by ID and team ID or returns a 404 error
func (r *Base[T]) FindByIDAndTeamOrFail(ctx context.Context, id, teamID string, preloads ...string) (*T, error) {
	return FindOneOrFail[T](ctx, r.QueryCtx(ctx, preloads...), WithID(id), WithTeamID(teamID))
}

// FindByServerAndTeam finds all records for a server that belong to a specific team.
// This is useful for entities that have both server_id and team_id columns.
func (r *Base[T]) FindByServerAndTeam(ctx context.Context, serverID, teamID string) ([]T, error) {
	return FindAll[T](ctx, r.QueryCtx(ctx), WithServerID(serverID), WithTeamID(teamID), OrderByCreatedDesc())
}

// UpdateStatus updates the status field of a record by ID
func (r *Base[T]) UpdateStatus(ctx context.Context, id string, status string) error {
	var entity T
	return r.DB.WithContext(ctx).
		Model(&entity).
		Where("id = ?", id).
		Update("status", status).Error
}

// UpdateStatusByServer updates the status field of a record by ID and server ID
func (r *Base[T]) UpdateStatusByServer(ctx context.Context, id, serverID, status string) error {
	var entity T
	return r.DB.WithContext(ctx).
		Model(&entity).
		Where("id = ? AND server_id = ?", id, serverID).
		Update("status", status).Error
}

// PaginatedResult holds paginated query results
type PaginatedResult[T any] struct {
	Data       []T   `json:"data"`
	Total      int64 `json:"total"`
	Page       int   `json:"page"`
	PerPage    int   `json:"per_page"`
	TotalPages int   `json:"total_pages"`
}

// HasMore returns true if there are more pages after the current one
func (p *PaginatedResult[T]) HasMore() bool {
	return p.Page < p.TotalPages
}

// IsEmpty returns true if there are no results
func (p *PaginatedResult[T]) IsEmpty() bool {
	return len(p.Data) == 0
}

// Paginate executes a paginated query.
// Existing Offset/Limit are ignored for the total and replaced for the page.
// The caller's query is not modified.
// Page is 1-indexed (first page is 1, not 0).
//
// Usage:
//
//	query := r.DB.WithContext(ctx).Model(&models.Server{}).Where("team_id = ?", teamID).Order("created_at DESC")
//	result, err := repository.Paginate[models.Server](query, 1, 10)
func Paginate[T any](query *gorm.DB, page, perPage int) (*PaginatedResult[T], error) {
	return PaginateWithCount[T](query, query, page, perPage)
}

// PaginateWithCount is like Paginate but uses a separate count query.
// Use this when the data query has complex selects/preloads that shouldn't be in the count query.
//
// Usage:
//
//	countQuery := r.DB.WithContext(ctx).Model(&models.Server{}).Where("team_id = ?", teamID)
//	dataQuery := r.DB.WithContext(ctx).
//	    Select("servers.*, (SELECT COUNT(*) FROM sites WHERE sites.server_id = servers.id) as sites_count").
//	    Preload("Services").
//	    Where("team_id = ?", teamID).
//	    Order("created_at DESC")
//	result, err := repository.PaginateWithCount[models.Server](countQuery, dataQuery, 1, 10)
func PaginateWithCount[T any](countQuery, dataQuery *gorm.DB, page, perPage int) (*PaginatedResult[T], error) {
	// Ensure valid pagination params
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = 10
	}
	if perPage > 100 {
		perPage = 100
	}

	// Count total
	var total int64
	if err := countQuery.Session(&gorm.Session{}).Limit(-1).Offset(-1).Count(&total).Error; err != nil {
		return nil, err
	}

	// Calculate total pages
	totalPages := int(total) / perPage
	if int(total)%perPage > 0 {
		totalPages++
	}

	// Return out-of-range pages before calculating an offset, which may overflow.
	if page > totalPages {
		return &PaginatedResult[T]{
			Data:       []T{},
			Total:      total,
			Page:       page,
			PerPage:    perPage,
			TotalPages: totalPages,
		}, nil
	}

	// Fetch data with offset/limit
	var results []T
	offset := (page - 1) * perPage
	if err := dataQuery.Session(&gorm.Session{}).Offset(offset).Limit(perPage).Find(&results).Error; err != nil {
		return nil, err
	}

	return &PaginatedResult[T]{
		Data:       results,
		Total:      total,
		Page:       page,
		PerPage:    perPage,
		TotalPages: totalPages,
	}, nil
}

// IsNotFound checks if an error is a not found error.
// Works with fiber.Error with 404 status code.
func IsNotFound(err error) bool {
	return fiberutil.IsNotFound(err)
}
