package repositories

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/internal/modules/dns/models"
	"github.com/kkz6/launch-go/internal/pkg/repository"
	"github.com/kkz6/launch-go/tests/testapp"
)

func TestRecordLookupKeepsDomainBoundary(t *testing.T) {
	db := testapp.Database(t, &models.DNSRecord{})
	repo := NewDNSRecordRepository(db)
	record := &models.DNSRecord{DomainID: "domain-one", ProviderID: "provider-one", Type: "A", Name: "@", Value: "192.0.2.1", TTL: 300}
	record.TeamID = "team-one"
	require.NoError(t, repo.Create(t.Context(), record))
	found, err := repo.FindByIDAndDomain(t.Context(), record.ID, "domain-one")
	require.NoError(t, err)
	require.Equal(t, record.ID, found.ID)
	found, err = repo.FindByIDAndDomain(t.Context(), record.ID, "domain-two")
	require.Nil(t, found)
	require.True(t, repository.IsNotFound(err))
	require.NoError(t, repo.Delete(t.Context(), record.ID))
	found, err = repo.FindByIDAndDomain(t.Context(), record.ID, "domain-one")
	require.Nil(t, found)
	require.True(t, repository.IsNotFound(err))
}
