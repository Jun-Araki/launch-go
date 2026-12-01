package billing

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/middleware"
	"github.com/kkz6/launch-go/internal/modules/billing/handlers"
	"github.com/kkz6/launch-go/internal/modules/billing/models"
	"github.com/kkz6/launch-go/internal/modules/billing/policies"
	"github.com/kkz6/launch-go/internal/modules/billing/providers"
	"github.com/kkz6/launch-go/internal/modules/billing/repositories"
	"github.com/kkz6/launch-go/internal/modules/billing/services"
	billingtypes "github.com/kkz6/launch-go/internal/modules/billing/types"
	"github.com/kkz6/launch-go/internal/pkg/access"
	"github.com/kkz6/launch-go/internal/pkg/cache"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	launchcache "github.com/kkz6/launch-go/internal/pkg/launch/cache"
)

type subscriptionTestProvider struct {
	providers.BillingProvider
	mu        sync.Mutex
	cancelled []string
	resumed   []string
}

func (p *subscriptionTestProvider) CancelSubscription(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cancelled = append(p.cancelled, id)
	return nil
}

func (p *subscriptionTestProvider) ResumeSubscription(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resumed = append(p.resumed, id)
	return nil
}

func (p *subscriptionTestProvider) calls() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.cancelled...), append([]string(nil), p.resumed...)
}

