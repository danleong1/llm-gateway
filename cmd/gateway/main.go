// Command gateway runs the LLM gateway HTTP server.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/gateway"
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

	opts := gateway.Options{Logger: log}
	if cfg.Redis.Addr != "" {
		opts.Redis = redis.NewClient(&redis.Options{Addr: cfg.Redis.Addr})
		defer func() { _ = opts.Redis.Close() }()
	} else {
		log.Warn("redis.addr not set: rate limits and budgets are disabled")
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

	sweepCtx, stopSweeping := context.WithCancel(ctx)
	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		gw.SweepHolds(sweepCtx)
	}()
	defer func() {
		stopSweeping()
		<-sweeperDone // before the Redis client closes
	}()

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
