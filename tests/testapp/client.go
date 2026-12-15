// Package testapp provides in-process HTTP testing with production error responses.
// Tests register real module routes; authentication and dependencies remain explicit.
package testapp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"

	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
)

type Client struct {
	App *fiber.App
	t   testing.TB
}

func New(t testing.TB) *Client {
	t.Helper()
	app := fiber.New(fiber.Config{ErrorHandler: fiberutil.NewErrorHandler()})
	t.Cleanup(func() { require.NoError(t, app.Shutdown()) })
	return &Client{App: app, t: t}
}

// JSON sends a request without opening a socket. Pass json.RawMessage for
// intentionally malformed JSON. Headers can carry real tokens and team IDs.
func (c *Client) JSON(method, path string, body any, headers ...http.Header) *Response {
	c.t.Helper()
	var data []byte
	var err error
	if raw, ok := body.(json.RawMessage); ok {
		data = raw
	} else if body != nil {
		data, err = json.Marshal(body)
		require.NoError(c.t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for _, header := range headers {
		for key, values := range header {
			req.Header[key] = append([]string(nil), values...)
		}
	}
	resp, err := c.App.Test(req, 5000)
	require.NoError(c.t, err)
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	return &Response{t: c.t, Status: resp.StatusCode, Header: resp.Header.Clone(), Body: data}
}

type Response struct {
	t      testing.TB
	Status int
	Header http.Header
	Body   []byte
}

func (r *Response) AssertStatus(status int) *Response {
	r.t.Helper()
	require.Equal(r.t, status, r.Status, "response: %s", r.Body)
	return r
}

func (r *Response) Decode(dst any) *Response {
	r.t.Helper()
	require.NoError(r.t, json.Unmarshal(r.Body, dst), "response: %s", r.Body)
	return r
}

func (r *Response) AssertValidationError(field string) *Response {
	r.t.Helper()
	r.AssertStatus(http.StatusUnprocessableEntity)
	var body struct {
		Errors map[string]json.RawMessage `json:"errors"`
	}
	r.Decode(&body)
	require.Contains(r.t, body.Errors, field)
	require.NotEmpty(r.t, body.Errors[field])
	return r
}
