package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

func TestProcessPublishes(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ep := &episode.Episode{
		ID:         "ep_test",
		Title:      "Hello",
		ScriptText: "Good morning. Here are your top updates for today.",
		Status:     episode.StatusPending,
		CreatedAt:  now,
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	w := &Worker{
		Store:        st,
		Storage:      blob,
		Engine:       &tts.MockEngine{MP3: mp3},
		FFmpegBin:    "ffmpeg",
		DefaultVoice: "en_US-lessac-medium",
	}
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != episode.StatusReady {
		t.Fatalf("status %s", got.Status)
	}
	if got.AudioURI != "audio/ep_test.mp3" || got.FileSizeBytes == 0 || got.PublishedAt == nil {
		t.Fatalf("episode %+v", got)
	}
	obj, err := blob.Open(ctx, got.AudioURI)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Close()
	body, _ := io.ReadAll(obj)
	if !bytes.Equal(body, mp3) {
		t.Fatal("stored audio mismatch")
	}

	// Re-processing a READY episode is a no-op.
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
}

func TestProcessMarksFailed(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ep := &episode.Episode{
		ID:         "ep_fail",
		Title:      "Hello",
		ScriptText: "Good morning. Here are your top updates for today.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		Store:   st,
		Storage: blob,
		Engine:  failingEngine{},
	}
	if err := w.Process(ctx, ep.ID); err == nil {
		t.Fatal("expected error")
	}
	got, _ := st.Get(ctx, ep.ID)
	if got.Status != episode.StatusFailed || got.ErrorMessage == "" {
		t.Fatalf("got %+v", got)
	}
}

type failingEngine struct{}

func (failingEngine) Synthesize(context.Context, string, string) (*tts.Result, error) {
	return nil, io.ErrUnexpectedEOF
}

func TestProcessFailedIsTerminalAndCloudRunRetriesStayProcessing(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Terminal StatusFailed must NOT be re-claimed by a subsequent worker call (SG-5).
	epFailed := &episode.Episode{
		ID:           "ep_terminal_failed",
		Title:        "Terminal Failure",
		ScriptText:   "Should stay failed.",
		Status:       episode.StatusFailed,
		ErrorMessage: "previous failure",
		CreatedAt:    time.Now().UTC(),
	}
	if err := st.Create(ctx, epFailed); err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		Store:        st,
		Storage:      blob,
		Engine:       &tts.MockEngine{MP3: mp3},
		FFmpegBin:    "ffmpeg",
		DefaultVoice: "en_US-lessac-medium",
	}
	if err := w.Process(ctx, epFailed.ID); err != nil {
		t.Fatalf("expected clean no-op on terminal FAILED, got: %v", err)
	}
	got, err := st.Get(ctx, epFailed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != episode.StatusFailed || got.ErrorMessage != "previous failure" {
		t.Fatalf("expected terminal FAILED preserved, got %+v", got)
	}

	// 2. Cloud Run attempt 0 with MaxRetries=1 keeps PROCESSING so REST/MCP stay working,
	//    then attempt 1 reclaims PROCESSING and publishes READY.
	epRetry := &episode.Episode{
		ID:         "ep_cloudrun_retry",
		Title:      "Cloud Run Retry",
		ScriptText: "Transient failure then success.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, epRetry); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "0")
	wFail := &Worker{Store: st, Storage: blob, Engine: failingEngine{}, MaxRetries: 1}
	if err := wFail.Process(ctx, epRetry.ID); err == nil {
		t.Fatal("expected attempt 0 error")
	}
	mid, err := st.Get(ctx, epRetry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mid.Status != episode.StatusProcessing {
		t.Fatalf("expected attempt 0 to stay PROCESSING while retry pending, got %s", mid.Status)
	}
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "1")
	w.MaxRetries = 1
	if err := w.Process(ctx, epRetry.ID); err != nil {
		t.Fatalf("expected attempt 1 reclaim to succeed, got: %v", err)
	}
	done, err := st.Get(ctx, epRetry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != episode.StatusReady {
		t.Fatalf("expected READY after retry reclaim, got %s", done.Status)
	}

	// 3. Final Cloud Run attempt (attempt 1 with MaxRetries=1) transitions to terminal FAILED.
	epExhaust := &episode.Episode{
		ID:         "ep_exhaust",
		Title:      "Exhausted",
		ScriptText: "Fails on final attempt.",
		Status:     episode.StatusProcessing,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, epExhaust); err != nil {
		t.Fatal(err)
	}
	if err := wFail.Process(ctx, epExhaust.ID); err == nil {
		t.Fatal("expected final attempt error")
	}
	final, err := st.Get(ctx, epExhaust.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != episode.StatusFailed {
		t.Fatalf("expected terminal FAILED after retries exhausted, got %s", final.Status)
	}
}

func TestProcessReclaimProcessingOnTaskRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// Create an episode in StatusProcessing (as if previous container crashed)
	ep := &episode.Episode{
		ID:         "ep_crashed",
		Title:      "Crashed Task",
		ScriptText: "Reclaiming crashed task.",
		Status:     episode.StatusProcessing,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	w := &Worker{
		Store:        st,
		Storage:      blob,
		Engine:       &tts.MockEngine{MP3: mp3},
		FFmpegBin:    "ffmpeg",
		DefaultVoice: "en_US-lessac-medium",
	}

	// Without retry environment variable, it skips to avoid collision
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Get(ctx, ep.ID)
	if got.Status != episode.StatusProcessing {
		t.Fatalf("expected status to remain PROCESSING, got %s", got.Status)
	}

	// With CLOUD_RUN_TASK_ATTEMPT=1, it reclaims and finishes!
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "1")
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatalf("expected reclaim to succeed, got: %v", err)
	}
	got, _ = st.Get(ctx, ep.ID)
	if got.Status != episode.StatusReady {
		t.Fatalf("expected status READY, got %s", got.Status)
	}
}

func findBeep(t *testing.T) string {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "testdata", "beep.mp3"),
		filepath.Join("testdata", "beep.mp3"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	t.Fatal("beep.mp3 not found")
	return ""
}

type cancelOnSynthesizeEngine struct {
	cancel context.CancelFunc
}

func (e cancelOnSynthesizeEngine) Synthesize(ctx context.Context, _ string, _ string) (*tts.Result, error) {
	e.cancel()
	return nil, ctx.Err()
}

func TestProcessMarksFailedOnCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ep := &episode.Episode{
		ID:         "ep_cancel",
		Title:      "Canceled",
		ScriptText: "Good morning. This synthesis will time out.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(context.Background(), ep); err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		Store:   st,
		Storage: blob,
		Engine:  cancelOnSynthesizeEngine{cancel: cancel},
	}
	if err := w.Process(ctx, ep.ID); err == nil {
		t.Fatal("expected error from canceled context")
	}
	got, err := st.Get(context.Background(), ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != episode.StatusFailed || got.ErrorMessage == "" {
		t.Fatalf("expected FAILED status with error message, got %+v", got)
	}
}

type zeroDurationEngine struct {
	mp3 []byte
}

func (e zeroDurationEngine) Synthesize(_ context.Context, _ string, _ string) (*tts.Result, error) {
	return &tts.Result{
		Reader:          io.NopCloser(bytes.NewReader(e.mp3)),
		ContentType:     "audio/mpeg",
		Extension:       "mp3",
		DurationSeconds: 0,
	}, nil
}

func TestProcessFallbackMP3Duration(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}
	ep := &episode.Episode{
		ID:         "ep_dur_fallback",
		Title:      "Duration Fallback",
		ScriptText: "Good morning. Testing pure-Go MP3 duration fallback.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		Store:     st,
		Storage:   blob,
		Engine:    zeroDurationEngine{mp3: mp3},
		FFmpegBin: "/nonexistent/ffmpeg",
	}
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DurationSeconds <= 0 {
		t.Fatalf("expected positive fallback duration, got %v", got.DurationSeconds)
	}
}

type chaptersEngine struct {
	mp3      []byte
	chapters []episode.Chapter
}

func (e chaptersEngine) Synthesize(_ context.Context, _, _ string) (*tts.Result, error) {
	return &tts.Result{
		Reader:          io.NopCloser(bytes.NewReader(e.mp3)),
		ContentType:     "audio/mpeg",
		Extension:       "mp3",
		DurationSeconds: 120,
		Chapters:        e.chapters,
	}, nil
}

func TestProcessPersistsResolvedChaptersAndSkipsCancelled(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	ep := &episode.Episode{
		ID:         "ep_chapters",
		Title:      "Chaptered Briefing",
		ScriptText: "[CHAPTER: Intro]\nHello.\n[CHAPTER: Deep Dive]\nDetails.",
		Chapters: []episode.Chapter{
			{StartSeconds: 0, Title: "Intro", URL: "https://example.com/intro"},
			{StartSeconds: 99, Title: "Deep Dive", ImageURL: "https://example.com/deep.png"},
		},
		Status:    episode.StatusPending,
		CreatedAt: time.Now().UTC(),
	}
	if err := st.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	w := &Worker{
		Store:   st,
		Storage: blob,
		Engine: chaptersEngine{
			mp3: mp3,
			chapters: []episode.Chapter{
				{StartSeconds: 0, Title: "Intro"},
				{StartSeconds: 42.35, Title: "Deep Dive"},
			},
		},
	}
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Chapters) != 2 || got.Chapters[1].StartSeconds != 42.35 ||
		got.Chapters[0].URL != "https://example.com/intro" ||
		got.Chapters[1].ImageURL != "https://example.com/deep.png" {
		t.Fatalf("expected merged exact chapters preserving URL/ImageURL, got %+v", got.Chapters)
	}

	// Cancelled episode must NOT be retried by worker.claim.
	cancelled := &episode.Episode{
		ID:           "ep_cancelled",
		Title:        "Cancelled",
		ScriptText:   "Should never run.",
		Status:       episode.StatusFailed,
		ErrorMessage: episode.CancelledErrorPrefix + " cancelled by client",
		CreatedAt:    time.Now().UTC(),
	}
	if err := st.Create(ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	if err := w.Process(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	gotCancelled, _ := st.Get(ctx, cancelled.ID)
	if gotCancelled.Status != episode.StatusFailed || !episode.IsCancelledMessage(gotCancelled.ErrorMessage) {
		t.Fatalf("cancelled episode should stay failed/cancelled, got %+v", gotCancelled)
	}
}

type hookEngine struct {
	fn func(ctx context.Context) (*tts.Result, error)
}

func (h hookEngine) Synthesize(ctx context.Context, _ string, _ string) (*tts.Result, error) {
	return h.fn(ctx)
}

func TestWorkerFailAndPublishPreserveCancelAndPatchedMetadata(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Episode is cancelled + PATCHed while synthesis is running, then synthesis fails.
	// Worker.fail must preserve both the cancelled ErrorMessage and PATCHed title.
	ep1 := &episode.Episode{
		ID:         "ep_fail_cancelled",
		Title:      "Old Title",
		ScriptText: "Hello",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	w1 := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, err := st.MutateEpisode(ctx, ep1.ID, func(cur *episode.Episode) error {
				cur.Title = "Patched Title"
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = episode.CancelledErrorPrefix + " user cancelled"
				return nil
			})
			if err != nil {
				t.Errorf("concurrent cancel mutate: %v", err)
			}
			return nil, errors.New("kokoro aborted")
		}},
	}
	if err := w1.Process(ctx, ep1.ID); err == nil {
		t.Fatal("expected synthesis error")
	}
	got1, err := st.Get(ctx, ep1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got1.Title != "Patched Title" || got1.Status != episode.StatusFailed || !episode.IsCancelledMessage(got1.ErrorMessage) {
		t.Fatalf("worker.fail overwrote cancel/PATCH state: %+v", got1)
	}

	// Case 2: Episode is cancelled while synthesis succeeds; worker must NOT resurrect it to READY.
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}
	ep2 := &episode.Episode{
		ID:         "ep_pub_cancelled",
		Title:      "To Cancel",
		ScriptText: "Hello",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep2); err != nil {
		t.Fatal(err)
	}
	w2 := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, err := st.MutateEpisode(ctx, ep2.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = episode.CancelledErrorPrefix + " aborted mid-flight"
				return nil
			})
			if err != nil {
				t.Errorf("concurrent cancel mutate: %v", err)
			}
			return &tts.Result{
				Reader:      io.NopCloser(bytes.NewReader(mp3)),
				ContentType: "audio/mpeg",
				Extension:   "mp3",
			}, nil
		}},
	}
	if err := w2.Process(ctx, ep2.ID); err != nil {
		t.Fatalf("expected clean skip on cancelled episode, got %v", err)
	}
	got2, err := st.Get(ctx, ep2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != episode.StatusFailed || !episode.IsCancelledMessage(got2.ErrorMessage) {
		t.Fatalf("worker.Process resurrected cancelled episode: %+v", got2)
	}
}

