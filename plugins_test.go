package srvr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
)

// status returns a handler that responds with code.
func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// deny is middleware that answers every request with 401.
func deny(http.Handler) http.Handler { return status(http.StatusUnauthorized) }

// addRoute returns a register function for one route responding with code.
func addRoute(path string, code int) func(*mux.Router) {
	return func(r *mux.Router) { r.HandleFunc(path, status(code)) }
}

func createQuiet(opts ...Option) *Server {
	l, _ := newTestLogger()
	return Create(append([]Option{WithLogger(l), WithMetricsRegistry(prometheus.NewRegistry())}, opts...)...)
}

func checkStatus(t *testing.T, h http.Handler, method, path string, want int) {
	t.Helper()
	if got := serve(h, method, path); got != want {
		t.Errorf("%s %s = %d, want %d", method, path, got, want)
	}
}

func TestCombineAppliesInOrder(t *testing.T) {
	o := defaultOptions()
	Combine(WithInternalPort(1), Combine(WithExternalPort(2)), Combine(), WithInternalPort(3))(o)
	if o.internalPort != 3 || o.externalPort != 2 {
		t.Errorf("ports = %d, %d; want 3, 2", o.internalPort, o.externalPort)
	}
}

func TestInternalRoutes(t *testing.T) {
	user := mux.NewRouter()
	user.HandleFunc("/user", status(210))
	s := createQuiet(
		WithInternalRoutes(func(r *mux.Router) {
			r.Use(deny)
			r.HandleFunc("/private", status(211))
			r.HandleFunc("/live", status(211))
		}),
		WithInternalRouter(user), // a later router must not drop the routes
		WithInternalRoutes(addRoute("/a", 212)),
		WithInternalRoutes(func(r *mux.Router) { r.PathPrefix("/").Handler(status(213)) }),
	)
	h := s.internalServer.Handler
	for path, want := range map[string]int{
		"/user":    210,
		"/private": 401, // the subrouter's own middleware applies
		"/a":       212, // but not to other registrations
		"/live":    200, // built-ins cannot be replaced
		"/ready":   200,
		"/metrics": 200,
		"/other":   213,
	} {
		checkStatus(t, h, http.MethodGet, path, want)
	}
}

func TestInternalRoutesIgnoredWhenDisabled(t *testing.T) {
	l, buf := newTestLogger()
	s := Create(WithLogger(l), WithInternalRouter(nil), WithInternalRoutes(func(*mux.Router) {
		t.Error("register function was called")
	}))
	if s.internalServer != nil {
		t.Error("internal server was created")
	}
	if findRecord(logRecords(t, buf), "Ignoring internal routes because the internal server is disabled") == nil {
		t.Error("no warning was logged")
	}
}

func TestExternalRoutes(t *testing.T) {
	t.Run("without a router", func(t *testing.T) {
		s := createQuiet(WithExternalRoutes(addRoute("/a", 210)), WithExternalRoutes(addRoute("/b", 211)))
		if s.externalServer == nil {
			t.Fatal("external server was not created")
		}
		checkStatus(t, s.externalServer.Handler, http.MethodGet, "/a", 210)
		checkStatus(t, s.externalServer.Handler, http.MethodGet, "/b", 211)
		checkStatus(t, s.externalServer.Handler, http.MethodGet, "/c", 404)
	})
	t.Run("after the router's routes", func(t *testing.T) {
		user := mux.NewRouter()
		user.HandleFunc("/a", status(210))
		s := createQuiet(WithExternalRoutes(addRoute("/a", 211)), WithExternalRouter(user))
		checkStatus(t, s.externalServer.Handler, http.MethodGet, "/a", 210)
	})
	t.Run("same path with different methods", func(t *testing.T) {
		s := createQuiet(
			WithExternalRoutes(func(r *mux.Router) { r.HandleFunc("/a", status(210)).Methods(http.MethodGet) }),
			WithExternalRoutes(func(r *mux.Router) { r.HandleFunc("/a", status(211)).Methods(http.MethodPost) }),
		)
		checkStatus(t, s.externalServer.Handler, http.MethodGet, "/a", 210)
		checkStatus(t, s.externalServer.Handler, http.MethodPost, "/a", 211)
		checkStatus(t, s.externalServer.Handler, http.MethodPut, "/a", 405)
	})
}

func TestMiddlewareOrderAndCoverage(t *testing.T) {
	var calls []string
	record := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	s := createQuiet(
		WithExternalRoutes(addRoute("/a", 210)),
		WithExternalMiddleware(record("1"), record("2")),
		WithExternalMiddleware(record("3")),
		WithInternalMiddleware(record("1"), record("2")),
		WithInternalMiddleware(record("3")),
	)
	want := []string{"1", "2", "3"}
	for name, h := range map[string]http.Handler{"external": s.externalServer.Handler, "internal": s.internalServer.Handler} {
		calls = nil
		checkStatus(t, h, http.MethodGet, "/unmatched", 404)
		if !slices.Equal(calls, want) {
			t.Errorf("%s calls = %v, want %v", name, calls, want)
		}
	}
}

