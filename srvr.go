// Package srvr provides a dual-server HTTP architecture with built-in observability,
// health checks, and structured logging for production-ready Go applications.
//
// The library creates two separate HTTP servers:
//   - External Server: For public API endpoints (default port 8080)
//   - Internal Server: For observability and management endpoints (default port 8081)
//
// The internal server automatically provides:
//   - /live: Liveness probe endpoint
//   - /ready: Readiness probe endpoint with health checks
//   - /metrics: Prometheus metrics endpoint
//   - /logging: Log level management endpoint (requires [WithLogLevel])
//
// All logging goes through [log/slog]. By default srvr logs with [slog.Default];
// use [WithLogger] to supply a different logger.
//
// [Server.Start] binds both ports before returning, so bind errors are
// returned to the caller. [Server.Stop] and [Server.Shutdown] stop accepting
// new requests and let in-flight requests finish before returning.
//
// Example usage:
//
//	router := mux.NewRouter()
//	router.HandleFunc("/api/hello", func(w http.ResponseWriter, r *http.Request) {
//		w.Write([]byte("Hello, World!"))
//	})
//
//	server := srvr.Create(
//		srvr.WithExternalRouter(router),
//		srvr.WithReadTimeout(30 * time.Second),
//	)
//
//	if err := server.Start(); err != nil {
//		panic(err)
//	}
//	server.Wait()
//
// Reusable components can be packaged as an [Option] that adds routes,
// middleware, readiness checks and lifecycle hooks; see [Combine].
package srvr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	logmanager "github.com/tpyle/log-manager/v3"
	logmiddleware "github.com/tpyle/log-middleware/v3"
)

// ErrServerStarted is returned by [Server.Start] when the server is already running.
var ErrServerStarted = errors.New("srvr: server already started")

// ErrServerStopped is returned by [Server.Start] after the server has been
// stopped. A stopped Server cannot be restarted; create a new one.
var ErrServerStopped = errors.New("srvr: server stopped")

type state int

const (
	stateCreated  state = iota
	stateStarting       // ports are bound and start hooks are running
	stateStarted
	stateStopped
)

// Server represents a dual HTTP server instance with separate internal and external servers.
// The internal server handles observability endpoints (metrics, health checks, logging)
// while the external server handles application-specific API endpoints.
type Server struct {
	options        *Options
	internalServer *http.Server
	externalServer *http.Server
	waitGroup      *sync.WaitGroup

	// mu guards the fields below.
	mu               sync.Mutex
	state            state
	internalAddr     net.Addr
	externalAddr     net.Addr
	shutdownComplete chan struct{} // closed when Shutdown returns; nil until it is called
	startHooksDone   chan struct{} // closed when the start hooks have returned; nil until Start runs them

	// runCtx is given to the start hooks. It is set with cancelRun before
	// stateStarting and not changed afterwards.
	runCtx    context.Context
	cancelRun context.CancelFunc
}

// logger returns the configured logger, or [slog.Default] if none was set.
// The default is looked up on every call so later calls to [slog.SetDefault]
// take effect.
func (s *Server) logger() *slog.Logger {
	return s.options.log()
}

