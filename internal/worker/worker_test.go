package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

func TestProcessPublishes(t *testing.T) {
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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

	// Terminal StatusFailed must NOT be re-claimed by a subsequent worker call (SG-5).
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

	// Retry attempt 0 with MaxRetries=1 keeps PROCESSING so REST/MCP stay working,
	// then attempt 1 reclaims PROCESSING and publishes READY.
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
	wFail := &Worker{Store: st, Storage: blob, Engine: failingEngine{}, MaxRetries: 1, TaskAttempt: 0}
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
	w.MaxRetries = 1
	w.TaskAttempt = 1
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

	// Final retry attempt (attempt 1 with MaxRetries=1) transitions to terminal FAILED.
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
	wFail.TaskAttempt = 1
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
	ctx := t.Context()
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

	// With TaskAttempt=0, worker skips to avoid collision even if env is set externally.
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "1")
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := st.Get(ctx, ep.ID)
	if got.Status != episode.StatusProcessing {
		t.Fatalf("expected status to remain PROCESSING with TaskAttempt=0, got %s", got.Status)
	}

	// With TaskAttempt=1 injected by caller, worker reclaims and finishes.
	w.TaskAttempt = 1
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
	ctx, cancel := context.WithCancel(t.Context())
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
	if err := st.Create(t.Context(), ep); err != nil {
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
	got, err := st.Get(t.Context(), ep.ID)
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
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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
	ctx := t.Context()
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

	// Two transient MutateEpisode errors recover on attempt 3 even after parent ctx cancels.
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

	// Persistent mark-READY failures (all 3 attempts) call fail() so row becomes FAILED (not stuck PROCESSING).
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
	ctx := t.Context()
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

	// Guard: TaskAttempt=0 must NOT reclaim an already PROCESSING episode.
	ep1 := &episode.Episode{ID: "ep_dup_attempt0", Title: "Dup 1", ScriptText: "Hello.", Status: episode.StatusProcessing, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	ran := false
	w1 := &Worker{
		Store:       st,
		Storage:     blob,
		TaskAttempt: 0,
		Engine: hookEngine{fn: func(context.Context) (*tts.Result, error) {
			ran = true
			return nil, errors.New("should not run on attempt 0")
		}},
	}
	if err := w1.Process(ctx, ep1.ID); err != nil {
		t.Fatalf("attempt 0 skip returned err: %v", err)
	}
	if ran {
		t.Fatal("TaskAttempt=0 reclaimed PROCESSING episode")
	}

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

func TestWorkerFailPreservesReconcilePending(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "pc2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		maxRetries int
	}{
		{name: "terminal attempt", maxRetries: 0},
		{name: "retrying attempt", maxRetries: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := &episode.Episode{
				ID:         "ep_reconcile_" + tc.name[:4],
				Title:      "Reconciled Mid-Flight",
				ScriptText: "Hello world.",
				Status:     episode.StatusPending,
				CreatedAt:  time.Now().UTC(),
			}
			if err := st.Create(ctx, ep); err != nil {
				t.Fatal(err)
			}
			w := &Worker{
				Store:       st,
				Storage:     blob,
				MaxRetries:  tc.maxRetries,
				TaskAttempt: 0,
				Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
					// Simulate Reconcile resetting PROCESSING -> PENDING while worker hangs.
					_, err := st.CompareAndSwapStatus(ctx, ep.ID, episode.StatusProcessing, episode.StatusPending)
					if err != nil {
						t.Errorf("reconcile reset failed: %v", err)
					}
					return nil, errors.New("stale worker timed out")
				}},
			}
			if err := w.Process(ctx, ep.ID); err == nil {
				t.Fatal("expected worker error")
			}
			got, err := st.Get(ctx, ep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != episode.StatusPending || got.ErrorMessage != "" {
				t.Fatalf("worker.fail clobbered Reconcile-reset PENDING row: %+v", got)
			}
		})
	}

	// Stale worker must also not clobber a newer worker's reclaimed PROCESSING run (ClaimedAt fence).
	epReclaimed := &episode.Episode{
		ID:         "ep_reclaimed_fence",
		Title:      "Reclaimed Fence",
		ScriptText: "Hello world.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, epReclaimed); err != nil {
		t.Fatal(err)
	}
	newerClaim := time.Now().UTC().Add(time.Minute)
	wStale := &Worker{
		Store:   st,
		Storage: blob,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, err := st.MutateEpisode(ctx, epReclaimed.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusProcessing
				cur.ClaimedAt = &newerClaim
				return nil
			})
			if err != nil {
				t.Errorf("advance ClaimedAt: %v", err)
			}
			return nil, errors.New("stale worker failed after new worker claimed")
		}},
	}
	if err := wStale.Process(ctx, epReclaimed.ID); err == nil {
		t.Fatal("expected stale worker error")
	}
	gotReclaimed, _ := st.Get(ctx, epReclaimed.ID)
	if gotReclaimed.Status != episode.StatusProcessing || gotReclaimed.ErrorMessage != "" || !gotReclaimed.ClaimedAt.Equal(newerClaim) {
		t.Fatalf("stale worker clobbered newer PROCESSING claim: %+v", gotReclaimed)
	}
}