func TestSubscriptionRoutesEnforceOrganisationScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.Exec("CREATE TABLE teams (id TEXT PRIMARY KEY, user_id TEXT)").Error)
	require.NoError(t, db.Exec("CREATE TABLE team_user (team_id TEXT, user_id TEXT, role TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO teams VALUES ('org-a', 'owner-a'), ('org-b', 'owner-b')").Error)
	require.NoError(t, db.Exec("INSERT INTO team_user VALUES ('org-a', 'member-a', 'member')").Error)
	require.NoError(t, db.AutoMigrate(&models.Subscription{}))
	lastFour := "4242"
	subscriptions := []models.Subscription{
		{ID: 101, BillableID: "org-a", BillableType: models.BillableTypeTeam, Status: billingtypes.SubscriptionStatusActive},
		{ID: 102, BillableID: "org-a", BillableType: models.BillableTypeTeamLegacy, Status: billingtypes.SubscriptionStatusActive},
		{ID: 201, BillableID: "org-b", BillableType: models.BillableTypeTeam, Status: billingtypes.SubscriptionStatusActive},
		{ID: 202, BillableID: "org-b", BillableType: models.BillableTypeTeamLegacy, Status: billingtypes.SubscriptionStatusCancelled},
		{ID: 301, BillableID: "org-a", BillableType: "OtherBillable", Status: billingtypes.SubscriptionStatusActive},
		{ID: 302, BillableID: "org-a", BillableType: "OtherBillable", Status: billingtypes.SubscriptionStatusCancelled},
	}
	for i := range subscriptions {
		subscriptions[i].ProviderSubscriptionID = fmt.Sprintf("provider-%d", subscriptions[i].ID)
		subscriptions[i].ProductID = "paid"
		subscriptions[i].CardLastFour = &lastFour
		require.NoError(t, db.Create(&subscriptions[i]).Error)
	}

	provider := &subscriptionTestProvider{}
	log := zerolog.Nop()
	service := services.NewBillingService(repositories.NewRegistry(db), provider, &services.Config{}, &log)
	handler := handlers.NewBillingHandler(service, nil, "https://example.test")
	gate := access.New()
	policies.Register(gate)
	middleware.InitGate(gate)
	middleware.InitTeamMiddleware(launchcache.NewTeamMembershipCache(cache.NewNoopCache(), db))
	t.Cleanup(func() {
		middleware.InitGate(nil)
		middleware.InitTeamMiddleware(nil)
	})
	app := fiber.New(fiber.Config{ErrorHandler: fiberutil.NewErrorHandler(), DisableStartupMessage: true})
	var module Module
	module.registerBillingRoutes(app, func(c *fiber.Ctx) error {
		c.Locals(fiberutil.KeyUserID, c.Get("X-Test-User"))
		return c.Next()
	}, handler)
	// Use a real listener so fasthttp initializes the request cancellation context.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- app.Listener(listener) }()
	t.Cleanup(func() {
		// Every request closes its connection. Closing the listener stops the
		// server without resetting fasthttp's Done channel during SQL cleanup.
		require.NoError(t, listener.Close())
		require.NoError(t, <-done)
	})
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	request := func(t *testing.T, user, team, method, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+listener.Addr().String()+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("X-Test-User", user)
		req.Header.Set("X-Team-ID", team)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		response, err := client.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(raw)
	}

	t.Run("membership is checked before resource access", func(t *testing.T) {
		status, _ := request(t, "owner-a", "org-b", "GET", "/billing/subscriptions/201", "")
		require.Equal(t, http.StatusForbidden, status)
		status, _ = request(t, "owner-a", "", "GET", "/billing/subscriptions/101", "")
		require.Equal(t, http.StatusBadRequest, status)
		status, _ = request(t, "", "org-a", "GET", "/billing/subscriptions/101", "")
		require.Equal(t, http.StatusUnauthorized, status)
	})

	for _, id := range []uint{201, 202, 301, 302, 999} {
		t.Run(fmt.Sprintf("unavailable subscription %d", id), func(t *testing.T) {
			status, body := request(t, "owner-a", "org-a", "GET", fmt.Sprintf("/billing/subscriptions/%d", id), "")
			require.Equal(t, http.StatusNotFound, status, body)
			require.NotContains(t, body, lastFour)
			for _, action := range []string{"cancel", "resume"} {
				status, body = request(t, "owner-a", "org-a", "POST", "/billing/"+action+"-subscription", fmt.Sprintf(`{"subscription":"%d"}`, id))
				require.Equal(t, http.StatusNotFound, status, body)
			}
			cancelled, resumed := provider.calls()
			require.Empty(t, cancelled)
			require.Empty(t, resumed)
		})
	}
	for _, original := range subscriptions {
		var saved models.Subscription
		require.NoError(t, db.First(&saved, original.ID).Error)
		require.Equal(t, original.Status, saved.Status, "rejected requests must not change subscription state")
		require.Equal(t, original.BillableID, saved.BillableID)
	}

	t.Run("members can read but cannot change their organisation subscription", func(t *testing.T) {
		status, body := request(t, "member-a", "org-a", "GET", "/billing/subscriptions/101", "")
		require.Equal(t, http.StatusOK, status, body)
		for _, action := range []string{"cancel", "resume"} {
			status, body = request(t, "member-a", "org-a", "POST", "/billing/"+action+"-subscription", `{"subscription":"101"}`)
			require.Equal(t, http.StatusForbidden, status, body)
		}
		cancelled, resumed := provider.calls()
		require.Empty(t, cancelled)
		require.Empty(t, resumed)
	})

	for _, id := range []uint{101, 102} {
		t.Run(fmt.Sprintf("owner can manage supported subscription %d", id), func(t *testing.T) {
			status, body := request(t, "owner-a", "org-a", "GET", fmt.Sprintf("/billing/subscriptions/%d", id), "")
			require.Equal(t, http.StatusOK, status, body)
			require.Contains(t, body, lastFour)
			status, body = request(t, "owner-a", "org-a", "POST", "/billing/cancel-subscription", fmt.Sprintf(`{"subscription":"%d"}`, id))
			require.Equal(t, http.StatusOK, status, body)
			var saved models.Subscription
			require.NoError(t, db.First(&saved, id).Error)
			require.Equal(t, billingtypes.SubscriptionStatusCancelled, saved.Status)
			status, body = request(t, "owner-a", "org-a", "POST", "/billing/resume-subscription", fmt.Sprintf(`{"subscription":"%d"}`, id))
			require.Equal(t, http.StatusOK, status, body)
			require.NoError(t, db.First(&saved, id).Error)
			require.Equal(t, billingtypes.SubscriptionStatusActive, saved.Status)
			require.Equal(t, "org-a", saved.BillableID)
		})
	}
	cancelled, resumed := provider.calls()
	require.Equal(t, []string{"provider-101", "provider-102"}, cancelled)
	require.Equal(t, []string{"provider-101", "provider-102"}, resumed)
}
