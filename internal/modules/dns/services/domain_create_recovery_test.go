package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/modules/dns/models"
)

func TestCreateDomainPreservesNewZoneAdoptedByOverlappingSync(t *testing.T) {
	services, db, req := dnsImportFixture(t, "digitalocean")
	require.NoError(t, db.Exec(`CREATE TRIGGER fail_creator BEFORE INSERT ON domains
		WHEN NEW.user_id = 'creator' BEGIN SELECT RAISE(ABORT, 'local write failed'); END`).Error)

	var zoneExists bool
	var creates, deletes int
	interceptDNSRequests(t, func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/domains/example.org":
			if !zoneExists {
				return dnsHTTPResponse(r, http.StatusNotFound, `{}`), nil
			}
			return dnsHTTPResponse(r, http.StatusOK, `{"domain":{"name":"example.org"}}`), nil
		case "POST /v2/domains":
			creates++
			zoneExists = true
			require.NoError(t, services.Provider().SyncDomains(t.Context(), req.Provider, "team", "sync-user"))
			return dnsHTTPResponse(r, http.StatusCreated, `{"domain":{"name":"example.org"}}`), nil
		case "GET /v2/domains":
			return dnsHTTPResponse(r, http.StatusOK, `{"domains":[{"name":"example.org"}]}`), nil
		case "GET /v2/domains/example.org/records":
			return dnsHTTPResponse(r, http.StatusOK, `{"domain_records":[]}`), nil
		case "DELETE /v2/domains/example.org":
			deletes++
			zoneExists = false
			return dnsHTTPResponse(r, http.StatusNoContent, ""), nil
		default:
			return nil, fmt.Errorf("unexpected DNS request %s %s", r.Method, r.URL.Path)
		}
	})

	_, err := services.Domain().CreateDomain(t.Context(), "team", "creator", req)
	require.Error(t, err)
	require.Equal(t, 1, creates)
	require.Zero(t, deletes)
	require.True(t, zoneExists)
	var domains []models.Domain
	require.NoError(t, db.Find(&domains).Error)
	require.Len(t, domains, 1)
	require.Equal(t, "sync-user", domains[0].UserID)
	require.Equal(t, req.Address, domains[0].ProviderID)
}

func TestCreateDomainPreservesZoneWhenCommitAcknowledgementIsLost(t *testing.T) {
	services, db, req := dnsImportFixture(t, "digitalocean")
	var deletes int
	interceptDNSRequests(t, func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v2/domains/example.org":
			return dnsHTTPResponse(r, http.StatusOK, `{"domain":{"name":"example.org"}}`), nil
		case "DELETE /v2/domains/example.org":
			deletes++
			return dnsHTTPResponse(r, http.StatusNoContent, ""), nil
		default:
			return nil, fmt.Errorf("unexpected DNS request %s %s", r.Method, r.URL.Path)
		}
	})
	sqlDB, err := db.DB()
	require.NoError(t, err)
	lostAck := errors.New("commit acknowledgement lost")
	db.Statement.ConnPool = lostDNSCommitAckPool{sqlDB, lostAck}

	_, err = services.Domain().CreateDomain(t.Context(), "team", "user", req)
	require.ErrorIs(t, err, lostAck)
	require.Zero(t, deletes)
	var domain models.Domain
	require.NoError(t, db.Preload("Records").Where("team_id = ? AND address = ?", "team", req.Address).First(&domain).Error)
	require.Equal(t, req.Address, domain.ProviderID)
	require.Len(t, domain.Records, 3, "the committed domain and nameservers survived")
}

type lostDNSCommitAckPool struct {
	*sql.DB
	err error
}

func (p lostDNSCommitAckPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostDNSCommitAckTx{tx, p.err}, nil
}

type lostDNSCommitAckTx struct {
	*sql.Tx
	err error
}

func (tx lostDNSCommitAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	return tx.err
}
