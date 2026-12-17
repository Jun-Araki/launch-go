package repository_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/pkg/repository"
	"github.com/kkz6/launch-go/tests/testapp"
)

type queryRecord struct {
	ID        string `gorm:"primaryKey"`
	TeamID    string
	ServerID  string
	UserID    string
	Name      string
	Enabled   bool
	CreatedAt time.Time
	DeletedAt gorm.DeletedAt
	Children  []queryChild `gorm:"foreignKey:ParentID"`
}
type queryChild struct {
	ID       string `gorm:"primaryKey"`
	ParentID string
	Name     string
}

func queryDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db := testapp.Database(t, &queryRecord{}, &queryChild{})
	for _, row := range []queryRecord{
		{ID: "a", TeamID: "one", ServerID: "server-a", UserID: "user-a", Name: "first", Enabled: true, CreatedAt: time.Unix(1, 0)},
		{ID: "b", TeamID: "one", ServerID: "server-a", UserID: "user-a", Name: "second", Enabled: true, CreatedAt: time.Unix(2, 0)},
		{ID: "c", TeamID: "one", ServerID: "server-b", UserID: "user-b", Name: "third", Enabled: true, CreatedAt: time.Unix(3, 0)},
		{ID: "other", TeamID: "two", ServerID: "server-a", UserID: "user-a", Name: "private", CreatedAt: time.Unix(4, 0)},
		{ID: "deleted", TeamID: "one", ServerID: "server-a", UserID: "user-a", Name: "deleted"},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	require.NoError(t, db.Delete(&queryRecord{}, "id = ?", "deleted").Error)
	require.NoError(t, db.Create(&queryChild{ID: "child", ParentID: "a", Name: "loaded"}).Error)
	return db
}

func TestBaseLookupsKeepOwnershipAndPreloads(t *testing.T) {
	db := queryDatabase(t)
	repo := repository.NewBase[queryRecord](db, "Children")
	row, err := repo.FindByIDAndTeam(t.Context(), "a", "one")
	require.NoError(t, err)
	require.Len(t, row.Children, 1)
	require.Equal(t, "loaded", row.Children[0].Name)
	for _, id := range []string{"other", "deleted", "missing"} {
		row, err := repo.FindByIDAndTeam(t.Context(), id, "one")
		require.Nil(t, row)
		require.True(t, repository.IsNotFound(err), "id=%s error=%v", id, err)
	}
	row, err = repo.FindByIDAndServer(t.Context(), "a", "server-b")
	require.Nil(t, row)
	require.True(t, repository.IsNotFound(err))
	rows, err := repo.FindByServerAndTeam(t.Context(), "server-a", "one")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "b", rows[0].ID)
	require.Equal(t, "a", rows[1].ID)
	require.Len(t, rows[1].Children, 1)
	plain := repository.NewBase[queryRecord](db)
	row, err = plain.FindByIDAndTeam(t.Context(), "a", "one", "Children")
	require.NoError(t, err)
	require.Len(t, row.Children, 1)
}

func TestQueryTerminalOperationsDoNotChangeLaterReads(t *testing.T) {
	db := queryDatabase(t)
	query := repository.NewQuery[queryRecord](t.Context(), db).
		Where("team_id = ?", "one").OrderByAsc("id").Preload("Children")
	first, err := query.First()
	require.NoError(t, err)
	require.Equal(t, "a", first.ID)
	count, err := query.Count()
	require.NoError(t, err)
	require.EqualValues(t, 3, count)
	exists, err := query.Exists()
	require.NoError(t, err)
	require.True(t, exists)
	var names []string
	require.NoError(t, query.Pluck("name", &names))
	require.Equal(t, []string{"first", "second", "third"}, names)
	rows, err := query.All()
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, "third", rows[2].Name)
	require.Len(t, rows[0].Children, 1)
	rows, total, err := query.Paginate(2, 1)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Len(t, rows, 1)
	require.Equal(t, "b", rows[0].ID)
	rows, total, err = query.Paginate(1, 2)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Len(t, rows, 2)
	require.Equal(t, "a", rows[0].ID)
	rows, err = query.All()
	require.NoError(t, err)
	require.Len(t, rows, 3)
}

func TestBaseListsKeepScopeOrderingAndPreloads(t *testing.T) {
	db := queryDatabase(t)
	repo := repository.NewBase[queryRecord](db, "Children")
	for _, tt := range []struct {
		name string
		find func(context.Context, string) ([]queryRecord, error)
		id   string
		want []string
	}{
		{"server", repo.FindByServer, "server-a", []string{"other", "b", "a"}},
		{"team", repo.FindByTeam, "one", []string{"c", "b", "a"}},
		{"user", repo.FindByUser, "user-a", []string{"other", "b", "a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := tt.find(t.Context(), tt.id)
			require.NoError(t, err)
			ids := make([]string, len(rows))
			for i, row := range rows {
				ids[i] = row.ID
			}
			require.Equal(t, tt.want, ids)
			require.Len(t, rows[len(rows)-1].Children, 1)
			require.Equal(t, "loaded", rows[len(rows)-1].Children[0].Name)
		})
	}
}

