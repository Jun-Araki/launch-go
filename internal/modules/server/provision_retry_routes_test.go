package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v2"
	"github.com/hibiken/asynq"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/kkz6/launch-go/internal/config"
	"github.com/kkz6/launch-go/internal/database/serializers"
	"github.com/kkz6/launch-go/internal/middleware"
	"github.com/kkz6/launch-go/internal/modules/server/jobs"
	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/policies"
	servertemplates "github.com/kkz6/launch-go/internal/modules/server/tasks/templates"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/access"
	"github.com/kkz6/launch-go/internal/pkg/app"
	"github.com/kkz6/launch-go/internal/pkg/dbtype"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/queue"
	"github.com/kkz6/launch-go/internal/pkg/signedurl"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner"
	"github.com/kkz6/launch-go/internal/pkg/taskrunner/templates"
)

type cloudFlowTransport func(*http.Request) (*http.Response, error)

func (f cloudFlowTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetryProvisionResumesAfterVMCreatesAndWaitEnqueueFails(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, serializers.SetEncryptionKey([]byte("0123456789abcdef0123456789abcdef")))
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{DisableForeignKeyConstraintWhenMigrating: true, Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	require.NoError(t, db.Exec("PRAGMA foreign_keys = ON").Error)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.NoError(t, db.AutoMigrate(&models.Server{}, &models.ServerProvider{}, &models.SSHKey{}, &models.ServerSSHKey{}, &models.Task{}, &models.InstalledService{}, &models.FirewallRule{}))
	team := "customer-team"
	account := models.ServerProvider{TeamID: &team, Provider: types.ProviderDigitalOcean, Connected: true, Credentials: dbtype.EncryptedString(`{"token":"test"}`)}
	require.NoError(t, db.Create(&account).Error)

	redis := miniredis.RunT(t)
	client := queue.NewClient(config.RedisConfig{Address: redis.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	log := zerolog.Nop()
	module := NewModule(app.NewBuilder(app.Deps{DB: db, Queue: client, Logger: &log}))
	mux := asynq.NewServeMux()
	module.RegisterJobs(mux)
	gate := access.New()
	policies.Register(gate)
	middleware.InitGate(gate)
	t.Cleanup(func() { middleware.InitGate(nil) })
	router := fiber.New(fiber.Config{ErrorHandler: fiberutil.NewErrorHandler()})
	module.RegisterRoutes(router, func(c *fiber.Ctx) error {
		c.Locals(fiberutil.KeyUserID, "owner")
		fiberutil.SetTeamContext(c, c.Get("X-Test-Team"), c.Get("X-Test-Role"))
		return c.Next()
	}, nil)
	post := func(path, teamID, role, body string, want int) {
		t.Helper()
		var request fasthttp.Request
		request.SetRequestURI(path)
		request.Header.SetContentType("application/json")
		request.SetBodyString(body)
		request.Header.SetMethod(http.MethodPost)
		request.Header.Set("X-Test-Team", teamID)
		request.Header.Set("X-Test-Role", role)
		var reqCtx fasthttp.RequestCtx
		reqCtx.Init(&request, nil, nil)
		router.Handler()(&reqCtx)
		require.Equal(t, want, reqCtx.Response.StatusCode(), string(reqCtx.Response.Body()))
	}
	inspector := client.Inspector()
	process := func(info *asynq.TaskInfo) error {
		require.Equal(t, jobs.TypeCreateOnProvider, info.Type)
		return mux.ProcessTask(ctx, asynq.NewTask(info.Type, info.Payload))
	}

	creates, keys, reads := 0, 0, 0
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	http.DefaultTransport = cloudFlowTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "api.digitalocean.com", r.URL.Host)
		var body string
		switch r.Method + " " + r.URL.Path {
		case "POST /v2/account/keys":
			keys++
			body = `{"ssh_key":{"id":12}}`
		case "POST /v2/droplets":
			creates++
			body = `{"droplet":{"id":35}}`
		case "GET /v2/droplets/35":
			reads++
			body = `{"droplet":{"id":35,"networks":{"v4":[{"type":"public","ip_address":"192.0.2.35"}]}}}`
		default:
			return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	post("/servers", team, "owner", fmt.Sprintf(`{"name":"Retry VM","provider":"digitalocean","type":"php","region":"nyc3","size":"s-1vcpu-1gb","credential_id":%q,"install_agent":false}`, account.ID), http.StatusCreated)
	var server models.Server
	require.NoError(t, db.First(&server, "team_id = ?", team).Error)
	require.Equal(t, models.CloudCreateReady, server.CloudCreateState)
	require.Equal(t, types.ServerStatusNew, server.Status)
	require.Equal(t, &account.ID, server.ServerProviderID)
	require.Zero(t, creates+keys+reads)
	initial, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	original := initial[0]
	var initialPayload jobs.CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(original.Payload, &initialPayload))
	require.Equal(t, server.ID, initialPayload.ServerID)
	require.Equal(t, account.ID, initialPayload.ServerProviderID)
	require.Zero(t, initialPayload.Attempt)
	retry := func(teamID, role string, want int) {
		t.Helper()
		post("/servers/"+server.ID+"/retry-provision", teamID, role, "", want)
	}
	redis.SetError("ERR injected wait enqueue failure")
	err = process(original)
	require.ErrorContains(t, err, "injected wait enqueue failure")
	redis.SetError("")
	require.NoError(t, inspector.ArchiveTask(queue.QueueDefault, original.ID))
	var failed models.Server
	require.NoError(t, db.First(&failed, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusFailed, failed.Status)
	require.Equal(t, "35", failed.ProviderData["provider_server_id"])
	require.False(t, failed.PrivateKey.IsEmpty())

	retry("other-team", "owner", http.StatusNotFound)
	retry(team, "member", http.StatusForbidden)
	require.NoError(t, db.Exec("CREATE TABLE retry_guard (id INTEGER REFERENCES servers(id) DEFERRABLE INITIALLY DEFERRED)").Error)
	require.NoError(t, db.Exec("CREATE TRIGGER reject_retry_commit AFTER UPDATE OF provision_attempt ON servers BEGIN INSERT INTO retry_guard VALUES (0); END").Error)
	retry(team, "owner", http.StatusInternalServerError)
	orphaned, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, orphaned, 1)
	require.NoError(t, db.Exec("DROP TRIGGER reject_retry_commit").Error)
	retry(team, "owner", http.StatusOK)
	retry(team, "owner", http.StatusOK)
	beforeOrphan := reads
	require.NoError(t, process(orphaned[0]))
	require.Equal(t, beforeOrphan, reads)
	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, orphaned[0].ID))
	pending, err := inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NotEqual(t, original.ID, pending[0].ID)
	var resume jobs.CreateOnProviderPayload
	require.NoError(t, json.Unmarshal(pending[0].Payload, &resume))
	require.NoError(t, process(pending[0]))
	require.NoError(t, process(pending[0]), "a redelivery rejoins the pending connection task")
	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, pending[0].ID))
	pending, err = inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, jobs.TypeWaitForServerToConnect, pending[0].Type)
	var wait jobs.WaitForServerToConnectPayload
	require.NoError(t, json.Unmarshal(pending[0].Payload, &wait))
	require.Equal(t, resume.Attempt, wait.Attempt)
	require.Equal(t, server.ID, wait.ServerID)
	require.Equal(t, 1, keys)
	require.Equal(t, 1, creates)
	require.GreaterOrEqual(t, reads, 2)
	var recovered models.Server
	require.NoError(t, db.First(&recovered, "id = ?", server.ID).Error)
	require.Equal(t, types.ServerStatusStarting, recovered.Status)
	require.Equal(t, failed.PrivateKey, recovered.PrivateKey)
	require.Equal(t, failed.PublicKey, recovered.PublicKey)
	require.Equal(t, failed.ProviderData["provider_server_id"], recovered.ProviderData["provider_server_id"])
	dispatcher := taskrunner.NewFakeDispatcher()
	deps := jobs.NewJobDepsWithParams(db, module.Repos(), &log, nil, dispatcher, nil, client)
	waitJob := jobs.WaitForServerToConnectJob{Deps: deps, Payload: wait}
	require.NoError(t, waitJob.Handle(ctx))
	require.NoError(t, inspector.DeleteTask(queue.QueueDefault, pending[0].ID))
	pending, err = inspector.ListPendingTasks(queue.QueueDefault)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, jobs.TypeProvisionServer, pending[0].Type)
	var provision jobs.ProvisionServerPayload
	require.NoError(t, json.Unmarshal(pending[0].Payload, &provision))
	require.Equal(t, resume.Attempt, provision.Attempt)
	if !templates.Has("server", "provision/configure_firewall.sh") {
		require.NoError(t, templates.Register("server", servertemplates.FS, nil))
	}
	previousSigner := signedurl.GetDefaultSigner()
	signedurl.SetDefaultSigner(signedurl.NewSigner("test-key"))
	t.Cleanup(func() { signedurl.SetDefaultSigner(previousSigner) })
	provisionJob := jobs.ProvisionServerJob{Deps: deps, Payload: provision}
	require.NoError(t, provisionJob.Handle(ctx))
	require.Eventually(t, func() bool {
		var current models.Server
		return db.First(&current, "id = ?", server.ID).Error == nil && current.Status == types.ServerStatusRunning && current.ProvisionedAt != nil
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 2, dispatcher.ExecutionCount())
	for i := range 2 {
		connection := dispatcher.GetExecution(i).Connection
		require.Equal(t, server.ID, connection.ServerID)
		require.Equal(t, "192.0.2.35", connection.Host)
		require.True(t, connection.PrivateKey == failed.PrivateKey.String(), "SSH must use the original VM key")
	}
}
