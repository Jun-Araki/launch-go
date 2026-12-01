package handlers_test

import (
	"bytes"
	"fmt"
	"github.com/gofiber/fiber/v2"
	"github.com/kkz6/launch-go/internal/middleware"
	"github.com/kkz6/launch-go/internal/modules/auth/handlers"
	"github.com/kkz6/launch-go/internal/modules/auth/models"
	"github.com/kkz6/launch-go/internal/modules/auth/repositories"
	"github.com/kkz6/launch-go/internal/modules/auth/services"
	basemodels "github.com/kkz6/launch-go/internal/pkg/models"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"testing"
)

func TestOrganisationLogoHTTP(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.User{}, &models.Team{}, &models.TeamMember{}, &models.TeamInvitation{}))
	owner := &models.User{Name: "Owner", Email: "logo@example.com"}
	require.NoError(t, db.Create(owner).Error)
	team := &models.Team{BaseModel: basemodels.BaseModel{ID: "01h00000000000000000000001"}, UserID: owner.ID, Name: "Studio"}
	require.NoError(t, db.Create(team).Error)
	handler := handlers.NewTeamHandler(&services.Service{Team: services.NewTeamService(repositories.NewRegistry(db), nil, nil)})
	actor := owner.ID
	readonly := false
	app := newTestAppWithValidation()
	app.Use(func(c *fiber.Ctx) error {
		if actor != "" {
			c.Locals("userID", actor)
		}
		c.Locals("impersonationReadOnly", readonly)
		return c.Next()
	})
	app.Post("/teams/:teamId/logo", middleware.BlockImpersonationWrites(), handler.UploadLogo)
	app.Delete("/teams/:teamId/logo", middleware.BlockImpersonationWrites(), handler.RemoveLogo)
	upload := func(raw []byte) *http.Response {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, e := writer.CreateFormFile("logo", "logo.png")
		require.NoError(t, e)
		_, e = part.Write(raw)
		require.NoError(t, e)
		require.NoError(t, writer.Close())
		req, e := http.NewRequest("POST", "/teams/"+team.ID+"/logo", &body)
		require.NoError(t, e)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		response, e := app.Test(req, testTimeout)
		require.NoError(t, e)
		return response
	}
	var pngData bytes.Buffer
	require.NoError(t, png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 20, 20))))
	response := upload(pngData.Bytes())
	require.Equal(t, 200, response.StatusCode)
	response.Body.Close()
	response = upload([]byte("not image bytes"))
	require.Equal(t, 422, response.StatusCode)
	response.Body.Close()
	response = upload(bytes.Repeat([]byte{0}, services.MaxOrganisationLogoBytes+1))
	require.Equal(t, 422, response.StatusCode)
	response.Body.Close()
	actor = "other"
	response = upload(pngData.Bytes())
	require.Equal(t, 403, response.StatusCode)
	response.Body.Close()
	actor = ""
	response = upload(pngData.Bytes())
	require.Equal(t, 401, response.StatusCode)
	response.Body.Close()
	actor = owner.ID
	readonly = true
	response = upload(pngData.Bytes())
	require.Equal(t, 403, response.StatusCode)
	response.Body.Close()
	readonly = false
	req, _ := http.NewRequest("DELETE", "/teams/"+team.ID+"/logo", nil)
	response, err = app.Test(req, testTimeout)
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode)
	response.Body.Close()
	var saved models.Team
	require.NoError(t, db.First(&saved, "id = ?", team.ID).Error)
	require.Empty(t, saved.LogoData)
}
