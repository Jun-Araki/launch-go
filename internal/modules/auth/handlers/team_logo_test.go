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
	"os"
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
	require.NoError(t, response.Body.Close())
	response = upload([]byte("not image bytes"))
	require.Equal(t, 422, response.StatusCode)
	require.NoError(t, response.Body.Close())
	response = upload(bytes.Repeat([]byte{0}, services.MaxOrganisationLogoBytes+1))
	require.Equal(t, 422, response.StatusCode)
	require.NoError(t, response.Body.Close())
	actor = "other"
	response = upload(pngData.Bytes())
	require.Equal(t, 403, response.StatusCode)
	require.NoError(t, response.Body.Close())
	actor = ""
	response = upload(pngData.Bytes())
	require.Equal(t, 401, response.StatusCode)
	require.NoError(t, response.Body.Close())
	actor = owner.ID
	readonly = true
	response = upload(pngData.Bytes())
	require.Equal(t, 403, response.StatusCode)
	require.NoError(t, response.Body.Close())
	readonly = false
	req, _ := http.NewRequest("DELETE", "/teams/"+team.ID+"/logo", nil)
	response, err = app.Test(req, testTimeout)
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode)
	require.NoError(t, response.Body.Close())
	var saved models.Team
	require.NoError(t, db.First(&saved, "id = ?", team.ID).Error)
	require.Empty(t, saved.LogoData)
}

func TestOrganisationLogoHTTPFailurePaths(t *testing.T) {
	for _, tc := range []struct {
		name, method, actor, teamID, fileFailure string
		status                                   int
	}{
		{name: "invalid upload organisation", method: "POST", actor: "owner", teamID: "invalid", status: 400},
		{name: "missing upload", method: "POST", actor: "owner", status: 422},
		{name: "missing temporary upload", method: "POST", actor: "owner", fileFailure: "removed", status: 500},
		{name: "unreadable temporary upload", method: "POST", actor: "owner", fileFailure: "directory", status: 500},
		{name: "unauthenticated removal", method: "DELETE", status: 401},
		{name: "invalid removal organisation", method: "DELETE", actor: "owner", teamID: "invalid", status: 400},
		{name: "another owner cannot remove logo", method: "DELETE", actor: "other", status: 403},
		{name: "missing organisation removal", method: "DELETE", actor: "owner", teamID: "01h00000000000000000000002", status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			require.NoError(t, db.AutoMigrate(&models.User{}, &models.Team{}, &models.TeamMember{}))
			owner := &models.User{Name: "Owner", Email: "logo@example.com"}
			require.NoError(t, db.Create(owner).Error)
			originalLogo := []byte("existing logo")
			team := &models.Team{BaseModel: basemodels.BaseModel{ID: "01h00000000000000000000001"}, UserID: owner.ID, Name: "Studio", LogoData: originalLogo}
			require.NoError(t, db.Create(team).Error)
			handler := handlers.NewTeamHandler(&services.Service{Team: services.NewTeamService(repositories.NewRegistry(db), nil, nil)})
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("logo", "logo.png")
			require.NoError(t, err)
			require.NoError(t, png.Encode(part, image.NewRGBA(image.Rect(0, 0, 20, 20))))
			require.NoError(t, writer.Close())
			var diskUpload *multipart.Form
			if tc.fileFailure != "" {
				// Exercise actual filesystem errors from spilled multipart uploads.
				diskUpload, err = multipart.NewReader(bytes.NewReader(body.Bytes()), writer.Boundary()).ReadForm(0)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, diskUpload.RemoveAll()) })
				file, err := diskUpload.File["logo"][0].Open()
				require.NoError(t, err)
				path := file.(*os.File).Name()
				require.NoError(t, file.Close())
				require.NoError(t, os.Remove(path))
				if tc.fileFailure == "directory" {
					require.NoError(t, os.Mkdir(path, 0700))
				}
			}
			app := newTestAppWithValidation()
			app.Use(func(c *fiber.Ctx) error {
				if tc.actor == "owner" {
					c.Locals("userID", owner.ID)
				} else if tc.actor != "" {
					c.Locals("userID", tc.actor)
				}
				if diskUpload != nil {
					form, err := c.MultipartForm()
					if err != nil {
						return err
					}
					form.File["logo"] = diskUpload.File["logo"]
				}
				return c.Next()
			})
			app.Post("/teams/:teamId/logo", handler.UploadLogo)
			app.Delete("/teams/:teamId/logo", handler.RemoveLogo)
			teamID := team.ID
			if tc.teamID != "" {
				teamID = tc.teamID
			}
			req, err := http.NewRequest(tc.method, "/teams/"+teamID+"/logo", &body)
			require.NoError(t, err)
			if diskUpload != nil {
				req.Header.Set("Content-Type", writer.FormDataContentType())
			}
			response, err := app.Test(req, testTimeout)
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, tc.status, response.StatusCode)
			var saved models.Team
			require.NoError(t, db.First(&saved, "id = ?", team.ID).Error)
			require.Equal(t, originalLogo, saved.LogoData, "rejected requests must leave the existing logo untouched")
		})
	}
}
