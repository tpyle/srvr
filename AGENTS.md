# AGENTS.md

Go library (`github.com/tpyle/srvr`) that runs an external API server and an
internal operations server.

## Layout

- `srvr.go`: `Server`, `Create` (routes and handler wrapping), start and shutdown.
- `options.go`: `Options`, defaults, basic `With*` options, Viper support.
- `plugins.go`: additive options for reusable components: `Combine`, routes,
  middleware, lifecycle hooks.
- `metrics.go`: request metrics for the external server.
- `examples/`: runnable programs, each with a test.
- `wiki/`: user docs, published to the GitHub wiki by CI. List new pages in `Home.md`
  and the README.

## Invariants

- Handler order, outermost first: request logging, metrics (external only),
  middleware options, router.
- Route order: the user's router, built-in endpoints, then plugin routes, each on
  its own subrouter. `/logging` is a plugin route, added by `WithLogLevel`.
- Internal middleware options bypass only the probes. `/logging` changes state,
  so it must stay behind them.
- Hooks run without `Server.mu` held; `stateStarting` covers that window.
- Shutdown hooks run once, on the first `Shutdown`.

## Checks

CI runs these and fails on any finding:

    go mod tidy -diff
    go vet ./...
    go test -race ./...
    golangci-lint run

Use port 0 or `WithInternalRouter(nil)` in tests that call `Start`; the default
ports may be in use.