// livenessHandler handles the liveness probe endpoint, which always returns 200 OK
// to indicate the server process is alive.
func (s *Server) livenessHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// readinessHandler handles the readiness probe endpoint, which runs all configured
// health checks and returns 200 OK if all checks pass, or 503 Service Unavailable
// if any check fails.
func (s *Server) readinessHandler(w http.ResponseWriter, r *http.Request) {
	for name, check := range s.options.readinessChecks {
		if err := check(r.Context()); err != nil {
			s.logger().WarnContext(r.Context(), "Readiness check failed", "check", name, "err", err)
			http.Error(w, fmt.Sprintf("Readiness check '%s' failed: %v", name, err), http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// Create initializes and returns a new Server instance with the provided options.
// If no options are provided, default values are used (internal port 8081, external port 8080).
// The server is not started automatically; call Start() or Run() to begin serving requests.
//
// Create adds routes and middleware to the routers it is given, so each
// router should be passed to only one Server.
//
// Example:
//
//	server := srvr.Create(
//		srvr.WithExternalPort(3000),
//		srvr.WithExternalRouter(myRouter),
//	)
func Create(opts ...Option) *Server {
	o := defaultOptions()

	for _, opt := range opts {
		opt(o)
	}
	// Logged now so that a WithLogger after WithViper still applies.
	for _, w := range o.configWarnings {
		o.log().Warn("Ignoring invalid duration in configuration", "key", w.key, "err", w.err)
	}

	server := &Server{
		options:   o,
		waitGroup: &sync.WaitGroup{},
	}

	if o.internalRouter == nil && len(o.internalRoutes) > 0 {
		o.log().Warn("Ignoring internal routes because the internal server is disabled")
	}
	if o.internalRouter != nil {
		var probes []*mux.Route
		if o.logManager != nil && o.logLevel != nil {
			lm := logmanager.NewSlog(o.logLevel, logmanager.WithOnChange(logmanager.SlogChangeLogger(o.logger)))
			o.internalRouter.HandleFunc(o.logManager.Path, lm.GetLevelHandler).Methods("GET")
			o.internalRouter.HandleFunc(o.logManager.Path, lm.SetLevelHandler).Methods("POST")
		}
		if o.metricsManager != nil {
			o.internalRouter.Path(o.metricsManager.Path).Handler(promhttp.InstrumentMetricHandler(
				o.metricsRegisterer, promhttp.HandlerFor(o.metricsGatherer, promhttp.HandlerOpts{}),
			))
		}
		if o.livenessManager != nil {
			probes = append(probes, o.internalRouter.HandleFunc(o.livenessManager.Path, server.livenessHandler).Methods("GET"))
		}
		if o.readinessManager != nil {
			probes = append(probes, o.internalRouter.HandleFunc(o.readinessManager.Path, server.readinessHandler).Methods("GET"))
		}
		mountRoutes(o.internalRouter, o.internalRoutes)

		var handler http.Handler = o.internalRouter
		if len(o.internalMiddleware) > 0 {
			handler = bypassMiddleware(o.internalRouter, wrapMiddleware(handler, o.internalMiddleware), probes)
		}
		if o.doLogInternalRouter {
			handler = withRequestLogging(o, handler)
		}
		server.internalServer = server.newHTTPServer(o.internalPort, handler)
	}

	if o.externalRouter == nil && len(o.externalRoutes) > 0 {
		o.externalRouter = mux.NewRouter()
	}
	if o.externalRouter != nil {
		mountRoutes(o.externalRouter, o.externalRoutes)
		handler := wrapMiddleware(o.externalRouter, o.externalMiddleware)
		if o.metricsManager != nil {
			handler = newRequestMetrics(o.metricsRegisterer).instrument(o.externalRouter, handler)
		}
		if o.doLogExternalRouter {
			handler = withRequestLogging(o, handler)
		}
		server.externalServer = server.newHTTPServer(o.externalPort, handler)
	}

	return server
}

// withRequestLogging wraps the whole handler, rather than adding router
// middleware, because mux runs middleware only for matched routes and 404
// and 405 responses should be logged too.
func withRequestLogging(o *Options, next http.Handler) http.Handler {
	return logmiddleware.NewSlog(o.logger).Handler(next)
}

func (s *Server) newHTTPServer(port int, handler http.Handler) *http.Server {
	o := s.options
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		ReadTimeout:       o.readTimeout,
		WriteTimeout:      o.writeTimeout,
		IdleTimeout:       o.idleTimeout,
		ReadHeaderTimeout: o.readHeaderTimeout,
		MaxHeaderBytes:    o.maxHeaderBytes,
	}
}

// Start binds the internal and external ports, runs the [WithOnStart] hooks,
// then serves each port in its own goroutine and returns. Use Wait() to block
// until the servers stop, or Run() to start and wait in a single call.
//
// If either port cannot be bound (for example, because it is in use), Start
// closes anything it opened and returns the error; neither server runs, no
// hooks have run, and Start can be called again. If a hook fails, the server
// is stopped as by [Server.Stop] and cannot be started again.
//
// Start returns [ErrServerStarted] if the server is already starting or
// running, and [ErrServerStopped] if it has been stopped, including by a call
// to [Server.Shutdown] while the hooks were running.
func (s *Server) Start() error {
	internalLn, externalLn, err := s.bind()
	if err != nil {
		return err
	}

	// The hooks run without holding mu, so they can call InternalAddr and
	// ExternalAddr.
	hookErr := s.runStartHooks()

	s.mu.Lock()
	stopped := s.state == stateStopped
	if hookErr == nil && !stopped {
		if internalLn != nil {
			s.serve("Internal", s.internalServer, internalLn)
		}
		if externalLn != nil {
			s.serve("External", s.externalServer, externalLn)
		}
		s.state = stateStarted
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	for _, ln := range []net.Listener{internalLn, externalLn} {
		if ln != nil {
			_ = ln.Close()
		}
	}
	if stopped {
		return errors.Join(ErrServerStopped, hookErr)
	}
	return errors.Join(hookErr, s.Stop())
}

// bind opens the listeners and moves the server to stateStarting. A listener
// is nil if its server is not configured.
func (s *Server) bind() (internalLn, externalLn net.Listener, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch s.state {
	case stateStarting, stateStarted:
		return nil, nil, ErrServerStarted
	case stateStopped:
		return nil, nil, ErrServerStopped
	}

	if s.internalServer != nil {
		ln, err := net.Listen("tcp", s.internalServer.Addr)
		if err != nil {
			return nil, nil, fmt.Errorf("srvr: starting internal server: %w", err)
		}
		internalLn = ln
	}
	if s.externalServer != nil {
		ln, err := net.Listen("tcp", s.externalServer.Addr)
		if err != nil {
			if internalLn != nil {
				_ = internalLn.Close()
			}
			return nil, nil, fmt.Errorf("srvr: starting external server: %w", err)
		}
		externalLn = ln
	}

	if internalLn != nil {
		s.internalAddr = internalLn.Addr()
	}
	if externalLn != nil {
		s.externalAddr = externalLn.Addr()
	}
	s.startHooksDone = make(chan struct{})
	s.runCtx, s.cancelRun = context.WithCancel(context.Background())
	s.state = stateStarting
	return internalLn, externalLn, nil
}

// runStartHooks runs the start hooks in order until one fails or the server is
// shut down.
func (s *Server) runStartHooks() error {
	defer close(s.startHooksDone)
	for _, hook := range s.options.startHooks {
		if s.runCtx.Err() != nil {
			return nil
		}
		if err := hook(s.runCtx); err != nil {
			return fmt.Errorf("srvr: start hook: %w", err)
		}
	}
	return nil
}

// runShutdownHooks runs every shutdown hook in reverse order and joins their
// errors.
func (s *Server) runShutdownHooks(ctx context.Context) error {
	var errs []error
	for _, hook := range slices.Backward(s.options.shutdownHooks) {
		if err := hook(ctx); err != nil {
			s.logger().Warn("Shutdown hook failed", "err", err)
			errs = append(errs, fmt.Errorf("srvr: shutdown hook: %w", err))
		}
	}
	return errors.Join(errs...)
}

// serve runs srv on ln in a goroutine tracked by the wait group.
func (s *Server) serve(name string, srv *http.Server, ln net.Listener) {
	s.waitGroup.Go(func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger().Error(name+" server error", "err", err)
		}
	})
	s.logger().Info(name+" server started", "addr", ln.Addr().String())
}

// InternalAddr returns the address the internal server is listening on, or
// nil before Start and after Shutdown. With port 0 it reports the port that was chosen.
func (s *Server) InternalAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internalAddr
}

// ExternalAddr returns the address the external server is listening on, or
// nil before Start and after Shutdown. With port 0 it reports the port that was chosen.
func (s *Server) ExternalAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.externalAddr
}