type hookStorage struct {
	storage.Storage
	putErr    error
	onPut     func(ctx context.Context, key string) error
	putCalled int
}

func (h *hookStorage) Put(ctx context.Context, key string, r io.Reader, size int64, ct string) error {
	h.putCalled++
	if h.putErr != nil {
		return h.putErr
	}
	if err := h.Storage.Put(ctx, key, r, size, ct); err != nil {
		return err
	}
	if h.onPut != nil {
		return h.onPut(ctx, key)
	}
	return nil
}

func TestWorkerRetryReconcilesImmutableAudioMetadata(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "pc3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	beep, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}
	// Create a distinct valid longer MP3 by concatenating two copies of beep.mp3.
	longerMP3 := append(append([]byte(nil), beep...), beep...)

	// Case 1: Attempt 0 already uploaded immutable audio before crashing; Attempt 1 reuses it
	// without re-synthesizing or publishing mismatched size/chapters.
	ep1 := &episode.Episode{
		ID:         "ep_pc3_reuse",
		Title:      "Reuse Surviving Blob",
		ScriptText: "Hello.",
		Chapters:   []episode.Chapter{{StartSeconds: 0, Title: "Original Chapter"}},
		Status:     episode.StatusProcessing,
		CreatedAt:  time.Now().UTC(),
	}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	key1 := episode.AudioObjectKey(ep1.ID, "mp3")
	if err := blob.Put(ctx, key1, bytes.NewReader(beep), int64(len(beep)), "audio/mpeg"); err != nil {
		t.Fatal(err)
	}
	synthCalled := false
	w1 := &Worker{
		Store:       st,
		Storage:     blob,
		TaskAttempt: 1,
		Engine: hookEngine{fn: func(context.Context) (*tts.Result, error) {
			synthCalled = true
			return nil, errors.New("should not synthesize when immutable audio already exists")
		}},
	}
	if err := w1.Process(ctx, ep1.ID); err != nil {
		t.Fatalf("retry Process failed: %v", err)
	}
	if synthCalled {
		t.Fatal("expected retry to reuse surviving immutable blob without re-synthesizing")
	}
	got1, _ := st.Get(ctx, ep1.ID)
	if got1.Status != episode.StatusReady || got1.FileSizeBytes != int64(len(beep)) || got1.DurationSeconds <= 0 {
		t.Fatalf("unexpected reconciled metadata: %+v", got1)
	}
	if len(got1.Chapters) != 1 || got1.Chapters[0].Title != "Original Chapter" {
		t.Fatalf("expected original chapters preserved, got %+v", got1.Chapters)
	}

	// Case 2: Concurrent attempt wins Storage.Put after this worker starts synthesizing;
	// this worker reconciles size/duration to the winning blob and drops its own mismatched chapters.
	ep2 := &episode.Episode{
		ID:         "ep_pc3_race",
		Title:      "Concurrent Put Race",
		ScriptText: "Hello.",
		Chapters:   []episode.Chapter{{StartSeconds: 0, Title: "Pre-existing Chapter"}},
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
			// Another worker writes the winning immutable blob while we are synthesizing.
			if err := blob.Put(ctx, episode.AudioObjectKey(ep2.ID, "mp3"), bytes.NewReader(beep), int64(len(beep)), "audio/mpeg"); err != nil {
				return nil, err
			}
			return &tts.Result{
				Reader:          io.NopCloser(bytes.NewReader(longerMP3)),
				ContentType:     "audio/mpeg",
				Extension:       "mp3",
				DurationSeconds: 99.0,
				Chapters:        []episode.Chapter{{StartSeconds: 50, Title: "Mismatched Retry Chapter"}},
			}, nil
		}},
	}
	if err := w2.Process(ctx, ep2.ID); err != nil {
		t.Fatalf("raced Process failed: %v", err)
	}
	got2, _ := st.Get(ctx, ep2.ID)
	if got2.Status != episode.StatusReady || got2.FileSizeBytes != int64(len(beep)) {
		t.Fatalf("expected FileSizeBytes=%d matching winning blob, got %+v", len(beep), got2)
	}
	if got2.DurationSeconds == 99.0 || got2.DurationSeconds <= 0 {
		t.Fatalf("expected duration reconciled from winning blob, got %v", got2.DurationSeconds)
	}
	if len(got2.Chapters) != 1 || got2.Chapters[0].Title != "Pre-existing Chapter" {
		t.Fatalf("losing attempt overwrote chapters against winning audio: %+v", got2.Chapters)
	}
}

