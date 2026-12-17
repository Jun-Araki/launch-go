package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/modules/auth/models"
	"github.com/kkz6/launch-go/internal/modules/auth/repositories"
	"github.com/kkz6/launch-go/internal/modules/auth/services"
	appmodule "github.com/kkz6/launch-go/internal/pkg/app"
	"github.com/kkz6/launch-go/tests/testapp"
)

func newDeviceRouteClient(t *testing.T) (*testapp.Client, *gorm.DB) {
	t.Helper()
	db := testapp.Database(t, &models.DeviceAuthorization{}, &models.DeviceAuthorizationLimit{})
	module := &Module{
		Base: appmodule.NewBase(ModuleName, appmodule.NewBuilder(appmodule.Deps{
			DB: db, Config: &config.Config{JWT: config.JWTConfig{Secret: "device-test"}, App: config.AppConfig{FrontendURL: "https://launchctl.example"}},
		})),
		service: &services.Service{}, repos: repositories.NewRegistry(db),
	}
	client := testapp.New(t)
	module.RegisterPublicRoutes(client.App)
	return client, db
}

func TestDeviceRoutesLeaveCodeAndPollingPublicButRequireApprovalAuthentication(t *testing.T) {
	for _, test := range []struct {
		path, body string
		want       int
	}{
		{"/auth/device/code", `{}`, http.StatusOK},
		{"/auth/device/token", `{"device_code":"` + strings.Repeat("a", 64) + `"}`, http.StatusOK},
		{"/auth/device/authorize", `{"user_code":"12345678","approve":true}`, http.StatusUnauthorized},
	} {
		t.Run(test.path, func(t *testing.T) {
			client, _ := newDeviceRouteClient(t)
			client.JSON(http.MethodPost, test.path, json.RawMessage(test.body)).AssertStatus(test.want)
		})
	}
}

func TestDeviceCodeRouteStoresHashesAndPollingUpdatesTheGrant(t *testing.T) {
	client, db := newDeviceRouteClient(t)
	var started struct {
		Data struct {
			DeviceCode      string `json:"device_code"`
			UserCode        string `json:"user_code"`
			VerificationURI string `json:"verification_uri"`
		} `json:"data"`
	}
	response := client.JSON(http.MethodPost, "/auth/device/code", nil).AssertStatus(http.StatusOK).Decode(&started)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	require.Len(t, started.Data.DeviceCode, 64)
	require.Len(t, started.Data.UserCode, 8)
	require.Equal(t, "https://launchctl.example/cli/auth", started.Data.VerificationURI)
	hash := func(value string) string { sum := sha256.Sum256([]byte(value)); return hex.EncodeToString(sum[:]) }
	var grant models.DeviceAuthorization
	require.NoError(t, db.Where("device_code_hash = ?", hash(started.Data.DeviceCode)).First(&grant).Error)
	require.Equal(t, hash(started.Data.UserCode), grant.UserCodeHash)
	require.NotEqual(t, started.Data.DeviceCode, grant.DeviceCodeHash)
	require.Equal(t, "pending", grant.Status)
	require.Nil(t, grant.LastPolledAt)
	var polled struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	client.JSON(http.MethodPost, "/auth/device/token", map[string]string{"device_code": started.Data.DeviceCode}).AssertStatus(http.StatusOK).Decode(&polled)
	require.Equal(t, "pending", polled.Data.Status)
	require.NoError(t, db.First(&grant, "id = ?", grant.ID).Error)
	require.NotNil(t, grant.LastPolledAt)
	require.Equal(t, "pending", grant.Status)
	require.Nil(t, grant.UserID)
}

func TestDeviceTokenRouteRejectsInvalidInputWithoutCreatingState(t *testing.T) {
	for _, body := range []string{`{}`, `{"device_code":"short"}`, `{"device_code":"` + strings.Repeat("z", 64) + `"}`} {
		t.Run(body, func(t *testing.T) {
			client, db := newDeviceRouteClient(t)
			client.JSON(http.MethodPost, "/auth/device/token", json.RawMessage(body)).AssertValidationError("device_code")
			var count int64
			require.NoError(t, db.Model(&models.DeviceAuthorization{}).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, db.Model(&models.DeviceAuthorizationLimit{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestDeviceTokenRouteDoesNotRevealUnknownCodes(t *testing.T) {
	client, db := newDeviceRouteClient(t)
	var response struct {
		Data map[string]any `json:"data"`
	}
	client.JSON(http.MethodPost, "/auth/device/token", map[string]string{"device_code": strings.Repeat("a", 64)}).AssertStatus(http.StatusOK).Decode(&response)
	require.Equal(t, map[string]any{"status": "expired"}, response.Data)
	var count int64
	require.NoError(t, db.Model(&models.DeviceAuthorization{}).Count(&count).Error)
	require.Zero(t, count)
}