type flakyMutateStore struct {
	store.Store
	failRemaining int
	calls         int
	err           error
}

func (f *flakyMutateStore) MutateEpisode(ctx context.Context, id string, fn func(ep *episode.Episode) error) (*episode.Episode, error) {
	f.calls++
	if f.failRemaining > 0 {
		f.failRemaining--
		return nil, f.err
	}
	return f.Store.MutateEpisode(ctx, id, fn)
}

func TestProcessRetriesMarkReady(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Two transient MutateEpisode errors recover on attempt 3 even after parent ctx cancels.
	ep1 := &episode.Episode{ID: "ep_pub_retry_ok", Title: "Retry OK", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	flakyOK := &flakyMutateStore{Store: st, failRemaining: 2, err: errors.New("transient db lock")}
	runCtx, cancel := context.WithCancel(ctx)
	wOK := &Worker{
		Store:             flakyOK,
		Storage:           blob,
		PublishRetryDelay: time.Millisecond,
		Engine: hookEngine{fn: func(context.Context) (*tts.Result, error) {
			cancel()
			return &tts.Result{
				Reader:          io.NopCloser(bytes.NewReader(mp3)),
				ContentType:     "audio/mpeg",
				Extension:       "mp3",
				DurationSeconds: 1.5,
			}, nil
		}},
	}
	if err := wOK.Process(runCtx, ep1.ID); err != nil {
		t.Fatalf("expected publish retry to recover, got: %v", err)
	}
	if flakyOK.calls != 3 {
		t.Fatalf("expected 3 MutateEpisode calls, got %d", flakyOK.calls)
	}
	got1, _ := st.Get(ctx, ep1.ID)
	if got1.Status != episode.StatusReady {
		t.Fatalf("expected READY after transient retry, got %+v", got1)
	}

	// 2. Persistent mark-READY failures (all 3 attempts) call fail() so row becomes FAILED (not stuck PROCESSING).
	ep2 := &episode.Episode{ID: "ep_pub_retry_fail", Title: "Retry Fail", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep2); err != nil {
		t.Fatal(err)
	}
	flakyFail := &flakyMutateStore{Store: st, failRemaining: 3, err: errors.New("write timeout")}
	wFail := &Worker{
		Store:             flakyFail,
		Storage:           blob,
		PublishRetryDelay: time.Millisecond,
		Engine:            &tts.MockEngine{MP3: mp3},
	}
	if err := wFail.Process(ctx, ep2.ID); err == nil {
		t.Fatal("expected error when all mark-READY attempts fail")
	}
	got2, _ := st.Get(ctx, ep2.ID)
	if got2.Status != episode.StatusFailed || got2.ErrorMessage == "" {
		t.Fatalf("expected FAILED after exhausted mark-READY retries, got %+v", got2)
	}
}

func TestWorkerDuplicateExecution(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "dup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// Guard 1: CLOUD_RUN_TASK_ATTEMPT=0 must NOT reclaim an already PROCESSING episode.
	ep1 := &episode.Episode{ID: "ep_dup_attempt0", Title: "Dup 1", ScriptText: "Hello.", Status: episode.StatusProcessing, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "0")
	ran := false
	w1 := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(context.Context) (*tts.Result, error) {
			ran = true
			return nil, errors.New("should not run on attempt 0")
		}},
	}
	if err := w1.Process(ctx, ep1.ID); err != nil {
		t.Fatalf("attempt 0 skip returned err: %v", err)
	}
	if ran {
		t.Fatal("CLOUD_RUN_TASK_ATTEMPT=0 reclaimed PROCESSING episode")
	}
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "")

	// Guard 2: Publish skips if another worker already published READY mid-flight.
	origPub := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	ep2 := &episode.Episode{ID: "ep_dup_pub", Title: "Dup 2", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep2); err != nil {
		t.Fatal(err)
	}
	w2 := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, err := st.MutateEpisode(ctx, ep2.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusReady
				cur.AudioURI = "audio/winner.mp3"
				cur.DurationSeconds = 99
				cur.PublishedAt = &origPub
				return nil
			})
			if err != nil {
				t.Errorf("seed winner publish: %v", err)
			}
			return &tts.Result{
				Reader:          io.NopCloser(bytes.NewReader(mp3)),
				ContentType:     "audio/mpeg",
				Extension:       "mp3",
				DurationSeconds: 12,
			}, nil
		}},
	}
	if err := w2.Process(ctx, ep2.ID); err != nil {
		t.Fatalf("duplicate publish skip returned err: %v", err)
	}
	got2, _ := st.Get(ctx, ep2.ID)
	if got2.Status != episode.StatusReady || got2.AudioURI != "audio/winner.mp3" || got2.DurationSeconds != 99 {
		t.Fatalf("duplicate worker overwrote READY episode: %+v", got2)
	}

	// Guard 3: fail() preserves READY when another worker won while this worker errored.
	ep3 := &episode.Episode{ID: "ep_dup_fail", Title: "Dup 3", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep3); err != nil {
		t.Fatal(err)
	}
	w3 := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, err := st.MutateEpisode(ctx, ep3.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusReady
				cur.AudioURI = "audio/winner3.mp3"
				cur.PublishedAt = &origPub
				return nil
			})
			if err != nil {
				t.Errorf("seed winner3: %v", err)
			}
			return nil, errors.New("stale worker failed")
		}},
	}
	if err := w3.Process(ctx, ep3.ID); err == nil {
		t.Fatal("expected error returned from failing stale worker")
	}
	got3, _ := st.Get(ctx, ep3.ID)
	if got3.Status != episode.StatusReady || got3.ErrorMessage != "" || got3.AudioURI != "audio/winner3.mp3" {
		t.Fatalf("stale worker fail() clobbered READY episode: %+v", got3)
	}
}