func TestBaseNameLookupsKeepServerScopeAndSoftDeletes(t *testing.T) {
	repo := repository.NewBase[queryRecord](queryDatabase(t), "Children")
	for _, tt := range []struct {
		name, server, wantID string
	}{
		{"first", "server-a", "a"},
		{"first", "server-b", ""},
		{"missing", "server-a", ""},
		{"deleted", "server-a", ""},
	} {
		t.Run(tt.name+"/"+tt.server, func(t *testing.T) {
			exists, err := repo.ExistsByNameAndServer(t.Context(), tt.name, tt.server)
			require.NoError(t, err)
			require.Equal(t, tt.wantID != "", exists)
			row, err := repo.FindByNameAndServer(t.Context(), tt.name, tt.server)
			if tt.wantID == "" {
				require.True(t, repository.IsNotFound(err))
				require.Nil(t, row)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantID, row.ID)
			require.Len(t, row.Children, 1)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	exists, err := repo.ExistsByNameAndServer(ctx, "first", "server-a")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, exists)
	row, err := repo.FindByNameAndServer(ctx, "first", "server-a")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, row)
}

func TestBaseCountsKeepServerScopeAndSoftDeletes(t *testing.T) {
	repo := repository.NewBase[queryRecord](queryDatabase(t))
	count, err := repo.Count(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 4, count)
	for server, want := range map[string]int64{"server-a": 3, "server-b": 1, "missing": 0} {
		count, err := repo.CountByServer(t.Context(), server)
		require.NoError(t, err)
		require.Equal(t, want, count, "server=%s", server)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = repo.Count(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, err = repo.CountByServer(ctx, "server-a")
	require.ErrorIs(t, err, context.Canceled)
}

func TestBaseRequiredLookupsKeepOwnershipAndErrorContracts(t *testing.T) {
	db := queryDatabase(t)
	repo := repository.NewBase[queryRecord](db, "Children")
	for _, tt := range []struct {
		name   string
		find   func(context.Context, string) (*queryRecord, error)
		denied string
	}{
		{"id", repo.FindByIDOrFail, "missing"},
		{"server", func(ctx context.Context, id string) (*queryRecord, error) {
			return repo.FindByIDAndServerOrFail(ctx, id, "server-a")
		}, "c"},
		{"team", func(ctx context.Context, id string) (*queryRecord, error) {
			return repo.FindByIDAndTeamOrFail(ctx, id, "one", "Children")
		}, "other"},
		{"custom query", func(ctx context.Context, id string) (*queryRecord, error) {
			return repo.FirstOrFail(ctx, db.Where("id = ? AND team_id = ?", id, "one").Preload("Children"))
		}, "other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row, err := tt.find(t.Context(), "a")
			require.NoError(t, err)
			require.Equal(t, "a", row.ID)
			require.Len(t, row.Children, 1)
			for _, id := range []string{tt.denied, "deleted", "missing"} {
				row, err := tt.find(t.Context(), id)
				require.Nil(t, row)
				require.True(t, repository.IsNotFound(err), "id=%s error=%v", id, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			row, err = tt.find(ctx, "a")
			require.Nil(t, row)
			var publicError *fiber.Error
			require.ErrorAs(t, err, &publicError)
			require.Equal(t, fiber.StatusInternalServerError, publicError.Code)
		})
	}
}

func TestPaginationKeepsCallerQueriesAndCountsAllScopedRows(t *testing.T) {
	db := queryDatabase(t)
	for _, separateCount := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared", true: "separate"}[separateCount], func(t *testing.T) {
			query := db.Model(&queryRecord{}).Where("team_id = ?", "one").Order("id ASC").Limit(1).Offset(1)
			countQuery := query
			if separateCount {
				countQuery = db.Model(&queryRecord{}).Where("team_id = ?", "one")
			}
			var result *repository.PaginatedResult[queryRecord]
			var err error
			if separateCount {
				result, err = repository.PaginateWithCount[queryRecord](countQuery, query, 3, 1)
			} else {
				result, err = repository.Paginate[queryRecord](query, 3, 1)
			}
			require.NoError(t, err)
			require.EqualValues(t, 3, result.Total)
			require.Equal(t, 3, result.TotalPages)
			require.Len(t, result.Data, 1)
			require.Equal(t, "c", result.Data[0].ID)
			var original []queryRecord
			require.NoError(t, query.Find(&original).Error)
			require.Len(t, original, 1)
			require.Equal(t, "b", original[0].ID)
		})
	}
}

func TestPaginationDefaultsEmptyResultsAndPageLimits(t *testing.T) {
	db := queryDatabase(t)
	for _, tt := range []struct {
		name, team                                         string
		page, size, wantPage, wantSize, wantLen, wantPages int
		total                                              int64
	}{
		{"defaults", "one", 0, 0, 1, 10, 3, 1, 3},
		{"negative defaults", "one", math.MinInt, math.MinInt, 1, 10, 3, 1, 3},
		{"cap", "one", 1, 1000, 1, 100, 3, 1, 3},
		{"first", "one", 1, 2, 1, 2, 2, 2, 3},
		{"last", "one", 2, 2, 2, 2, 1, 2, 3},
		{"past end", "one", 3, 2, 3, 2, 0, 2, 3},
		{"maximum page", "one", math.MaxInt, 2, math.MaxInt, 2, 0, 2, 3},
		{"empty", "absent", 1, 10, 1, 10, 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := repository.Paginate[queryRecord](db.Model(&queryRecord{}).Where("team_id = ?", tt.team).Order("id"), tt.page, tt.size)
			require.NoError(t, err)
			require.Equal(t, tt.wantPage, result.Page)
			require.Equal(t, tt.wantSize, result.PerPage)
			require.Equal(t, tt.total, result.Total)
			require.Equal(t, tt.wantPages, result.TotalPages)
			require.Len(t, result.Data, tt.wantLen)
			require.NotNil(t, result.Data)
		})
	}
}

