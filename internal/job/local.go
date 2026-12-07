package job

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"
)

var (
	ErrDispatcherClosed = errors.New("local dispatcher is closed")
	ErrClosed           = ErrDispatcherClosed
	ErrQueueFull        = errors.New("job queue is full")
)

// Processor is the function invoked for each queued episode.
type Processor func(ctx context.Context, episodeID string) error

const defaultShutdownGrace = 5 * time.Second

// LocalDispatcher runs work in-process on a bounded worker pool.
type LocalDispatcher struct {
	process Processor
	timeout time.Duration
	grace   time.Duration
	log     *slog.Logger
	jobs    chan string
	done    chan struct{}
	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	once    sync.Once
	mu      sync.RWMutex
	closed  bool
}

func NewLocal(process Processor, workers int, timeout time.Duration, log *slog.Logger) *LocalDispatcher {
	return NewLocalWithQueueSize(process, workers, 64, timeout, log)
}

func NewLocalWithQueueSize(process Processor, workers int, queueSize int, timeout time.Duration, log *slog.Logger) *LocalDispatcher {
	if workers < 1 {
		workers = 1
	}
	if queueSize < 1 {
		queueSize = 64
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	grace := defaultShutdownGrace
	if timeout < grace {
		grace = timeout
	}
	d := &LocalDispatcher{
		process: process,
		timeout: timeout,
		grace:   grace,
		log:     log,
		jobs:    make(chan string, queueSize),
		done:    make(chan struct{}),
		baseCtx: baseCtx,
		cancel:  cancel,
	}
	for i := 0; i < workers; i++ {
		d.wg.Add(1)
		go d.loop()
	}
	return d
}

// SetShutdownGrace configures how long Close waits for an in-flight job before
// cancelling its context. Queued unstarted jobs are always left PENDING.
func (d *LocalDispatcher) SetShutdownGrace(grace time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if grace < 0 {
		grace = 0
	}
	d.grace = grace
}

func (d *LocalDispatcher) Enqueue(ctx context.Context, episodeID string) error {
	episodeID = strings.TrimSpace(episodeID)
	if episodeID == "" {
		return ErrEpisodeIDRequired
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return ErrDispatcherClosed
	}

	select {
	case <-d.done:
		return ErrDispatcherClosed
	default:
	}

	select {
	case d.jobs <- episodeID:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.done:
		return ErrDispatcherClosed
	}
}

// TryEnqueue attempts to enqueue without blocking if the queue is full.
func (d *LocalDispatcher) TryEnqueue(episodeID string) error {
	episodeID = strings.TrimSpace(episodeID)
	if episodeID == "" {
		return ErrEpisodeIDRequired
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return ErrDispatcherClosed
	}

	select {
	case <-d.done:
		return ErrDispatcherClosed
	default:
	}

	select {
	case d.jobs <- episodeID:
		return nil
	case <-d.done:
		return ErrDispatcherClosed
	default:
		return ErrQueueFull
	}
}

func (d *LocalDispatcher) Close() {
	d.once.Do(func() {
		close(d.done)
		d.mu.Lock()
		d.closed = true
		grace := d.grace
		close(d.jobs)
		d.mu.Unlock()
		if grace <= 0 {
			d.cancel()
			return
		}
		finished := make(chan struct{})
		go func() {
			d.wg.Wait()
			close(finished)
		}()
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-finished:
			d.cancel()
		case <-timer.C:
			d.cancel()
		}
	})
	d.wg.Wait()
}

func (d *LocalDispatcher) loop() {
	defer d.wg.Done()
	for {
		select {
		case <-d.done:
			return
		default:
		}
		select {
		case <-d.done:
			return
		case id, ok := <-d.jobs:
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(d.baseCtx, d.timeout)
			err := d.process(ctx, id)
			cancel()
			if err != nil {
				d.log.Error("local job failed", "episode_id", id, "err", err)
			}
		}
	}
}