func TestWorkerCancelSkipsUploadAndCleansOrphan(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "pc7.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	localBlob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Cancelled during synthesis -> pre-upload check skips Storage.Put completely.
	ep1 := &episode.Episode{ID: "ep_pc7_pre", Title: "Cancel Pre-Upload", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	hs1 := &hookStorage{Storage: localBlob}
	w1 := &Worker{
		Store:   st,
		Storage: hs1,
		Engine: hookEngine{fn: func(ctx context.Context) (*tts.Result, error) {
			_, _ = st.MutateEpisode(ctx, ep1.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = episode.CancelledErrorPrefix + " cancelled before upload"
				return nil
			})
			return &tts.Result{Reader: io.NopCloser(bytes.NewReader(mp3)), ContentType: "audio/mpeg", Extension: "mp3", DurationSeconds: 1}, nil
		}},
	}
	if err := w1.Process(ctx, ep1.ID); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if hs1.putCalled != 0 {
		t.Fatalf("expected 0 Storage.Put calls when cancelled before upload, got %d", hs1.putCalled)
	}
	if _, err := localBlob.Open(ctx, episode.AudioObjectKey(ep1.ID, "mp3")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected no audio object in storage, got err=%v", err)
	}

	// Case 2: Cancelled DURING Storage.Put -> newly uploaded orphan is deleted.
	ep2 := &episode.Episode{ID: "ep_pc7_mid", Title: "Cancel Mid-Upload", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep2); err != nil {
		t.Fatal(err)
	}
	hs2 := &hookStorage{
		Storage: localBlob,
		onPut: func(ctx context.Context, _ string) error {
			_, err := st.MutateEpisode(ctx, ep2.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusFailed
				cur.ErrorMessage = episode.CancelledErrorPrefix + " cancelled during upload"
				return nil
			})
			return err
		},
	}
	w2 := &Worker{
		Store:   st,
		Storage: hs2,
		Engine:  &tts.MockEngine{MP3: mp3},
	}
	if err := w2.Process(ctx, ep2.ID); err != nil {
		t.Fatalf("Process mid-upload cancel: %v", err)
	}
	if hs2.putCalled != 1 {
		t.Fatalf("expected 1 Put call, got %d", hs2.putCalled)
	}
	if _, err := localBlob.Open(ctx, episode.AudioObjectKey(ep2.ID, "mp3")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected orphaned audio deleted after mid-upload cancel, got err=%v", err)
	}

	// Case 3: Marked READY during Storage.Put -> audio object must NEVER be deleted.
	ep3 := &episode.Episode{ID: "ep_pc7_ready", Title: "Ready Mid-Upload", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep3); err != nil {
		t.Fatal(err)
	}
	hs3 := &hookStorage{
		Storage: localBlob,
		onPut: func(ctx context.Context, key string) error {
			now := time.Now().UTC()
			_, err := st.MutateEpisode(ctx, ep3.ID, func(cur *episode.Episode) error {
				cur.Status = episode.StatusReady
				cur.AudioURI = key
				cur.PublishedAt = &now
				return nil
			})
			return err
		},
	}
	w3 := &Worker{
		Store:   st,
		Storage: hs3,
		Engine:  &tts.MockEngine{MP3: mp3},
	}
	if err := w3.Process(ctx, ep3.ID); err != nil {
		t.Fatalf("Process ready mid-upload: %v", err)
	}
	obj, err := localBlob.Open(ctx, episode.AudioObjectKey(ep3.ID, "mp3"))
	if err != nil {
		t.Fatalf("expected READY audio object preserved, got err=%v", err)
	}
	_ = obj.Close()

	// Case 4: Reconcile resets PROCESSING -> PENDING during Storage.Put -> audio object must
	// NOT be deleted so the next worker can reuse it via PC-3 without racing into a 404.
	ep4 := &episode.Episode{ID: "ep_pc7_pending", Title: "Pending Reset Mid-Upload", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep4); err != nil {
		t.Fatal(err)
	}
	hs4 := &hookStorage{
		Storage: localBlob,
		onPut: func(ctx context.Context, _ string) error {
			_, err := st.CompareAndSwapStatus(ctx, ep4.ID, episode.StatusProcessing, episode.StatusPending)
			return err
		},
	}
	w4 := &Worker{
		Store:   st,
		Storage: hs4,
		Engine:  &tts.MockEngine{MP3: mp3},
	}
	if err := w4.Process(ctx, ep4.ID); err != nil {
		t.Fatalf("Process pending-reset mid-upload: %v", err)
	}
	obj4, err := localBlob.Open(ctx, episode.AudioObjectKey(ep4.ID, "mp3"))
	if err != nil {
		t.Fatalf("expected uploaded audio preserved after Reconcile PENDING reset, got err=%v", err)
	}
	_ = obj4.Close()
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("broken stream") }
func (brokenReader) Close() error             { return nil }

