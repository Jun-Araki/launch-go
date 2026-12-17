# Testing Launch Go

Tests live alongside their Go packages as well as under `tests/`. Run `make test`
(or `go test ./...`) to include both. `go test ./tests/...` alone misses module,
handler, repository, middleware, and shared-package tests.

```sh
make test
make test-race
make test-shuffle
make test-coverage

# Focus on a package or a behavior without changing the Makefile.
make test TEST_PACKAGES=./internal/modules/auth TEST_FLAGS='-run TestDevice -count=1'
make test-race TEST_PACKAGES='./internal/pkg/httpclient ./internal/pkg/retry'
```

## HTTP behavior and database state

Use `tests/testapp` to send in-process requests through real module routes with
production error handling. Each client owns its Fiber application. Each
`testapp.Database` call opens a separate SQLite database and closes it at test
cleanup. Register only the models the scenario needs.

```go
client := testapp.New(t)
db := testapp.Database(t, &models.DeviceAuthorization{}, &models.DeviceAuthorizationLimit{})
// Construct the module with db and register its actual public routes.
module.RegisterPublicRoutes(client.App)

client.JSON(http.MethodPost, "/auth/device/token", map[string]string{
    "device_code": "invalid",
}).AssertValidationError("device_code")
```

See `internal/modules/auth/device_routes_test.go` for a complete example that
checks responses, persisted hashes, and state transitions using real handlers
and GORM. Prefer this to asserting that a route name exists or mocking a query
builder. Keep specialized service unit tests for errors that are difficult to
produce through HTTP.

For an endpoint change, cover relevant boundaries:

- Missing authentication, insufficient role, and cross-team access.
- Invalid input, including the affected field.
- Successful response **and** persisted state or dispatched work.
- Failure paths that must not persist changes or emit side effects.

Pass real bearer tokens and `X-Team-ID` via the optional `http.Header` argument
when exercising authentication. The helper does not inject an identity or
silently disable middleware. It is a module test helper, not a full production
application bootstrap. Global middleware configuration still needs explicit
setup; do not run tests mutating those globals in parallel.

The SQLite helper uses one connection because `:memory:` databases are scoped
to a connection. It is unsuitable for concurrency/locking tests or PostgreSQL-
specific schema. Keep those tests on their dedicated database fixtures. CI
already runs migrations against PostgreSQL with `MIGRATION_TEST_DSN`; device
concurrency tests can additionally use `DEVICE_AUTH_TEST_DSN`. Both must point
to disposable test databases. SQLite tests do not validate those migrations.

## External side effects and time

Use the existing task dispatcher fake for SSH dispatch assertions. For HTTP
client behavior, inject a custom `http.RoundTripper` via `WithHTTPClient` so
requests cannot escape to the network. Keep real HTTP-server tests when testing
wire behavior itself. The retry tests track body closure explicitly because
`io.NopCloser` does not detect reads after closing.

Use `testing/synctest` for pure Go timer/backoff tests instead of wall-clock
sleeping. It advances time when goroutines become blocked and works with the
project's Go 1.26 minimum. It is not a replacement for a clock abstraction in
code interacting with a real database or external network.

## Script snapshots

`tests/tasks` and `tests/jobs` contain task/job tests and use fixtures under
`tests/snapshots`. Update snapshots only after reviewing intentional script
changes:

```sh
UPDATE_SNAPSHOTS=true go test ./tests/tasks/... ./tests/jobs/...
```

## Environment requirements

The complete suite includes local HTTP, SSH, and Redis test servers. It needs
permission to bind loopback sockets. A restricted runner may pass the in-process
feature tests while failing the socket-based tests. Run the full suite and
PostgreSQL migration checks in CI before merging.
