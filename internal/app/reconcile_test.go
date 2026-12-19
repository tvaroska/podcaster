package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/job"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
	"github.com/tvaroska/podcaster/internal/worker"
)

type gatedEngine struct {
	startedOnce sync.Once
	started     chan struct{}
	release     chan struct{}
	calls       atomic.Int32
	mp3         []byte
}

func (g *gatedEngine) Synthesize(ctx context.Context, _ string, _ string) (*tts.Result, error) {
	if g.calls.Add(1) == 1 {
		g.startedOnce.Do(func() { close(g.started) })
		select {
		case <-g.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return (&tts.MockEngine{MP3: g.mp3}).Synthesize(ctx, "ok", "af_heart")
}
func TestLocalDeferredEnqueueIsRetried(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "local_deferred.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	eng := &gatedEngine{
		started: make(chan struct{}),
		release: make(chan struct{}),
		mp3:     []byte("ID3mockmp3payload"),
	}
	w := &worker.Worker{
		Store:        st,
		Storage:      blob,
		Engine:       eng,
		DefaultVoice: "af_heart",
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	cfg := &config.Config{
		JobBackend:       config.BackendLocal,
		WorkerTimeout:    30 * time.Second,
		DefaultVoice:     "af_heart",
		MinContentLength: 10,
		MaxContentLength: 100000,
		MaxTitleLength:   200,
	}

	a := &App{
		Cfg:     cfg,
		Store:   st,
		Storage: blob,
		Worker:  w,
		Engine:  eng,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	a.deferredCancel = loopCancel
	a.startLocalDeferredLoop(loopCtx)
	disp := job.NewLocalWithQueueSize(func(jobCtx context.Context, id string) error {
		perr := w.Process(jobCtx, id)
		if a.hasDeferred.Load() {
			a.wakeDeferred()
		}
		return perr
	}, 1, 1, cfg.WorkerTimeout, a.Log)
	a.Jobs = disp
	a.localJob = disp
	t.Cleanup(func() { _ = a.Close() })

	// 1. First episode occupies the single worker goroutine.
	ep1, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:   "First In Flight",
		Content: "Good morning. Episode one holds the worker.",
	})
	if err != nil {
		t.Fatalf("CreateEpisode 1: %v", err)
	}
	select {
	case <-eng.started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start first episode")
	}

	// 2. Second episode fills the 1-slot local queue channel (PENDING without enqueue error).
	ep2, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:   "Second Queued",
		Content: "Good morning. Episode two fills the local queue.",
	})
	if err != nil {
		t.Fatalf("CreateEpisode 2: %v", err)
	}

	// 3. Third episode hits full queue and times out -> DeferredEnqueueError.
	shortCtx, cancelShort := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelShort()
	ep3, err := a.CreateEpisode(shortCtx, episode.CreateInput{
		Title:   "Third Deferred",
		Content: "Good morning. Episode three is deferred while queue is full.",
	})
	var de *DeferredEnqueueError
	if !errors.As(err, &de) || ep3 == nil {
		t.Fatalf("CreateEpisode 3: got ep=%v err=%v, want DeferredEnqueueError", ep3, err)
	}
	got3, err := st.Get(ctx, ep3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got3.Status != episode.StatusPending || !strings.HasPrefix(got3.ErrorMessage, enqueueFailurePrefix) {
		t.Fatalf("deferred episode state = %+v, want PENDING with enqueue failure prefix", got3)
	}

	// Unblock worker; ep1 finishes, triggers local deferred retry, and all 3 reach READY without restart.
	close(eng.release)
	deadline := time.Now().Add(5 * time.Second)
	for _, id := range []string{ep1.ID, ep2.ID, ep3.ID} {
		for {
			ep, gerr := st.Get(ctx, id)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if ep.Status == episode.StatusReady {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("episode %s did not reach READY (status=%s err=%q)", id, ep.Status, ep.ErrorMessage)
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	// Verify ReconcileDeferred leaves normal queued PENDING episodes untouched (no double dispatch).
	spy := &spyDispatcher{}
	aOnly := &App{
		Cfg:   cfg,
		Store: st,
		Jobs:  spy,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	now := time.Now().UTC()
	if err := st.Create(ctx, &episode.Episode{
		ID:         "ep_normal_queued",
		Title:      "Queued Normally",
		ScriptText: "Already in channel.",
		Status:     episode.StatusPending,
		CreatedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Create(ctx, &episode.Episode{
		ID:           "ep_needs_retry",
		Title:        "Needs Retry",
		ScriptText:   "Deferred earlier.",
		Status:       episode.StatusPending,
		ErrorMessage: enqueueFailurePrefix + "context deadline exceeded",
		CreatedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := aOnly.ReconcileDeferred(ctx); err != nil {
		t.Fatalf("ReconcileDeferred: %v", err)
	}
	if len(spy.enqueued) != 1 || spy.enqueued[0] != "ep_needs_retry" {
		t.Fatalf("ReconcileDeferred enqueued %v, want only [ep_needs_retry]", spy.enqueued)
	}
}
func TestAppReconciliation(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{
		ListenAddr:       ":0",
		PublicBaseURL:    "http://podcast.example.com",
		AgentAPIKey:      "secret-key",
		FeedUsername:     "podcast",
		FeedPassword:     "s3cret",
		FeedToken:        "feed-token",
		StoreBackend:     config.BackendSQLite,
		SQLitePath:       filepath.Join(dir, "reconcile.db"),
		StorageBackend:   config.BackendLocal,
		LocalDataDir:     filepath.Join(dir, "data"),
		JobBackend:       config.BackendLocal,
		TTSEngine:        config.EngineMock,
		FFmpegBin:        "ffmpeg",
		DefaultVoice:     config.DefaultVoice,
		MinContentLength: 1,
		MaxContentLength: 10000,
		MaxTitleLength:   100,
		WorkerTimeout:    time.Second,
	}

	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Open app with dispatcher disabled to seed stranded episodes in DB.
	appSeed, err := OpenWithOptions(ctx, cfg, log, Options{DisableDispatcher: true})
	if err != nil {
		t.Fatal(err)
	}

	// Seed one episode stuck in PROCESSING (e.g. previous crash)
	epProc := &episode.Episode{
		ID:         "ep_stranded_proc",
		Title:      "Stranded Processing",
		ScriptText: "Some text to speak.",
		Status:     episode.StatusProcessing,
		CreatedAt:  time.Now().UTC(),
	}
	if err := appSeed.Store.Create(ctx, epProc); err != nil {
		t.Fatal(err)
	}

	// Seed one episode stuck in PENDING (e.g. queued before abrupt server kill)
	epPend := &episode.Episode{
		ID:         "ep_stranded_pend",
		Title:      "Stranded Pending",
		ScriptText: "Another text to speak.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := appSeed.Store.Create(ctx, epPend); err != nil {
		t.Fatal(err)
	}
	_ = appSeed.Close()

	// Open app normally (with local dispatcher enabled) and run Reconcile.
	appLive, err := Open(ctx, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = appLive.Close() })

	if err := appLive.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}

	// Wait for background worker to synthesize both episodes
	deadline := time.Now().Add(3 * time.Second)
	for {
		e1, _ := appLive.Store.Get(ctx, epProc.ID)
		e2, _ := appLive.Store.Get(ctx, epPend.ID)
		if e1 != nil && e1.Status == episode.StatusReady && e2 != nil && e2.Status == episode.StatusReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for reconciled episodes to reach READY; status1=%v status2=%v", e1.Status, e2.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
func TestAppReconcileCloudRunStalenessCutoff(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "cloudrun.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	recentProc := &episode.Episode{
		ID:         "ep_recent_proc",
		Title:      "Recent Processing",
		ScriptText: "Still running on Cloud Run Job",
		Status:     episode.StatusProcessing,
		CreatedAt:  now.Add(-2 * time.Minute),
	}
	staleProc := &episode.Episode{
		ID:         "ep_stale_proc",
		Title:      "Stale Processing",
		ScriptText: "Timed out on Cloud Run Job",
		Status:     episode.StatusProcessing,
		CreatedAt:  now.Add(-45 * time.Minute),
	}
	recentPend := &episode.Episode{
		ID:         "ep_recent_pend",
		Title:      "Recent Pending",
		ScriptText: "Just enqueued",
		Status:     episode.StatusPending,
		CreatedAt:  now.Add(-1 * time.Minute),
	}
	stalePend := &episode.Episode{
		ID:         "ep_stale_pend",
		Title:      "Stale Pending",
		ScriptText: "Stranded pending",
		Status:     episode.StatusPending,
		CreatedAt:  now.Add(-40 * time.Minute),
	}
	for _, ep := range []*episode.Episode{recentProc, staleProc, recentPend, stalePend} {
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	disp := &spyDispatcher{}
	a := &App{
		Cfg: &config.Config{
			JobBackend:    config.BackendCloudRun,
			WorkerTimeout: 15 * time.Minute,
		},
		Store: st,
		Jobs:  disp,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if err := a.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Recent PROCESSING episode must NOT be clobbered.
	gotRecentProc, err := st.Get(ctx, recentProc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRecentProc.Status != episode.StatusProcessing {
		t.Fatalf("expected recent PROCESSING episode to stay PROCESSING, got %s", gotRecentProc.Status)
	}

	// Stale PROCESSING episode MUST be reset to PENDING.
	gotStaleProc, err := st.Get(ctx, staleProc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotStaleProc.Status != episode.StatusPending {
		t.Fatalf("expected stale PROCESSING episode to be reset to PENDING, got %s", gotStaleProc.Status)
	}

	// Only stale episodes (staleProc after reset + stalePend) should be re-enqueued.
	if len(disp.enqueued) != 2 {
		t.Fatalf("expected 2 enqueued episodes, got %v", disp.enqueued)
	}
	seen := map[string]bool{}
	for _, id := range disp.enqueued {
		seen[id] = true
	}
	if !seen[staleProc.ID] || !seen[stalePend.ID] || seen[recentProc.ID] || seen[recentPend.ID] {
		t.Fatalf("unexpected enqueued set: %v", disp.enqueued)
	}
}
func TestReconcileKeepsInFlightJob(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "inflight.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	recentClaim := now.Add(-20 * time.Minute) // inside (1+1)*15m = 30m window
	staleClaim := now.Add(-35 * time.Minute)  // outside (1+1)*15m = 30m window

	// CreatedAt is 50m ago (would be considered stale by the old CreatedAt check),
	// but a retry/re-dispatch claimed it 20m ago within the (maxRetries+1)*timeout window.
	inFlight := &episode.Episode{
		ID:         "ep_inflight_retry",
		Title:      "In Flight Retry",
		ScriptText: "Still running.",
		Status:     episode.StatusProcessing,
		CreatedAt:  now.Add(-50 * time.Minute),
		ClaimedAt:  &recentClaim,
	}
	trulyStale := &episode.Episode{
		ID:         "ep_truly_stale",
		Title:      "Truly Stale",
		ScriptText: "Crashed past retries.",
		Status:     episode.StatusProcessing,
		CreatedAt:  now.Add(-60 * time.Minute),
		ClaimedAt:  &staleClaim,
	}
	for _, ep := range []*episode.Episode{inFlight, trulyStale} {
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	disp := &spyDispatcher{}
	a := &App{
		Cfg: &config.Config{
			JobBackend:       config.BackendCloudRun,
			WorkerTimeout:    15 * time.Minute,
			WorkerMaxRetries: 1,
		},
		Store: st,
		Jobs:  disp,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := a.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	gotInFlight, _ := st.Get(ctx, inFlight.ID)
	if gotInFlight.Status != episode.StatusProcessing {
		t.Fatalf("in-flight retry was reset to %s", gotInFlight.Status)
	}
	gotStale, _ := st.Get(ctx, trulyStale.ID)
	if gotStale.Status != episode.StatusPending {
		t.Fatalf("truly stale episode stayed %s, want PENDING", gotStale.Status)
	}
	if len(disp.enqueued) != 1 || disp.enqueued[0] != trulyStale.ID {
		t.Fatalf("expected only %s re-enqueued, got %v", trulyStale.ID, disp.enqueued)
	}
	// A second immediate Reconcile tick must NOT re-dispatch trulyStale again within WorkerTimeout.
	if err := a.Reconcile(ctx); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if len(disp.enqueued) != 1 {
		t.Fatalf("second Reconcile double-dispatched episode: %v", disp.enqueued)
	}
}
func TestReconcilePaginatesPast100AndConcurrentLeaseIsAtomic(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "paginate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	stale := now.Add(-2 * time.Hour)
	recent := now.Add(-1 * time.Minute)

	// Seed 105 recent PROCESSING rows (newer) and 5 stale PROCESSING rows (older)
	// so the stale rows sit past the 100-row first page.
	for i := 0; i < 105; i++ {
		c := recent
		ep := &episode.Episode{
			ID:         "ep_recent_" + strconv.Itoa(i),
			Title:      "Recent",
			ScriptText: "Active synthesis.",
			Status:     episode.StatusProcessing,
			CreatedAt:  recent.Add(time.Duration(i) * time.Millisecond),
			ClaimedAt:  &c,
		}
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		c := stale
		ep := &episode.Episode{
			ID:         "ep_stale_" + strconv.Itoa(i),
			Title:      "Stale",
			ScriptText: "Stranded past page 1.",
			Status:     episode.StatusProcessing,
			CreatedAt:  stale.Add(time.Duration(i) * time.Millisecond),
			ClaimedAt:  &c,
		}
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}
	// Seed 105 recent PENDING rows and 3 stale PENDING rows behind them.
	for i := 0; i < 105; i++ {
		ep := &episode.Episode{
			ID:         "ep_pend_recent_" + strconv.Itoa(i),
			Title:      "Recent Pend",
			ScriptText: "Just created.",
			Status:     episode.StatusPending,
			CreatedAt:  recent.Add(time.Duration(i) * time.Millisecond),
		}
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		ep := &episode.Episode{
			ID:         "ep_pend_stale_" + strconv.Itoa(i),
			Title:      "Stale Pend",
			ScriptText: "Stranded pending past page 1.",
			Status:     episode.StatusPending,
			CreatedAt:  stale.Add(time.Duration(i) * time.Millisecond),
		}
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	disp := &spyDispatcher{}
	a := &App{
		Cfg: &config.Config{
			JobBackend:       config.BackendCloudRun,
			WorkerTimeout:    15 * time.Minute,
			WorkerMaxRetries: 1,
		},
		Store: st,
		Jobs:  disp,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// Run 4 concurrent Reconcile sweeps; each stale episode must be dispatched exactly once.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.Reconcile(ctx); err != nil {
				t.Errorf("concurrent Reconcile: %v", err)
			}
		}()
	}
	wg.Wait()

	if len(disp.enqueued) != 8 {
		t.Fatalf("expected exactly 8 stale episodes dispatched once across concurrent sweeps, got %d: %v", len(disp.enqueued), disp.enqueued)
	}
	counts := map[string]int{}
	for _, id := range disp.enqueued {
		counts[id]++
		if counts[id] > 1 {
			t.Fatalf("episode %s was double-dispatched: %v", id, disp.enqueued)
		}
	}
	for i := 0; i < 5; i++ {
		id := "ep_stale_" + strconv.Itoa(i)
		if counts[id] != 1 {
			t.Fatalf("stale PROCESSING episode %s missing from dispatches: %v", id, counts)
		}
	}
	for i := 0; i < 3; i++ {
		id := "ep_pend_stale_" + strconv.Itoa(i)
		if counts[id] != 1 {
			t.Fatalf("stale PENDING episode %s missing from dispatches: %v", id, counts)
		}
	}
}
func TestReconcileFailsEpisodeAfterDispatchLimit(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "limit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	stale := now.Add(-2 * time.Hour)

	// 1. Episode created normally (DispatchCount=1) that repeatedly gets stuck in PROCESSING.
	disp := &spyDispatcher{}
	a := &App{
		Cfg: &config.Config{
			JobBackend:       config.BackendCloudRun,
			WorkerTimeout:    15 * time.Minute,
			WorkerMaxRetries: 1,
			DefaultVoice:     config.DefaultVoice,
			MinContentLength: 5,
			MaxContentLength: 1000,
			MaxTitleLength:   100,
		},
		Store:         st,
		Jobs:          disp,
		MaxDispatches: 3,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ep, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:   "Crash Loop",
		Content: "Text that triggers OOM on every worker run.",
	})
	if err != nil {
		t.Fatalf("CreateEpisode: %v", err)
	}
	if ep.DispatchCount != 1 {
		t.Fatalf("initial DispatchCount=%d, want 1", ep.DispatchCount)
	}

	// Simulate two stranded PROCESSING crashes (dispatches #2 and #3), then a 3rd crash exceeding cap.
	for cycle := 2; cycle <= 3; cycle++ {
		_, err = st.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
			cur.Status = episode.StatusProcessing
			c := stale
			cur.ClaimedAt = &c
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile cycle %d: %v", cycle, err)
		}
		got, _ := st.Get(ctx, ep.ID)
		if got.Status != episode.StatusPending || got.DispatchCount != cycle {
			t.Fatalf("cycle %d: got status=%s dispatch_count=%d, want PENDING/%d", cycle, got.Status, got.DispatchCount, cycle)
		}
	}

	// Third execution also crashes in PROCESSING; next Reconcile must mark terminal FAILED with no new Enqueue.
	enqueuedBefore := len(disp.enqueued)
	_, err = st.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
		cur.Status = episode.StatusProcessing
		c := stale
		cur.ClaimedAt = &c
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Reconcile(ctx); err != nil {
		t.Fatalf("final Reconcile: %v", err)
	}
	final, _ := st.Get(ctx, ep.ID)
	if final.Status != episode.StatusFailed || !strings.Contains(final.ErrorMessage, "exceeded maximum synthesis dispatch attempts (3)") {
		t.Fatalf("expected terminal FAILED after dispatch limit, got %+v", final)
	}
	if len(disp.enqueued) != enqueuedBefore {
		t.Fatalf("expected no further dispatches after limit, got %d -> %d", enqueuedBefore, len(disp.enqueued))
	}

	// 2. Episode whose Enqueue fails permanently also terminates in FAILED after MaxDispatches.
	dispFail := &spyDispatcher{err: errors.New("quota permanently exhausted")}
	aFail := &App{
		Cfg:           a.Cfg,
		Store:         st,
		Jobs:          dispFail,
		MaxDispatches: 2,
		Log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	epDef, err := aFail.CreateEpisode(ctx, episode.CreateInput{
		Title:   "Permanent Enqueue Failure",
		Content: "Will fail enqueue on every reconcile tick.",
	})
	var de *DeferredEnqueueError
	if !errors.As(err, &de) {
		t.Fatalf("expected DeferredEnqueueError, got %v", err)
	}
	if epDef.DispatchCount != 0 {
		t.Fatalf("deferred create DispatchCount=%d, want 0", epDef.DispatchCount)
	}
	for tick := 1; tick <= 2; tick++ {
		if err := aFail.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile deferred tick %d: %v", tick, err)
		}
		got, _ := st.Get(ctx, epDef.ID)
		if got.Status != episode.StatusPending || got.DispatchCount != tick {
			t.Fatalf("deferred tick %d: got status=%s count=%d, want PENDING/%d", tick, got.Status, got.DispatchCount, tick)
		}
	}
	if err := aFail.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile deferred cap tick: %v", err)
	}
	gotDef, _ := st.Get(ctx, epDef.ID)
	if gotDef.Status != episode.StatusFailed || !strings.Contains(gotDef.ErrorMessage, "exceeded maximum synthesis dispatch attempts (2)") {
		t.Fatalf("expected deferred episode to terminate FAILED, got %+v", gotDef)
	}
}
