package main

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func TestReconcileLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		runReconcileLoop(ctx, 15*time.Millisecond, func(context.Context) error {
			if calls.Add(1) >= 3 {
				cancel()
			}
			return nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatalf("reconcile loop did not exit after cancel; calls=%d", calls.Load())
	}
	if got := calls.Load(); got < 3 {
		t.Fatalf("expected startup call plus periodic ticks (>=3), got %d", got)
	}
}
