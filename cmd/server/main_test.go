package main

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/config"
)

func TestReconcileLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var startupCalls, periodicCalls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		runReconcileLoop(ctx, 15*time.Millisecond,
			func(context.Context) error {
				startupCalls.Add(1)
				return nil
			},
			func(context.Context) error {
				if periodicCalls.Add(1) >= 2 {
					cancel()
				}
				return nil
			},
			slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatalf("reconcile loop did not exit after cancel; startup=%d periodic=%d", startupCalls.Load(), periodicCalls.Load())
	}
	if startupCalls.Load() != 1 || periodicCalls.Load() < 2 {
		t.Fatalf("expected 1 startup call and >=2 periodic ticks, got startup=%d periodic=%d", startupCalls.Load(), periodicCalls.Load())
	}
}

func TestReconcileScheduleEnablesPeriodicRetryOnLocalAndCloudRun(t *testing.T) {
	a := &app.App{}
	interval := 2 * time.Minute

	startup, periodic, got := reconcileSchedule(&config.Config{
		JobBackend:        config.BackendLocal,
		ReconcileInterval: interval,
	}, a)
	if startup == nil || periodic == nil || got != interval {
		t.Fatalf("BackendLocal schedule: startup=%v periodic=%v interval=%v", startup != nil, periodic != nil, got)
	}

	startup, periodic, got = reconcileSchedule(&config.Config{
		JobBackend:        config.BackendCloudRun,
		ReconcileInterval: interval,
	}, a)
	if startup == nil || periodic == nil || got != interval {
		t.Fatalf("BackendCloudRun schedule: startup=%v periodic=%v interval=%v", startup != nil, periodic != nil, got)
	}

	startup, periodic, got = reconcileSchedule(&config.Config{
		JobBackend:        config.BackendNoop,
		ReconcileInterval: interval,
	}, a)
	if startup == nil || periodic != nil || got != 0 {
		t.Fatalf("BackendNoop schedule: startup=%v periodic=%v interval=%v", startup != nil, periodic != nil, got)
	}
}
