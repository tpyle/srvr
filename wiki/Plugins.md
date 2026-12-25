# Plugins

A srvr plugin is a function that returns a `srvr.Option`. `srvr.Combine`
bundles several options into one, so a package can bring its own routes,
middleware, readiness checks and lifecycle hooks:

```go
package orders

func New(db *sql.DB) srvr.Option {
    return srvr.Combine(
        srvr.WithExternalRoutes(func(r *mux.Router) {
            r.HandleFunc("/orders/{id}", getOrder(db)).Methods(http.MethodGet)
        }),
        srvr.WithReadinessCheck("orders-db", db.PingContext),
        srvr.WithOnShutdown(func(context.Context) error { return db.Close() }),
    )
}
```

```go
server := srvr.Create(orders.New(db), cors.New())
```

These options add up: using one several times keeps every value. A complete
program is in
[`examples/plugin`](https://github.com/tpyle/srvr/tree/trunk/examples/plugin).

## Routes

`WithExternalRoutes` and `WithInternalRoutes` take a function that registers
routes on a `*mux.Router`. Each function gets its own subrouter, so
middleware it adds with `r.Use` applies only to its own routes. Avoid setting
`NotFoundHandler` on it: that catches requests meant for later plugins.

The first matching route wins, in this order:

1. routes on the router from `WithExternalRouter` or `WithInternalRouter`,
2. the built-in endpoints (internal server only),
3. plugin routes, in option order.

A plugin therefore can't replace `/live`, but a catch-all on your own internal
router can. Register internal catch-alls with `WithInternalRoutes` instead.

`/logging` is itself a plugin route, added by `WithLogLevel`. Give
`WithLogLevel` before any plugin with an internal catch-all, or the catch-all
hides it.

`WithExternalRoutes` starts the external server even without
`WithExternalRouter`. If the internal server is disabled with
`WithInternalRouter(nil)`, internal plugin routes are ignored with a warning.

## Middleware

`WithExternalMiddleware` and `WithInternalMiddleware` wrap the whole server,
so they also see requests that match no route. That suits CORS, rate limiting
and authentication. The first middleware given is the outermost.

- They run inside request logging, so `logmiddleware.SlogFromContext` works.
- External middleware also runs inside request metrics. Responses it writes
  itself are counted under the route the request would have reached.
- Internal middleware does **not** run for the liveness and readiness probes,
  so authentication can't fail them. It does run for `/metrics` and
  `/logging`; if you add authentication, give Prometheus credentials.

Middleware added with `Use` on the router you pass to `WithInternalRouter`
runs for every matched route, including the probes.

### Replacing request logging

Request logging is built in rather than a plugin, so that it covers the probes
and responses written by other middleware. To customise it, turn it off and
add your own as the first middleware. This example reuses request IDs set by a
proxy, which must overwrite any `X-Request-Id` sent by the client:

```go
logging := logmiddleware.NewSlog(logger, logmiddleware.WithRequestIDFromRequest(
    logmiddleware.RequestIDFromHeader(
        logmiddleware.RequestIDHeader,
        logmiddleware.RequestIDGeneratorFunc(logmiddleware.UUIDRequestID),
    ),
))

server := srvr.Create(
    srvr.WithExternalLogging(false),
    srvr.WithExternalMiddleware(logging.Handler), // before other middleware options
    srvr.WithExternalRouter(router),
)
```

Middleware given before it isn't logged and can't use `SlogFromContext`. The
same works on the internal server with `WithInternalLogging(false)` and
`WithInternalMiddleware`, except that the probes are no longer logged and get
no request ID.

## Lifecycle hooks

| Option | Runs |
|---|---|
| `WithOnStart` | In `Start`, after the ports are bound and before requests are served, in option order |
| `WithOnShutdown` | In `Stop` or `Shutdown`, after both servers have drained, in reverse option order |

Start hooks must return for the server to start. Run long-lived work in a
goroutine and stop it when the hook's context is cancelled, which happens once
in-flight requests have drained:

```go
srvr.WithOnStart(func(ctx context.Context) error {
    go worker.Run(ctx)
    return nil
})
```

- If a start hook fails, the later ones are skipped, the server is stopped,
  the shutdown hooks run, and `Start` returns the error.
- If a port can't be bound, no hooks run and `Start` can be called again.
- Shutdown hooks run once, even if the server was never started, so don't
  assume the matching start hook ran.
- Every shutdown hook runs even if another fails. Their errors are joined into
  the one `Stop` returns.
- Shutdown hooks share the shutdown deadline with draining. If draining uses
  it up, their context has already ended.
- Hooks must not call `Start`, `Stop` or `Shutdown`.
