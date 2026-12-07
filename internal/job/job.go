package job

import "context"

// Dispatcher starts asynchronous TTS work for an episode.
type Dispatcher interface {
	Enqueue(ctx context.Context, episodeID string) error
}

// NoopDispatcher acknowledges Enqueue without running synthesis (used when an external
// worker container claims PENDING rows directly, e.g. container-to-container E2E).
type NoopDispatcher struct{}

func (NoopDispatcher) Enqueue(context.Context, string) error { return nil }
