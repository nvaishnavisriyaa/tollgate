package health

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
)

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMarksDownAndUp(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	var auth atomic.Value
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		if r.URL.Path != "/base/v1/models" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer s.Close()
	u, _ := url.Parse(s.URL + "/base/")
	b := balancer.NewBackend("a", u, "secret")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	(&Checker{
		Backends: []*balancer.Backend{b}, Path: "/v1/models",
		Interval: 10 * time.Millisecond, Timeout: time.Second,
		UnhealthyThreshold: 2, HealthyThreshold: 2,
		Client: s.Client(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Run(ctx)

	waitFor(t, func() bool { return auth.Load() != nil }, "first probe")
	if got := auth.Load().(string); got != "Bearer secret" {
		t.Fatalf("probe should send the provider key, got %q", got)
	}
	if !b.Healthy() {
		t.Fatal("healthy backend marked down")
	}
	status.Store(500)
	waitFor(t, func() bool { return !b.Healthy() }, "mark down")
	status.Store(200)
	waitFor(t, b.Healthy, "mark up")
}

func TestRecoversAfterPassiveMarkDown(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer s.Close()
	u, _ := url.Parse(s.URL)
	b := balancer.NewBackend("a", u, "")
	b.SetHealthy(false) // as if the proxy saw a connection error

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	(&Checker{
		Backends: []*balancer.Backend{b}, Path: "/",
		Interval: 10 * time.Millisecond, Timeout: time.Second,
		UnhealthyThreshold: 2, HealthyThreshold: 2,
		Client: s.Client(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Run(ctx)
	waitFor(t, b.Healthy, "recovery")
}
