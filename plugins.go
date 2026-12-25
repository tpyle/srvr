package srvr

import (
	"context"
	"net/http"

	"github.com/gorilla/mux"
)

// Combine returns an [Option] that applies opts in order. Use it to package
// the routes, middleware, checks and hooks of a reusable component as one
// option.
//
// Example:
//
//	func New(db *sql.DB) srvr.Option {
//		return srvr.Combine(
//			srvr.WithReadinessCheck("database", db.PingContext),
//			srvr.WithOnShutdown(func(context.Context) error { return db.Close() }),
//		)
//	}
func Combine(opts ...Option) Option {
	return func(o *Options) {
		for _, opt := range opts {
			opt(o)
		}
	}
}

// WithInternalRoutes adds routes to the internal server. It can be given
// several times; [Create] calls each register function once.
//
// Each function gets its own subrouter, so middleware added to it with Use
// applies only to the routes it registers. Routes are matched after the
// router given to [WithInternalRouter] and the built-in endpoints, then in
// option order, so they cannot replace a built-in endpoint. The endpoint added
// by [WithLogLevel] counts as one of these routes, not as a built-in one.
//
// If the internal server is disabled with WithInternalRouter(nil), the
// functions are not called and [Create] logs a warning.
func WithInternalRoutes(register func(*mux.Router)) Option {
	return func(o *Options) {
		o.internalRoutes = append(o.internalRoutes, register)
	}
}

// WithExternalRoutes adds routes to the external server. It can be given
// several times; [Create] calls each register function once. The external
// server is created if [WithExternalRouter] was not used.
//
// Each function gets its own subrouter, so middleware added to it with Use
// applies only to the routes it registers. Routes are matched after those of
// the router given to WithExternalRouter, then in option order.
func WithExternalRoutes(register func(*mux.Router)) Option {
	return func(o *Options) {
		o.externalRoutes = append(o.externalRoutes, register)
	}
}

// WithInternalMiddleware wraps the internal server's handler, so it also sees
// requests that match no route. The first middleware given is the outermost,
// across repeated uses of the option. It runs inside request logging.
//
// The liveness and readiness probes bypass it, so that authentication, for
// example, cannot fail them. The metrics and logging endpoints do not.
func WithInternalMiddleware(mw ...func(http.Handler) http.Handler) Option {
	return func(o *Options) {
		o.internalMiddleware = append(o.internalMiddleware, mw...)
	}
}

// WithExternalMiddleware wraps the external server's handler, so it also sees
// requests that match no route. The first middleware given is the outermost,
// across repeated uses of the option. It runs inside request logging and
// metrics, so responses it writes itself are logged and counted.
//
// It has no effect without an external router or routes.
func WithExternalMiddleware(mw ...func(http.Handler) http.Handler) Option {
	return func(o *Options) {
		o.externalMiddleware = append(o.externalMiddleware, mw...)
	}
}

// WithOnStart adds a hook that [Server.Start] runs after binding the ports and
// before serving requests. Hooks run one at a time in option order, and must
// return for the server to start, so long-running work belongs in a goroutine.
//
// The context lasts for the life of the server: it is cancelled during
// [Server.Shutdown], once both servers have drained and before the
// [WithOnShutdown] hooks run. If Shutdown is called while hooks are still
// running, it is cancelled immediately.
//
// If a hook fails, the remaining start hooks are skipped, the server is
// stopped, and Start returns the error. Hooks must not call Start, Stop or
// Shutdown.
func WithOnStart(hook func(context.Context) error) Option {
	return func(o *Options) {
		o.startHooks = append(o.startHooks, hook)
	}
}

// WithOnShutdown adds a hook that runs after both servers have drained, in
// reverse option order. Hooks run once, on the first call to
// [Server.Shutdown] or [Server.Stop], or when a [WithOnStart] hook fails.
//
// All hooks run even if one fails; their errors are joined into the one
// Shutdown returns. They also run if the server was never started, so a hook
// must not assume that its start hook ran. The context is the one given to
// Shutdown, and has already ended if draining used up its deadline.
func WithOnShutdown(hook func(context.Context) error) Option {
	return func(o *Options) {
		o.shutdownHooks = append(o.shutdownHooks, hook)
	}
}

// mountRoutes calls each register function with its own subrouter of router.
func mountRoutes(router *mux.Router, registers []func(*mux.Router)) {
	for _, register := range registers {
		register(router.NewRoute().Subrouter())
	}
}

// wrapMiddleware wraps h so that mw[0] is the outermost middleware.
func wrapMiddleware(h http.Handler, mw []func(http.Handler) http.Handler) http.Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}

// bypassMiddleware sends requests that router matches to one of routes
// straight to router, and all others through wrapped.
func bypassMiddleware(router *mux.Router, wrapped http.Handler, routes []*mux.Route) http.Handler {
	bypass := make(map[*mux.Route]bool, len(routes))
	for _, route := range routes {
		bypass[route] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var match mux.RouteMatch
		if router.Match(r, &match) && match.MatchErr == nil && bypass[match.Route] {
			router.ServeHTTP(w, r)
			return
		}
		wrapped.ServeHTTP(w, r)
	})
}