func TestExternalMiddlewareAloneStartsNoServer(t *testing.T) {
	if s := createQuiet(WithExternalMiddleware(deny)); s.externalServer != nil {
		t.Error("external server was created")
	}
}

func TestInternalMiddlewareBypassesOnlyProbes(t *testing.T) {
	s := createQuiet(
		WithInternalMiddleware(deny),
		WithLivenessManagement("/healthz"),
		WithInternalRoutes(addRoute("/admin", 210)),
	)
	h := s.internalServer.Handler
	for path, want := range map[string]int{
		"/healthz": 200, "/ready": 200, "/metrics": 401, "/admin": 401, "/live": 401, "/healthz/x": 401,
	} {
		checkStatus(t, h, http.MethodGet, path, want)
	}
	checkStatus(t, h, http.MethodPost, "/healthz", 401)

	// A user route that shadows a probe is not a probe.
	user := mux.NewRouter()
	user.HandleFunc("/live", status(210))
	s = createQuiet(WithInternalRouter(user), WithInternalMiddleware(deny))
	checkStatus(t, s.internalServer.Handler, http.MethodGet, "/live", 401)
}

func TestMetricsLabelRejectedRequests(t *testing.T) {
	viaRouter := mux.NewRouter()
	viaRouter.HandleFunc("/users/{id}", status(200)).Methods(http.MethodGet)
	viaRouter.Use(deny)

	tests := []struct {
		name string
		opts []Option
		// denied reports whether unmatched requests are also denied.
		denied bool
	}{
		{"router middleware", []Option{WithExternalRouter(viaRouter)}, false},
		{"server middleware", []Option{
			WithExternalMiddleware(deny),
			WithExternalRoutes(func(r *mux.Router) { r.HandleFunc("/users/{id}", status(200)).Methods(http.MethodGet) }),
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := createQuiet(tt.opts...)
			unmatched, code := 404, "404"
			if tt.denied {
				unmatched, code = 401, "401"
			}
			checkStatus(t, s.externalServer.Handler, http.MethodGet, "/users/7", 401)
			checkStatus(t, s.externalServer.Handler, http.MethodGet, "/nope", unmatched)

			w := httptest.NewRecorder()
			s.internalServer.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			for _, want := range []string{
				`srvr_http_requests_total{code="401",method="get",route="/users/{id}"} 1`,
				`srvr_http_requests_total{code="` + code + `",method="get",route="unmatched"} 1`,
			} {
				if !strings.Contains(w.Body.String(), want) {
					t.Errorf("metrics do not contain %s", want)
				}
			}
		})
	}
}

