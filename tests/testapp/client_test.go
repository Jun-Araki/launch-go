package testapp_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"

	"github.com/kkz6/launch-go/tests/testapp"
)

func TestClientPreservesHeadersAndReadsResponseOnceForMultipleAssertions(t *testing.T) {
	client := testapp.New(t)
	client.App.Post("/echo", func(c *fiber.Ctx) error {
		c.Set("X-Team-ID", c.Get("X-Team-ID"))
		return c.Status(http.StatusCreated).Send(c.Body())
	})
	var decoded map[string]string
	response := client.JSON(http.MethodPost, "/echo", map[string]string{"name": "launch"}, http.Header{"X-Team-Id": {"team-1"}}).
		AssertStatus(http.StatusCreated).Decode(&decoded)
	require.Equal(t, "team-1", response.Header.Get("X-Team-ID"))
	require.Equal(t, map[string]string{"name": "launch"}, decoded)
	response.Decode(&decoded)
	require.JSONEq(t, `{"name":"launch"}`, string(response.Body))
}

func TestClientCanSendMalformedJSON(t *testing.T) {
	client := testapp.New(t)
	client.App.Post("/input", func(c *fiber.Ctx) error {
		var body map[string]string
		if err := c.BodyParser(&body); err != nil {
			return fiber.NewError(http.StatusBadRequest, "Invalid JSON")
		}
		return c.SendStatus(http.StatusNoContent)
	})
	client.JSON(http.MethodPost, "/input", json.RawMessage(`{"broken":`)).AssertStatus(http.StatusBadRequest)
}

func TestDatabasesDoNotShareRecords(t *testing.T) {
	type record struct {
		ID   uint `gorm:"primaryKey"`
		Name string
	}
	first := testapp.Database(t, &record{})
	second := testapp.Database(t, &record{})
	require.NoError(t, first.Create(&record{Name: "only in first"}).Error)
	var count int64
	require.NoError(t, second.Model(&record{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, first.Model(&record{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
