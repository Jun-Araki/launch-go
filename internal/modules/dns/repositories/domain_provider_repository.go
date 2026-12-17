package repositories

import (
	"context"

	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/dns/models"
	"github.com/kkz6/launch-go/internal/pkg/repository"
)

// DomainProviderRepository handles database operations for domain providers.
// Generic CRUD (Create/FindByID/FindByIDAndTeam/Update/UpdateFields/Delete)
// comes from repository.Base[DomainProvider]; only domain-specific queries
// are defined here.
type DomainProviderRepository struct {
	repository.Base[models.DomainProvider]
}

// NewDomainProviderRepository creates a new DomainProviderRepository
// instance with the Domains relation preloaded by default.
func NewDomainProviderRepository(db *gorm.DB) *DomainProviderRepository {
	return &DomainProviderRepository{
		Base: repository.NewBase[models.DomainProvider](db, "Domains"),
	}
}

// FindByTeamWithDomainCount returns providers for a team along with a
// per-provider count of associated domains.
func (r *DomainProviderRepository) FindByTeamWithDomainCount(ctx context.Context, teamID string) ([]models.DomainProvider, map[string]int, error) {
	// Count in SQL instead of loading every domain into memory.
	domainCount := r.DB.Model(&models.Domain{}).
		Select("COUNT(*)").
		Where("domains.domain_provider_id = domain_providers.id")
	var rows []struct {
		models.DomainProvider
		DomainsCount int
	}
	err := r.DB.WithContext(ctx).Model(&models.DomainProvider{}).
		Select("domain_providers.*, (?) AS domains_count", domainCount).
		Where("team_id = ?", teamID).
		Order("created_at DESC").
		Find(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	providers := make([]models.DomainProvider, 0, len(rows))
	counts := make(map[string]int, len(rows))
	for _, row := range rows {
		providers = append(providers, row.DomainProvider)
		counts[row.ID] = row.DomainsCount
	}
	return providers, counts, nil
}

// CountDomainsByProvider counts domains for a provider.
func (r *DomainProviderRepository) CountDomainsByProvider(ctx context.Context, providerID string) (int64, error) {
	var count int64
	err := r.DB.WithContext(ctx).
		Model(&models.Domain{}).
		Where("domain_provider_id = ?", providerID).
		Count(&count).Error
	return count, err
}