func TestQueryPaginationOverflowDoesNotChangeLaterReads(t *testing.T) {
	query := repository.NewQuery[queryRecord](t.Context(), queryDatabase(t)).
		Where("team_id = ?", "one").OrderByAsc("id").Limit(1).Offset(1)
	rows, total, err := query.Paginate(math.MaxInt, 2)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.NotNil(t, rows)
	require.Empty(t, rows)
	rows, err = query.All()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "b", rows[0].ID)
	rows, total, err = query.Paginate(2, 2)
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Len(t, rows, 1)
	require.Equal(t, "c", rows[0].ID)
}

func TestQueriesKeepTransactionsAndZeroValueUpdates(t *testing.T) {
	db := queryDatabase(t)
	rollback := errors.New("rollback")
	err := db.Transaction(func(tx *gorm.DB) error {
		query := repository.NewQuery[queryRecord](t.Context(), tx).Where("team_id = ?", "one")
		require.NoError(t, query.Update(map[string]interface{}{"enabled": false, "name": ""}))
		rows, err := query.All()
		require.NoError(t, err)
		for _, row := range rows {
			require.False(t, row.Enabled)
			require.Empty(t, row.Name)
		}
		repo := repository.NewBase[queryRecord](tx)
		require.NoError(t, repo.Create(t.Context(), &queryRecord{ID: "new", TeamID: "one"}))
		count, err := query.Count()
		require.NoError(t, err)
		require.EqualValues(t, 4, count)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	repo := repository.NewBase[queryRecord](db)
	row, err := repo.FindByID(t.Context(), "a")
	require.NoError(t, err)
	require.True(t, row.Enabled)
	require.Equal(t, "first", row.Name)
	exists, err := repo.Exists(t.Context(), "new")
	require.NoError(t, err)
	require.False(t, exists)
}

func TestLookupErrorsKeepTheirExistingContracts(t *testing.T) {
	db := queryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	repo := repository.NewBase[queryRecord](db)
	_, err := repo.FindByID(ctx, "a")
	require.ErrorIs(t, err, context.Canceled)
	_, err = repository.NewQuery[queryRecord](ctx, db).First()
	require.ErrorIs(t, err, context.Canceled)
	rows, total, err := repository.NewQuery[queryRecord](ctx, db).Paginate(1, 10)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, rows)
	require.Zero(t, total)
	optional, err := repository.FindOneOrNil[queryRecord](t.Context(), db, repository.WithID("absent"))
	require.NoError(t, err)
	require.Nil(t, optional)
	_, err = repository.NewQuery[queryRecord](t.Context(), db).FindByID("absent").FirstOrFail()
	require.True(t, repository.IsNotFound(err))
}

func TestPaginationPropagatesCountAndDataErrors(t *testing.T) {
	db := queryDatabase(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	valid := db.Model(&queryRecord{}).Where("team_id = ?", "one")
	canceled := valid.WithContext(ctx)
	for _, tt := range []struct {
		name        string
		count, data *gorm.DB
	}{
		{"count", canceled, valid},
		{"data", valid, canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := repository.PaginateWithCount[queryRecord](tt.count, tt.data, 1, 2)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, result)
		})
	}
	result, err := repository.Paginate[queryRecord](valid.Order("id"), 1, 2)
	require.NoError(t, err)
	require.EqualValues(t, 3, result.Total)
	require.Len(t, result.Data, 2)
	require.Equal(t, "a", result.Data[0].ID)
}

func TestQueryWritesKeepScopeAndRejectUnscopedMutations(t *testing.T) {
	db := queryDatabase(t)
	unscoped := repository.NewQuery[queryRecord](t.Context(), db)
	require.ErrorIs(t, unscoped.Update(map[string]interface{}{"name": "changed"}), gorm.ErrMissingWhereClause)
	require.ErrorIs(t, unscoped.Delete(), gorm.ErrMissingWhereClause)
	scoped := repository.NewQuery[queryRecord](t.Context(), db).Where("team_id = ?", "one")
	require.NoError(t, scoped.Delete())
	remaining, err := repository.NewQuery[queryRecord](t.Context(), db).All()
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, "other", remaining[0].ID)
}
