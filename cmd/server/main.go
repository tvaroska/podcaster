package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tvaroska/podcaster/internal/api"
	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/cover"
	mcpserver "github.com/tvaroska/podcaster/internal/mcp"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	cfg, err := config.FromEnv()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	if cfg.DevDefaults {
		log.Warn("running with development defaults; set AGENT_API_KEY, FEED_USERNAME, FEED_PASSWORD, and FEED_TOKEN for production")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	application, err := app.Open(context.Background(), cfg, log)
	if err != nil {
		log.Error("bootstrap", "err", err)
		os.Exit(1)
	}
	defer application.Close()

	reconcileInterval := time.Duration(0)
	if cfg.JobBackend == config.BackendCloudRun {
		reconcileInterval = cfg.ReconcileInterval
	}
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		runReconcileLoop(ctx, reconcileInterval, application.Reconcile, log)
	}()
	defer func() {
		stop()
		<-reconcileDone
	}()

	png, err := cover.Load(cfg.PodcastImageFile)
	if err != nil {
		log.Error("cover art", "err", err)
		os.Exit(1)
	}

	mcp, err := mcpserver.NewServer(application)
	if err != nil {
		log.Error("mcp server", "err", err)
		os.Exit(1)
	}
	h := &api.Handler{
		App:   application,
		Cfg:   cfg,
		Cover: png,
		Log:   log,
		MCP:   mcpserver.HTTPHandler(mcp),
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           h.Router(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// WriteTimeout is set to 0 (disabled) to avoid terminating long audio streaming or downloads.
		// Slowloris and hung read protection is maintained by ReadHeaderTimeout and IdleTimeout.
		WriteTimeout: 0,
		IdleTimeout:  90 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr, "base_url", cfg.PublicBaseURL, "store", cfg.StoreBackend, "storage", cfg.StorageBackend, "jobs", cfg.JobBackend, "tts", cfg.TTSEngine)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			log.Error("shutdown", "err", err)
		}
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("listen", "err", err)
			os.Exit(1)
		}
	}
}

func runReconcileLoop(ctx context.Context, interval time.Duration, reconcile func(context.Context) error, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	if err := reconcile(ctx); err != nil && ctx.Err() == nil {
		log.Warn("reconciliation completed with errors", "err", err)
	}
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := reconcile(ctx); err != nil && ctx.Err() == nil {
				log.Warn("reconciliation completed with errors", "err", err)
			}
		}
	}
}
