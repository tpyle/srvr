package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/tpyle/srvr"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// waitFor polls url until it answers with want.
func waitFor(t *testing.T, method, url string, want int) *http.Response {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == want {
				return resp
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s %s did not answer %d (last error: %v)", method, url, want, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRun(t *testing.T) {
	ext, internal := freePort(t), freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, 10*time.Millisecond, ext, internal) }()

	extURL := fmt.Sprintf("http://localhost:%d", ext)
	intURL := fmt.Sprintf("http://localhost:%d", internal)
	waitFor(t, http.MethodGet, intURL+"/ready", http.StatusOK)
	waitFor(t, http.MethodGet, extURL+"/ticks", http.StatusOK)
	waitFor(t, http.MethodPost, intURL+"/admin/ticks/reset", http.StatusNoContent)
	resp := waitFor(t, http.MethodPost, extURL+"/admin/ticks/reset", http.StatusNotFound)
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options on a 404 = %q, want nosniff", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}

func TestTickerStopWithoutStart(t *testing.T) {
	if err := srvr.Create(Ticker(time.Second)).Stop(); err != nil {
		t.Fatal(err)
	}
}