// Run starts the HTTP servers and blocks the current goroutine until all servers stop.
// This is equivalent to calling Start() followed by Wait(). If Start fails, the
// error is logged and Run returns immediately; call Start directly to handle it.
func (s *Server) Run() {
	if err := s.Start(); err != nil {
		s.logger().Error("Failed to start server", "err", err)
		return
	}
	s.Wait()
}

// Wait blocks until both servers have stopped serving and, if Stop or
// Shutdown was called, until Shutdown returns.
//
// If the shutdown deadline passes, the remaining connections are closed but
// their handlers are not waited for: a handler that ignores its request
// context can still be running when Wait returns.
func (s *Server) Wait() {
	s.waitGroup.Wait()

	s.mu.Lock()
	done := s.shutdownComplete
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Stop gracefully shuts down both servers, waiting up to the shutdown timeout
// (see [WithShutdownTimeout], default 10 seconds) for in-flight requests to
// finish. It is [Server.Shutdown] with a context carrying that timeout.
func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), s.options.shutdownTimeout)
	defer cancel()
	return s.Shutdown(ctx)
}

// Shutdown gracefully shuts down the external server and then the internal
// one: each stops accepting connections, closes idle connections and waits
// for in-flight requests to finish. If ctx ends first, the remaining
// connections are closed immediately and the context's error is returned.
//
// The internal server keeps serving probes and metrics while the external
// server drains. Both servers are always shut down, then the
// [WithOnShutdown] hooks run; errors from each are joined. After Shutdown the
// Server cannot be started again.
//
// If start hooks are still running, their context is cancelled and Shutdown
// waits for them to return, or for ctx to end, before the shutdown hooks run.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	starting := s.state == stateStarting
	s.state = stateStopped
	cancelRun, startHooksDone := s.cancelRun, s.startHooksDone
	first := s.shutdownComplete == nil
	if first {
		s.shutdownComplete = make(chan struct{})
		defer close(s.shutdownComplete)
	}
	s.mu.Unlock()

	if starting {
		cancelRun()
		select {
		case <-startHooksDone:
		case <-ctx.Done():
		}
	}

	var externalErr, internalErr, hookErr error
	if s.externalServer != nil {
		externalErr = s.shutdown(ctx, "External", s.externalServer)
	}
	if s.internalServer != nil {
		internalErr = s.shutdown(ctx, "Internal", s.internalServer)
	}

	if first {
		if cancelRun != nil {
			cancelRun()
		}
		hookErr = s.runShutdownHooks(ctx)
	}

	s.mu.Lock()
	s.internalAddr, s.externalAddr = nil, nil
	s.mu.Unlock()
	return errors.Join(externalErr, internalErr, hookErr)
}

// shutdown drains srv until ctx ends, then closes whatever is left.
func (s *Server) shutdown(ctx context.Context, name string, srv *http.Server) error {
	err := srv.Shutdown(ctx)
	if err != nil {
		s.logger().Warn(name+" server did not shut down cleanly; closing remaining connections", "err", err)
		if closeErr := srv.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return fmt.Errorf("srvr: shutting down %s server: %w", strings.ToLower(name), err)
	}
	s.logger().Info(name + " server stopped")
	return nil
}
