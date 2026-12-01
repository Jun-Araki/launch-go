package services

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/auth/dto"
	"github.com/kkz6/launch-go/internal/modules/auth/models"
	"github.com/kkz6/launch-go/internal/modules/auth/repositories"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
)

func TestOrganisationIdentityUpdatesRecheckOwnership(t *testing.T) {
	for _, operation := range []string{"logo", "rename"} {
		for _, change := range []string{"ownership transferred", "organisation deleted", "refresh failed", "write failed", "lookup failed"} {
			t.Run(operation+"/"+change, func(t *testing.T) {
				db := newTeamServiceTestDB(t)
				require.NoError(t, db.Create(&models.User{BaseModel: basemodels.BaseModel{ID: "owner"}, Name: "Owner", Email: "owner@example.com"}).Error)
				require.NoError(t, db.Create(&models.User{BaseModel: basemodels.BaseModel{ID: "member"}, Name: "Member", Email: "member@example.com"}).Error)
				source := &models.Team{BaseModel: basemodels.BaseModel{ID: "source"}, UserID: "owner", Name: "Source"}
				require.NoError(t, db.Create(source).Error)
				svc := NewTeamService(repositories.NewRegistry(db), nil, nil)
				originalLogo := logoPNG(t, 12, 12)
				require.NoError(t, db.Model(source).Update("logo_data", originalLogo).Error)
				ctx := context.Background()
				switch change {
				case "ownership transferred", "organisation deleted":
					require.NoError(t, db.Callback().Update().Before("gorm:update").Register("concurrent_identity_change", func(tx *gorm.DB) {
						var err error
						if change == "ownership transferred" {
							err = tx.Exec("UPDATE teams SET user_id = ? WHERE id = ?", "member", source.ID).Error
						} else {
							err = tx.Exec("DELETE FROM teams WHERE id = ?", source.ID).Error
						}
						if err != nil {
							_ = tx.AddError(err)
						}
					}))
				case "refresh failed":
					cancelled, cancel := context.WithCancel(ctx)
					t.Cleanup(cancel)
					ctx = cancelled
					require.NoError(t, db.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("cancel_identity_refresh", func(_ *gorm.DB) { cancel() }))
				case "write failed":
					require.NoError(t, db.Exec(`CREATE TRIGGER reject_identity_update BEFORE UPDATE ON teams BEGIN SELECT RAISE(ABORT, 'database unavailable'); END`).Error)
				case "lookup failed":
					cancelled, cancel := context.WithCancel(ctx)
					cancel()
					ctx = cancelled
				}
				var updated *models.Team
				var err error
				if operation == "logo" {
					updated, err = svc.SetLogo(ctx, "owner", source.ID, logoPNG(t, 24, 24))
				} else {
					updated, err = svc.UpdateTeam(ctx, "owner", source.ID, &dto.UpdateTeamRequest{Name: "New organisation name"})
				}
				require.Nil(t, updated, "a failed update must not return another owner's organisation")
				switch change {
				case "ownership transferred":
					require.True(t, fiberutil.IsForbidden(err), "%v", err)
				case "organisation deleted":
					require.True(t, fiberutil.IsNotFound(err), "%v", err)
				case "refresh failed":
					require.ErrorIs(t, err, context.Canceled)
				case "write failed":
					require.ErrorContains(t, err, "database unavailable")
				case "lookup failed":
					require.ErrorIs(t, err, context.Canceled)
				}
				if change == "ownership transferred" || change == "write failed" || change == "lookup failed" {
					var saved models.Team
					require.NoError(t, db.First(&saved, "id = ?", source.ID).Error)
					require.Equal(t, source.Name, saved.Name)
					require.Equal(t, originalLogo, saved.LogoData, "failed or unauthorized writes must preserve the existing logo")
				}
			})
		}
	}
}
