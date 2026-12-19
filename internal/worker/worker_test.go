package worker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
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

	// Re-processing a READY episode is a no-op: Synthesize must not be invoked
	// and published metadata/bytes must remain untouched.
	var reprocessCalls atomic.Int32
	origPub := *got.PublishedAt
	w.Engine = &countingEngine{inner: w.Engine, calls: &reprocessCalls}
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	if reprocessCalls.Load() != 0 {
		t.Fatalf("re-processing READY episode invoked Synthesize %d times, want 0", reprocessCalls.Load())
	}
	after, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != episode.StatusReady || after.PublishedAt == nil || !after.PublishedAt.Equal(origPub) || after.FileSizeBytes != got.FileSizeBytes {
		t.Fatalf("re-processing READY episode mutated state: before=%+v after=%+v", got, after)
	}
}

type countingEngine struct {
	inner tts.Engine
	calls *atomic.Int32
}

func (c *countingEngine) Synthesize(ctx context.Context, text, voice string) (*tts.Result, error) {
	c.calls.Add(1)
	return c.inner.Synthesize(ctx, text, voice)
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

	var synthCalls atomic.Int32
	w := &Worker{
		Store:        st,
		Storage:      blob,
		Engine:       &countingEngine{inner: &tts.MockEngine{MP3: mp3}, calls: &synthCalls},
		FFmpegBin:    "ffmpeg",
		DefaultVoice: "en_US-lessac-medium",
	}

	// With TaskAttempt=0, worker skips synthesis to avoid collision even if CLOUD_RUN_TASK_ATTEMPT is set in env.
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "1")
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	if synthCalls.Load() != 0 {
		t.Fatalf("TaskAttempt=0 must ignore env and skip synthesis, got %d Synthesize calls", synthCalls.Load())
	}
	got, _ := st.Get(ctx, ep.ID)
	if got.Status != episode.StatusProcessing {
		t.Fatalf("expected status to remain PROCESSING with TaskAttempt=0, got %s", got.Status)
	}

	// With TaskAttempt=1 injected by caller, worker reclaims, synthesizes once, and finishes.
	w.TaskAttempt = 1
	if err := w.Process(ctx, ep.ID); err != nil {
		t.Fatalf("expected reclaim to succeed, got: %v", err)
	}
	if synthCalls.Load() != 1 {
		t.Fatalf("expected 1 Synthesize call on TaskAttempt=1 reclaim, got %d", synthCalls.Load())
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
