// Command plugin packages a background job as a reusable srvr option that
// brings its own API route, admin route, readiness check and lifecycle hooks.
//
//	go run ./examples/plugin
//	curl localhost:8080/ticks
//	curl localhost:8081/ready
//	curl -X POST localhost:8081/admin/ticks/reset
//
// Press Ctrl+C to stop.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/mux"
	"github.com/tpyle/srvr"
)

// errNoTicks is reported by the readiness check until the first tick.
var errNoTicks = errors.New("no ticks yet")

// Ticker returns an option that counts ticks in the background for as long as
// the server runs. The count is public; resetting it is internal only.
func Ticker(interval time.Duration) srvr.Option {
	var (
		count   atomic.Int64
		ready   atomic.Bool
		started atomic.Bool
		done    = make(chan struct{})
	)
	return srvr.Combine(
		srvr.WithExternalRoutes(func(r *mux.Router) {
			r.HandleFunc("/ticks", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintln(w, count.Load())
			}).Methods(http.MethodGet)
		}),
		srvr.WithInternalRoutes(func(r *mux.Router) {
			r.HandleFunc("/admin/ticks/reset", func(w http.ResponseWriter, _ *http.Request) {
				count.Store(0)
				w.WriteHeader(http.StatusNoContent)
			}).Methods(http.MethodPost)
		}),
		srvr.WithReadinessCheck("ticker", func(context.Context) error {
			if !ready.Load() {
				return errNoTicks
			}
			return nil
		}),
		srvr.WithOnStart(func(ctx context.Context) error {
			started.Store(true)
			go func() {
				defer close(done)
				t := time.NewTicker(interval)
				defer t.Stop()
				for {
					select {
					case <-t.C:
						count.Add(1)
						ready.Store(true)
					case <-ctx.Done(): // cancelled when the server shuts down
						return
					}
				}
			}()
			return nil
		}),
		srvr.WithOnShutdown(func(ctx context.Context) error {
			if !started.Load() {
				return nil
			}
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}),
	)
}

// NoSniff sets X-Content-Type-Options on every external response, including
// 404s.
func NoSniff() srvr.Option {
	return srvr.WithExternalMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, time.Second, 8080, 8081); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}

// run serves until ctx is cancelled, then stops the servers.
func run(ctx context.Context, interval time.Duration, externalPort, internalPort int) error {
	server := srvr.Create(
		srvr.WithExternalPort(externalPort),
		srvr.WithInternalPort(internalPort),
		Ticker(interval),
		NoSniff(),
	)
	if err := server.Start(); err != nil {
		return err
	}

	<-ctx.Done()
	if err := server.Stop(); err != nil {
		return err
	}
	server.Wait()
	return nil
}
