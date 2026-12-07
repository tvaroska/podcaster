package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/config"
)

func parseTaskAttempt(raw string) (attempt int, managed bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, nil
	}
	n, perr := strconv.Atoi(s)
	if perr != nil || n < 0 {
		return 0, false, fmt.Errorf("invalid CLOUD_RUN_TASK_ATTEMPT=%q: must be a non-negative integer", s)
	}
	return n, true, nil
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	id := os.Getenv("EPISODE_ID")
	if id == "" {
		log.Error("EPISODE_ID is required")
		os.Exit(2)
	}

	cfg, err := config.FromEnvWorker()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}

	attempt, managed, err := parseTaskAttempt(os.Getenv("CLOUD_RUN_TASK_ATTEMPT"))
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if cfg.WorkerTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.WorkerTimeout)
		defer cancel()
	}

	application, err := app.OpenWithOptions(ctx, cfg, log, app.Options{
		DisableDispatcher: true,
		TaskAttempt:       attempt,
		RetryManaged:      managed,
	})
	if err != nil {
		log.Error("bootstrap", "err", err)
		os.Exit(1)
	}
	defer application.Close()

	log.Info("processing episode", "episode_id", id, "task_attempt", attempt)
	if err := application.Worker.Process(ctx, id); err != nil {
		log.Error("process failed", "episode_id", id, "err", err)
		os.Exit(1)
	}
}
