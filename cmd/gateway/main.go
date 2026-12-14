// Command tollgate runs the AI gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
	"github.com/nvaishnavisriyaa/tollgate/internal/config"
	"github.com/nvaishnavisriyaa/tollgate/internal/gateway"
	"github.com/nvaishnavisriyaa/tollgate/internal/guard"
	"github.com/nvaishnavisriyaa/tollgate/internal/health"
)

func main() {
	cfgPath := flag.String("config", "configs/local.json", "path to config file")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}

	strategy, err := balancer.NewStrategy(cfg.Strategy)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	var backends []*balancer.Backend
	for _, u := range cfg.Upstreams {
		parsed, _ := url.Parse(u.URL) // already validated by config.Load
		key := ""
		if u.APIKeyEnv != "" {
			if key = os.Getenv(u.APIKeyEnv); key == "" {
				log.Warn("upstream key env var is empty", "upstream", u.Name, "env", u.APIKeyEnv)
			}
		}
		b := balancer.NewBackend(u.Name, parsed, key)
		b.Models, b.Fallback = u.Models, u.Fallback
		backends = append(backends, b)
	}
	pool := &balancer.Pool{Backends: backends, Strategy: strategy}

	// One shared, tuned transport: keep-alive connection pooling to each upstream
	// matters more for proxy latency than anything else in the hot path.
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1024,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second, // non-streaming LLM calls can be slow
	}

	var clients []gateway.ClientSpec
	for _, c := range cfg.Clients {
		clients = append(clients, gateway.ClientSpec{Name: c.Name, Key: c.Key, RPS: c.RPS, Burst: c.Burst,
			Models: c.Models, DailyTokenBudget: float64(c.DailyTokenBudget)})
	}
	gw := gateway.New(gateway.Options{
		Pool:         pool,
		Clients:      clients,
		Guard:        &guard.Guard{BlockInjection: cfg.Guard.BlockInjection, RedactPII: cfg.Guard.RedactPII},
		MaxBodyBytes: cfg.MaxBodyBytes,
		Transport:    transport,
		Logger:       log,
		AccessLog:    cfg.AccessLog,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	(&health.Checker{
		Backends:           backends,
		Path:               cfg.HealthCheck.Path,
		Interval:           cfg.HealthCheck.Interval(),
		Timeout:            cfg.HealthCheck.Timeout(),
		UnhealthyThreshold: cfg.HealthCheck.UnhealthyThreshold,
		HealthyThreshold:   cfg.HealthCheck.HealthyThreshold,
		Client:             &http.Client{Transport: transport},
		Log:                log,
	}).Run(ctx)

	mux := http.NewServeMux()
	mux.Handle("/v1/", gw)
	mux.Handle("GET /metrics", gw.MetricsHandler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) }) // liveness
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {                             // readiness
		if !pool.AnyHealthy() {
			http.Error(w, "no healthy upstream", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ready\n"))
	})

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: it would cut off long streaming responses.
	}
	go func() {
		log.Info("tollgate listening", "addr", cfg.Listen, "strategy", cfg.Strategy, "upstreams", len(backends))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	log.Info("shutting down, draining in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("shutdown", "err", err)
	}
}
