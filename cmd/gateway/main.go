// Command gateway runs the LLM gateway HTTP server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/gateway"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/telemetry"
	"github.com/redis/go-redis/v9"
)

func main() {
	configPath := flag.String("config", "config.example.yaml", "path to config file")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(*configPath, log); err != nil {
		log.Error("gateway exited", "err", err)
		os.Exit(1)
	}
}

func run(configPath string, log *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	shutdownTracing, err := telemetry.InitTracing(context.Background(), "llm-gateway", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if err != nil {
		return err
	}
	defer func() {
		if err := shutdownTracing(context.Background()); err != nil {
			log.Warn("tracing shutdown failed; buffered spans may be lost", "err", err)
		}
	}()

	opts := gateway.Options{Logger: log, AdminToken: os.Getenv("GATEWAY_ADMIN_TOKEN")}
	if cfg.Redis.Addr != "" {
		opts.Redis = redis.NewClient(&redis.Options{Addr: cfg.Redis.Addr})
		defer func() { _ = opts.Redis.Close() }()
	} else {
		log.Warn("redis.addr not set: rate limits and budgets are disabled")
	}
	if cfg.Store == "postgres" {
		st, err := openStore(cfg)
		if err != nil {
			return err
		}
		defer st.Close() // after the ledger's final flush below
		opts.Store = st
	}
	gw, err := gateway.New(cfg, opts)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: streamed completions can legitimately run for minutes.
		// Each write is bounded by timeouts.client_write instead.
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Deferred stops run in reverse: the periodic jobs stop first, then the
	// ledger writer flushes, then Postgres and Redis close. Every stop runs
	// after the server has drained, so no request records into a stopped writer.
	defer background(gw.WriteLedger)()
	defer background(gw.SweepHolds)()
	defer background(gw.ReconcileBudgets)()
	defer background(gw.MaintainPartitions)()
	defer background(gw.ShareBreakers)()

	errc := make(chan error, 1)
	go func() {
		log.Info("gateway listening", "addr", cfg.Listen)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down; draining in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// openStore connects to Postgres, applies migrations, creates this and next
// month's usage partitions, and seeds the config file's teams and keys.
func openStore(cfg *config.Config) (*store.Store, error) {
	url := cfg.Postgres.URL()
	if url == "" {
		return nil, fmt.Errorf("store is postgres but $%s is empty", cfg.Postgres.URLEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := store.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	for _, step := range []func(context.Context) error{
		st.Migrate,
		func(ctx context.Context) error { return st.EnsurePartitions(ctx, time.Now()) },
		func(ctx context.Context) error { return st.Seed(ctx, cfg.Teams) },
	} {
		if err := step(ctx); err != nil {
			st.Close()
			return nil, err
		}
	}
	return st, nil
}

// background runs fn until the returned stop is called; stop cancels fn's
// context and waits for it to return. fn does not stop on SIGTERM by itself,
// so the server can drain first.
func background(fn func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}