func TestHooksOrderAndContext(t *testing.T) {
	var calls []string
	var runCtx context.Context
	var s *Server
	start := func(name string) Option {
		return WithOnStart(func(ctx context.Context) error {
			if s.InternalAddr() == nil || s.ExternalAddr() == nil {
				t.Error("addresses are not available in start hook")
			}
			runCtx = ctx
			calls = append(calls, "start "+name)
			return nil
		})
	}
	stop := func(name string) Option {
		return WithOnShutdown(func(ctx context.Context) error {
			if runCtx.Err() == nil {
				t.Error("start context is still live in shutdown hook")
			}
			if ctx.Err() != nil {
				t.Errorf("shutdown context has ended: %v", ctx.Err())
			}
			calls = append(calls, "stop "+name)
			return nil
		})
	}
	s, entered, release := newLifecycleServer(t, start("a"), stop("a"), start("b"), stop("b"))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	result := startBlockedRequest(t, s, entered)

	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	time.Sleep(50 * time.Millisecond)
	if runCtx.Err() != nil {
		t.Error("start context was cancelled before in-flight requests drained")
	}
	close(release)
	if err := <-result; err != nil {
		t.Error(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(); err != nil { // must not run the hooks again
		t.Fatal(err)
	}
	want := []string{"start a", "start b", "stop b", "stop a"}
	if !slices.Equal(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
}

func TestStartHookFailureStopsServer(t *testing.T) {
	errStart, errStop := errors.New("start"), errors.New("stop")
	var runCtx context.Context
	shutdowns := 0
	s, _, _ := newLifecycleServer(t,
		WithOnStart(func(ctx context.Context) error { runCtx = ctx; return nil }),
		WithOnStart(func(context.Context) error { return errStart }),
		WithOnStart(func(context.Context) error { t.Error("hook after failure ran"); return nil }),
		WithOnShutdown(func(context.Context) error { shutdowns++; return errStop }),
	)
	err := s.Start()
	if !errors.Is(err, errStart) || !errors.Is(err, errStop) {
		t.Errorf("Start = %v, want both hook errors", err)
	}
	if runCtx.Err() == nil {
		t.Error("start context was not cancelled")
	}
	if shutdowns != 1 {
		t.Errorf("shutdown hook ran %d times, want 1", shutdowns)
	}
	if s.InternalAddr() != nil || s.ExternalAddr() != nil {
		t.Error("addresses are still set")
	}
	if err := s.Start(); !errors.Is(err, ErrServerStopped) {
		t.Errorf("second Start = %v, want ErrServerStopped", err)
	}
	s.Wait()
}

func TestBindFailureRunsNoHooks(t *testing.T) {
	busy, _, _ := newLifecycleServer(t)
	if err := busy.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Stop() }()

	_, port, _ := strings.Cut(strings.TrimPrefix(busy.ExternalAddr().String(), "[::]"), ":")
	starts := 0
	fail := func(context.Context) error { t.Error("shutdown hook ran"); return nil }
	s, _, _ := newLifecycleServer(t,
		WithOnStart(func(context.Context) error { starts++; return nil }), WithOnShutdown(fail))
	s.externalServer.Addr = ":" + port
	if err := s.Start(); err == nil {
		t.Fatal("Start succeeded on a busy port")
	}
	if starts != 0 {
		t.Error("start hook ran after a bind error")
	}
	s.options.shutdownHooks = nil
	s.externalServer.Addr = ":0"
	if err := s.Start(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if starts != 1 {
		t.Errorf("start hook ran %d times, want 1", starts)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownHookErrorsAreJoined(t *testing.T) {
	errA, errB := errors.New("a"), errors.New("b")
	// The server is never started: shutdown hooks still run.
	s := createQuiet(
		WithOnShutdown(func(context.Context) error { return errA }),
		WithOnShutdown(func(context.Context) error { return errB }),
	)
	if err := s.Stop(); !errors.Is(err, errA) || !errors.Is(err, errB) {
		t.Errorf("Stop = %v, want both errors", err)
	}
}

func TestShutdownDuringStartHook(t *testing.T) {
	running := make(chan struct{})
	hookReturned := false
	s, _, _ := newLifecycleServer(t,
		WithOnStart(func(ctx context.Context) error {
			close(running)
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			hookReturned = true
			return nil
		}),
		WithOnStart(func(context.Context) error { t.Error("hook ran after shutdown"); return nil }),
		WithOnShutdown(func(context.Context) error {
			if !hookReturned {
				t.Error("shutdown hook ran before the start hook returned")
			}
			return nil
		}),
	)
	started := make(chan error, 1)
	go func() { started <- s.Start() }()
	<-running
	if err := s.Start(); !errors.Is(err, ErrServerStarted) {
		t.Errorf("Start while starting = %v, want ErrServerStarted", err)
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	if err := <-started; !errors.Is(err, ErrServerStopped) {
		t.Errorf("Start = %v, want ErrServerStopped", err)
	}
	s.Wait()
}

func TestShutdownDeadlineWithStuckStartHook(t *testing.T) {
	running, release := make(chan struct{}), make(chan struct{})
	s, _, _ := newLifecycleServer(t, WithShutdownTimeout(20*time.Millisecond),
		WithOnStart(func(context.Context) error { close(running); <-release; return nil }))
	started := make(chan error, 1)
	go func() { started <- s.Start() }()
	<-running
	stopped := make(chan struct{})
	go func() { _ = s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("Stop did not honor its deadline")
	}
	close(release)
	if err := <-started; !errors.Is(err, ErrServerStopped) {
		t.Errorf("Start = %v, want ErrServerStopped", err)
	}
}

// TestConcurrentStartStop exercises Start racing Shutdown; run with -race.
func TestConcurrentStartStop(t *testing.T) {
	for range 50 {
		shutdowns := 0
		s, _, _ := newLifecycleServer(t,
			WithOnStart(func(context.Context) error { return nil }),
			WithOnShutdown(func(context.Context) error { shutdowns++; return nil }),
		)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.Start(); err != nil && !errors.Is(err, ErrServerStopped) {
				t.Errorf("Start = %v", err)
			}
		})
		for range 2 {
			wg.Go(func() { _ = s.Stop() })
		}
		wg.Wait()
		s.Wait()
		if shutdowns != 1 {
			t.Fatalf("shutdown hook ran %d times, want 1", shutdowns)
		}
	}
}

func TestMiddlewareServesOverNetwork(t *testing.T) {
	s, _, _ := newLifecycleServer(t, WithExternalMiddleware(deny))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Stop() }()
	resp, err := http.Get("http://" + s.ExternalAddr().String() + "/block")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
}

func BenchmarkInternalMiddleware(b *testing.B) {
	s := createQuiet(WithInternalLogging(false), WithInternalRoutes(addRoute("/admin", 200)),
		WithInternalMiddleware(func(next http.Handler) http.Handler { return next }))
	for _, path := range []string{"/live", "/admin"} {
		b.Run(path, func(b *testing.B) {
			for b.Loop() {
				serve(s.internalServer.Handler, http.MethodGet, path)
			}
		})
	}
}
