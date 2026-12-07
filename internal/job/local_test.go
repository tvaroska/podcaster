package job

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocalDispatcher(t *testing.T) {
	var n atomic.Int32
	done := make(chan struct{})
	d := NewLocal(func(ctx context.Context, id string) error {
		if id != "ep_1" {
			t.Errorf("id %s", id)
		}
		n.Add(1)
		close(done)
		return nil
	}, 1, time.Second, nil)
	if err := d.Enqueue(context.Background(), "ep_1"); err != nil {
		t.Fatal(err)
	}
	<-done
	d.Close()
	if n.Load() != 1 {
		t.Fatalf("processed %d", n.Load())
	}
}

func TestLocalDispatcherContextCancel(t *testing.T) {
	// Create dispatcher with buffer of 1 and a blocked worker
	blockCh := make(chan struct{})
	d := NewLocalWithQueueSize(func(ctx context.Context, id string) error {
		<-blockCh
		return nil
	}, 1, 1, time.Second, nil)
	t.Cleanup(func() {
		close(blockCh)
		d.Close()
	})

	// Fill the worker and the 1-slot channel
	if err := d.Enqueue(context.Background(), "ep_in_worker"); err != nil {
		t.Fatal(err)
	}
	// Give worker time to pull from queue
	time.Sleep(10 * time.Millisecond)
	if err := d.Enqueue(context.Background(), "ep_in_channel"); err != nil {
		t.Fatal(err)
	}

	// Next Enqueue with timed-out context should return ctx.Err() without blocking indefinitely
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := d.Enqueue(ctx, "ep_overflow")
	if err != context.DeadlineExceeded {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestLocalDispatcherClosed(t *testing.T) {
	d := NewLocal(func(ctx context.Context, id string) error {
		return nil
	}, 1, time.Second, nil)
	d.Close()

	if err := d.Enqueue(context.Background(), "ep_after_close"); err != ErrDispatcherClosed {
		t.Fatalf("expected ErrDispatcherClosed, got %v", err)
	}
	if err := d.TryEnqueue("ep_after_close"); err != ErrDispatcherClosed {
		t.Fatalf("expected ErrDispatcherClosed, got %v", err)
	}
}

func TestLocalDispatcherEmptyID(t *testing.T) {
	d := NewLocal(func(ctx context.Context, id string) error {
		return nil
	}, 1, time.Second, nil)
	defer d.Close()

	if err := d.Enqueue(context.Background(), "   "); !errors.Is(err, ErrEpisodeIDRequired) {
		t.Fatalf("expected ErrEpisodeIDRequired, got %v", err)
	}
	if err := d.TryEnqueue(""); !errors.Is(err, ErrEpisodeIDRequired) {
		t.Fatalf("expected ErrEpisodeIDRequired, got %v", err)
	}
}

func TestLocalDispatcherConcurrentClose(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		d := NewLocalWithQueueSize(func(ctx context.Context, id string) error {
			time.Sleep(time.Millisecond)
			return nil
		}, 2, 2, time.Second, nil)

		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					_ = d.Enqueue(context.Background(), "ep_race")
					_ = d.TryEnqueue("ep_race")
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(2 * time.Millisecond)
			d.Close()
		}()
		wg.Wait()
		d.Close()
	}
}

func TestLocalDispatcherCloseCancelsInFlight(t *testing.T) {
	started := make(chan string, 2)
	var processed []string
	var mu sync.Mutex
	var canceled atomic.Bool

	d := NewLocalWithQueueSize(func(ctx context.Context, id string) error {
		mu.Lock()
		processed = append(processed, id)
		mu.Unlock()
		started <- id
		<-ctx.Done()
		canceled.Store(true)
		return ctx.Err()
	}, 1, 4, 30*time.Second, nil)
	d.SetShutdownGrace(40 * time.Millisecond)

	if err := d.Enqueue(context.Background(), "ep_running"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := d.Enqueue(context.Background(), "ep_queued_left_pending"); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	d.Close()
	elapsed := time.Since(start)

	if !canceled.Load() {
		t.Fatal("expected in-flight job context to be canceled by Close")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected Close to return after grace period, took %v", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(processed) != 1 || processed[0] != "ep_running" {
		t.Fatalf("expected queued episode to remain unstarted, processed=%v", processed)
	}
}