type failingClaimStore struct {
	store.Store
	err error
}

func (f *failingClaimStore) CompareAndSwapStatus(context.Context, string, episode.Status, episode.Status) (*episode.Episode, error) {
	return nil, f.err
}

func TestProcessMarksFailedWhenUploadFails(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "pc19.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	localBlob, err := storage.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mp3, err := os.ReadFile(findBeep(t))
	if err != nil {
		t.Fatal(err)
	}

	// 1a. Storage.Put failure on retrying attempt keeps PROCESSING with retrying + store audio message.
	epRetryPut := &episode.Episode{ID: "ep_pc19_put_retry", Title: "Put Retry", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, epRetryPut); err != nil {
		t.Fatal(err)
	}
	wRetryPut := &Worker{
		Store:       st,
		Storage:     &hookStorage{Storage: localBlob, putErr: errors.New("gcs write transient timeout")},
		Engine:      &tts.MockEngine{MP3: mp3},
		MaxRetries:  1,
		TaskAttempt: 0,
	}
	if err := wRetryPut.Process(ctx, epRetryPut.ID); err == nil {
		t.Fatal("expected error when Storage.Put fails on attempt 0")
	}
	gotRetry, _ := st.Get(ctx, epRetryPut.ID)
	if gotRetry.Status != episode.StatusProcessing ||
		!strings.Contains(gotRetry.ErrorMessage, "retrying") ||
		!strings.Contains(gotRetry.ErrorMessage, "store audio") {
		t.Fatalf("expected PROCESSING with retrying + store audio message, got %+v", gotRetry)
	}

	// 1b. Storage.Put failure on final attempt marks episode FAILED with store audio message (never READY).
	ep1 := &episode.Episode{ID: "ep_pc19_put", Title: "Put Fail", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep1); err != nil {
		t.Fatal(err)
	}
	w1 := &Worker{
		Store:       st,
		Storage:     &hookStorage{Storage: localBlob, putErr: errors.New("gcs write permission denied")},
		Engine:      &tts.MockEngine{MP3: mp3},
		MaxRetries:  1,
		TaskAttempt: 1,
	}
	if err := w1.Process(ctx, ep1.ID); err == nil {
		t.Fatal("expected error when Storage.Put fails")
	}
	got1, _ := st.Get(ctx, ep1.ID)
	if got1.Status != episode.StatusFailed || !strings.Contains(got1.ErrorMessage, "store audio") {
		t.Fatalf("expected FAILED episode with store audio message after Storage.Put error, got %+v", got1)
	}

	// 2. TTS result reader I/O failure marks episode FAILED.
	ep2 := &episode.Episode{ID: "ep_pc19_io", Title: "IO Fail", ScriptText: "Hello.", Status: episode.StatusPending, CreatedAt: time.Now().UTC()}
	if err := st.Create(ctx, ep2); err != nil {
		t.Fatal(err)
	}
	w2 := &Worker{
		Store:   st,
		Storage: localBlob,
		Engine: hookEngine{fn: func(context.Context) (*tts.Result, error) {
			return &tts.Result{Reader: brokenReader{}, ContentType: "audio/mpeg", Extension: "mp3"}, nil
		}},
	}
	if err := w2.Process(ctx, ep2.ID); err == nil {
		t.Fatal("expected error on broken TTS stream")
	}
	got2, _ := st.Get(ctx, ep2.ID)
	if got2.Status != episode.StatusFailed || got2.ErrorMessage == "" {
		t.Fatalf("expected FAILED episode after reader error, got %+v", got2)
	}

	// 3. Non-conflict store error during claim is returned directly.
	claimErr := errors.New("firestore unavailable")
	w3 := &Worker{
		Store:   &failingClaimStore{Store: st, err: claimErr},
		Storage: localBlob,
		Engine:  &tts.MockEngine{MP3: mp3},
	}
	if err := w3.Process(ctx, "ep_any"); !errors.Is(err, claimErr) {
		t.Fatalf("expected claim error %v, got %v", claimErr, err)
	}
}
