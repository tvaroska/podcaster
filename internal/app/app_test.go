package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

type spyDispatcher struct {
	mu       sync.Mutex
	enqueued []string
	err      error
}

func (d *spyDispatcher) Enqueue(_ context.Context, episodeID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return d.err
	}
	d.enqueued = append(d.enqueued, episodeID)
	return nil
}
func TestCreateEpisodeEnqueueFailureAndValidation(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "create.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	disp := &spyDispatcher{err: errors.New("cloud run quota exceeded")}
	a := &App{
		Cfg: &config.Config{
			DefaultVoice:     config.DefaultVoice,
			MinContentLength: 5,
			MaxContentLength: 1000,
			MaxTitleLength:   100,
		},
		Store: st,
		Jobs:  disp,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// Validation error on unknown podcast_id.
	_, err = a.CreateEpisode(ctx, episode.CreateInput{
		Title:     "Test",
		Content:   "Valid content string.",
		PodcastID: "nonexistent",
	})
	var verr *episode.ValidationError
	if !errors.As(err, &verr) || verr.Field != "podcast_id" {
		t.Fatalf("expected podcast_id ValidationError, got %v", err)
	}

	// Enqueue failure keeps episode in PENDING with ErrorMessage so Reconcile can recover it later.
	_, err = a.CreateEpisode(ctx, episode.CreateInput{
		Title:   "Enqueue Failure Test",
		Content: "Valid content string for synthesis.",
	})
	if err == nil || !strings.Contains(err.Error(), "enqueue job") {
		t.Fatalf("expected enqueue job error, got %v", err)
	}

	list, err := st.List(ctx, episode.ListFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 persisted episode, got %d", len(list))
	}
	if list[0].Status != episode.StatusPending {
		t.Fatalf("expected episode status to remain PENDING for reconciliation, got %s", list[0].Status)
	}
	if !strings.Contains(list[0].ErrorMessage, "failed to enqueue synthesis job: cloud run quota exceeded") {
		t.Fatalf("unexpected ErrorMessage: %q", list[0].ErrorMessage)
	}
}
func TestUpdatePodcastAndEpisode(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "update.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := &App{
		Cfg: &config.Config{
			DefaultVoice:       config.DefaultVoice,
			MinContentLength:   5,
			MaxContentLength:   1000,
			MaxTitleLength:     100,
			PodcastAuthor:      "Podcaster",
			PodcastDescription: "Default desc",
		},
		Store: st,
		Jobs:  &spyDispatcher{},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	strPtr := func(s string) *string { return &s }

	p, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "tech-weekly",
		Title:    "Tech Weekly",
		ImageURL: "https://example.com/initial.png",
	})
	if err != nil {
		t.Fatalf("CreatePodcast: %v", err)
	}
	if p.ImageURL != "https://example.com/initial.png" {
		t.Fatalf("expected ImageURL on CreatePodcast, got %q", p.ImageURL)
	}

	updatedPod, err := a.UpdatePodcast(ctx, "tech-weekly", podcast.UpdateInput{
		Title:       strPtr("Tech Weekly 2.0"),
		Description: strPtr("Updated show description"),
		Author:      strPtr("AI Host"),
		ImageURL:    strPtr("https://example.com/v2.png"),
	})
	if err != nil {
		t.Fatalf("UpdatePodcast: %v", err)
	}
	if updatedPod.Title != "Tech Weekly 2.0" || updatedPod.Description != "Updated show description" ||
		updatedPod.Author != "AI Host" || updatedPod.ImageURL != "https://example.com/v2.png" {
		t.Fatalf("unexpected updated podcast: %+v", updatedPod)
	}

	if _, err := a.UpdatePodcast(ctx, " ", podcast.UpdateInput{}); err == nil {
		t.Fatal("expected ValidationError for empty podcast_id")
	}
	if _, err := a.UpdatePodcast(ctx, "missing", podcast.UpdateInput{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing podcast, got %v", err)
	}

	ep, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:       "Episode 1",
		Description: "Initial notes",
		Content:     "Hello world from episode one.",
		PodcastID:   "tech-weekly",
		ImageURL:    "https://example.com/ep1.png",
		Chapters:    []episode.Chapter{{StartSeconds: 0, Title: "Intro"}},
	})
	if err != nil {
		t.Fatalf("CreateEpisode: %v", err)
	}
	if ep.Description != "Initial notes" || ep.ImageURL != "https://example.com/ep1.png" || len(ep.Chapters) != 1 {
		t.Fatalf("unexpected created episode metadata: %+v", ep)
	}

	newChaps := []episode.Chapter{
		{StartSeconds: 0, Title: "Intro"},
		{StartSeconds: 30, Title: "Part 2", URL: "https://example.com/p2"},
	}
	updatedEp, err := a.UpdateEpisode(ctx, ep.ID, episode.UpdateInput{
		Title:       strPtr("Episode 1 Remastered"),
		Description: strPtr("Extended show notes"),
		Category:    strPtr("engineering"),
		ImageURL:    strPtr("https://example.com/ep1-new.png"),
		Chapters:    &newChaps,
	})
	if err != nil {
		t.Fatalf("UpdateEpisode: %v", err)
	}
	if updatedEp.Title != "Episode 1 Remastered" || updatedEp.Description != "Extended show notes" ||
		updatedEp.Category != "engineering" || updatedEp.ImageURL != "https://example.com/ep1-new.png" ||
		len(updatedEp.Chapters) != 2 {
		t.Fatalf("unexpected updated episode: %+v", updatedEp)
	}

	if _, err := a.UpdateEpisode(ctx, " ", episode.UpdateInput{}); err == nil {
		t.Fatal("expected ValidationError for empty episode_id")
	}
	if _, err := a.UpdateEpisode(ctx, "ep_missing", episode.UpdateInput{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing episode, got %v", err)
	}
}
func makeTestPNG(t *testing.T, c color.RGBA) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	return raw, "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
}
func TestInlineCoverPersistenceAndRewrite(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dir, "inline.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}

	a := &App{
		Cfg: &config.Config{
			PublicBaseURL:      "http://podcast.example.com",
			DefaultVoice:       config.DefaultVoice,
			MinContentLength:   5,
			MaxContentLength:   1000,
			MaxTitleLength:     100,
			PodcastAuthor:      "Podcaster",
			PodcastDescription: "Default desc",
		},
		Store:   st,
		Storage: blob,
		Jobs:    &spyDispatcher{},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	png1, uri1 := makeTestPNG(t, color.RGBA{R: 255, A: 255})
	png2, uri2 := makeTestPNG(t, color.RGBA{G: 255, A: 255})

	// CreatePodcast with inline data URI stores bytes at covers/podcasts/alice and rewrites ImageURL.
	p, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "alice",
		Title:    "Alice Show",
		ImageURL: uri1,
	})
	if err != nil {
		t.Fatalf("CreatePodcast inline image: %v", err)
	}
	if p.ImageURL != "http://podcast.example.com/p/alice/cover.png" {
		t.Fatalf("expected rewritten podcast ImageURL, got %q", p.ImageURL)
	}
	rc, err := blob.Open(ctx, cover.PodcastCoverKey("alice"))
	if err != nil {
		t.Fatalf("Open stored podcast cover: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotBytes, png1) {
		t.Fatalf("stored podcast cover bytes mismatch")
	}

	// UpdatePodcast with new inline data URI overwrites stored bytes.
	p2, err := a.UpdatePodcast(ctx, "alice", podcast.UpdateInput{ImageURL: &uri2})
	if err != nil {
		t.Fatalf("UpdatePodcast inline image: %v", err)
	}
	if p2.ImageURL != "http://podcast.example.com/p/alice/cover.png" {
		t.Fatalf("expected rewritten podcast ImageURL on update, got %q", p2.ImageURL)
	}
	rc2, err := blob.Open(ctx, cover.PodcastCoverKey("alice"))
	if err != nil {
		t.Fatalf("Open updated podcast cover: %v", err)
	}
	gotBytes2, _ := io.ReadAll(rc2)
	_ = rc2.Close()
	if !bytes.Equal(gotBytes2, png2) {
		t.Fatalf("updated podcast cover bytes mismatch")
	}

	// CreateEpisode and UpdateEpisode with inline data URI.
	ep, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:     "Ep 1",
		Content:   "Good morning Alice, here is your update.",
		PodcastID: "alice",
		ImageURL:  uri1,
	})
	if err != nil {
		t.Fatalf("CreateEpisode inline image: %v", err)
	}
	wantEpCover := "http://podcast.example.com/p/alice/episodes/" + ep.ID + "/cover.png"
	if ep.ImageURL != wantEpCover {
		t.Fatalf("got %q, want %q", ep.ImageURL, wantEpCover)
	}
	epRC, err := blob.Open(ctx, cover.EpisodeCoverKey(ep.ID))
	if err != nil {
		t.Fatalf("Open stored episode cover: %v", err)
	}
	gotEpBytes, _ := io.ReadAll(epRC)
	_ = epRC.Close()
	if !bytes.Equal(gotEpBytes, png1) {
		t.Fatalf("stored episode cover bytes mismatch")
	}

	epUpdated, err := a.UpdateEpisode(ctx, ep.ID, episode.UpdateInput{ImageURL: &uri2})
	if err != nil {
		t.Fatalf("UpdateEpisode inline image: %v", err)
	}
	if epUpdated.ImageURL != wantEpCover {
		t.Fatalf("got %q, want %q", epUpdated.ImageURL, wantEpCover)
	}
	epRC2, err := blob.Open(ctx, cover.EpisodeCoverKey(ep.ID))
	if err != nil {
		t.Fatalf("Open updated episode cover: %v", err)
	}
	gotEpBytes2, _ := io.ReadAll(epRC2)
	_ = epRC2.Close()
	if !bytes.Equal(gotEpBytes2, png2) {
		t.Fatalf("updated episode cover bytes mismatch")
	}

	// Re-PATCHing with the same hosted cover URL preserves stored bytes.
	samePodURL := p2.ImageURL
	if _, err := a.UpdatePodcast(ctx, "alice", podcast.UpdateInput{ImageURL: &samePodURL}); err != nil {
		t.Fatalf("UpdatePodcast same hosted URL: %v", err)
	}
	if rc, err := blob.Open(ctx, cover.PodcastCoverKey("alice")); err != nil {
		t.Fatalf("expected podcast cover preserved on same hosted URL: %v", err)
	} else {
		_ = rc.Close()
	}

	// Clearing podcast image_url deletes the stored inline cover blob.
	empty := ""
	clearedPod, err := a.UpdatePodcast(ctx, "alice", podcast.UpdateInput{ImageURL: &empty})
	if err != nil {
		t.Fatalf("UpdatePodcast clear image_url: %v", err)
	}
	if clearedPod.ImageURL != "" {
		t.Fatalf("expected cleared podcast image_url, got %q", clearedPod.ImageURL)
	}
	if _, err := blob.Open(ctx, cover.PodcastCoverKey("alice")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected podcast cover deleted after clearing image_url, got err=%v", err)
	}

	// Replacing episode image_url with an external URL deletes the stored inline cover blob.
	extURL := "https://example.com/external-ep.png"
	replacedEp, err := a.UpdateEpisode(ctx, ep.ID, episode.UpdateInput{ImageURL: &extURL})
	if err != nil {
		t.Fatalf("UpdateEpisode external image_url: %v", err)
	}
	if replacedEp.ImageURL != extURL {
		t.Fatalf("expected external image_url %q, got %q", extURL, replacedEp.ImageURL)
	}
	if _, err := blob.Open(ctx, cover.EpisodeCoverKey(ep.ID)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected episode cover deleted after switching to external URL, got err=%v", err)
	}
}
func TestOpenEnginePhoneticsOverlayAndCancelEpisode(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "phonetics.json")
	if err := os.WriteFile(validPath, []byte(`{"MyBrand": "My Brand", "AcmeAI": "Acme A I"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	eng, err := openEngine(&config.Config{
		TTSEngine:        config.EngineKokoro,
		KokoroModelDir:   "/opt/kokoro",
		TTSPhoneticsFile: validPath,
	})
	if err != nil {
		t.Fatalf("openEngine valid overlay: %v", err)
	}
	keng, ok := eng.(*tts.KokoroEngine)
	if !ok || len(keng.Phonetics) != 2 {
		t.Fatalf("expected KokoroEngine with 2 phonetics entries, got %#v", eng)
	}

	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openEngine(&config.Config{
		TTSEngine:        config.EngineMock,
		TTSPhoneticsFile: badPath,
	}); err == nil {
		t.Fatal("expected openEngine to fail fast on invalid TTS_PHONETICS_FILE")
	}

	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(dir, "cancel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := &App{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	now := time.Now().UTC()
	for _, ep := range []*episode.Episode{
		{ID: "ep_pend", Title: "P", ScriptText: "Hello", Status: episode.StatusPending, CreatedAt: now},
		{ID: "ep_proc", Title: "R", ScriptText: "Hello", Status: episode.StatusProcessing, CreatedAt: now},
		{ID: "ep_done", Title: "D", ScriptText: "Hello", Status: episode.StatusReady, CreatedAt: now},
	} {
		if err := st.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	c1, err := a.CancelEpisode(ctx, "ep_pend", "stale draft")
	if err != nil || c1.Status != episode.StatusFailed || !episode.IsCancelledMessage(c1.ErrorMessage) {
		t.Fatalf("cancel pending failed: ep=%+v err=%v", c1, err)
	}
	// Repeat cancel is idempotent.
	c1Again, err := a.CancelEpisode(ctx, "ep_pend", "ignored")
	if err != nil || c1Again.ErrorMessage != c1.ErrorMessage {
		t.Fatalf("idempotent cancel failed: ep=%+v err=%v", c1Again, err)
	}

	c2, err := a.CancelEpisode(ctx, "ep_proc", "")
	if err != nil || c2.Status != episode.StatusFailed || !episode.IsCancelledMessage(c2.ErrorMessage) {
		t.Fatalf("cancel processing failed: ep=%+v err=%v", c2, err)
	}

	if _, err := a.CancelEpisode(ctx, "ep_done", "too late"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict cancelling READY episode, got %v", err)
	}
	if _, err := a.CancelEpisode(ctx, "ep_missing", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound cancelling missing episode, got %v", err)
	}
	longReason := strings.Repeat("x", episode.DefaultMaxCancelReasonLength+1)
	if _, err := a.CancelEpisode(ctx, "ep_pend", longReason); err == nil {
		t.Fatal("expected ValidationError for oversized cancel reason")
	} else {
		var ve *episode.ValidationError
		if !errors.As(err, &ve) || ve.Field != "reason" {
			t.Fatalf("expected reason ValidationError, got %v", err)
		}
	}
}
func TestCreateEpisodeEnqueueFailureReturnsEpisode(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "deferred.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	disp := &spyDispatcher{err: errors.New("cloud run unavailable")}
	a := &App{
		Cfg: &config.Config{
			JobBackend:       config.BackendCloudRun,
			WorkerTimeout:    30 * time.Minute,
			DefaultVoice:     config.DefaultVoice,
			MinContentLength: 5,
			MaxContentLength: 1000,
			MaxTitleLength:   100,
		},
		Store: st,
		Jobs:  disp,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	ep, err := a.CreateEpisode(ctx, episode.CreateInput{
		Title:   "Deferred Episode",
		Content: "Good morning. This episode failed immediate dispatch.",
	})
	var de *DeferredEnqueueError
	if !errors.As(err, &de) {
		t.Fatalf("expected DeferredEnqueueError, got %T: %v", err, err)
	}
	if ep == nil || ep.ID == "" || de.EpisodeID != ep.ID {
		t.Fatalf("expected persisted episode with matching ID, got ep=%+v de=%+v", ep, de)
	}
	if ep.Status != episode.StatusPending {
		t.Fatalf("expected PENDING status, got %s", ep.Status)
	}

	// Reconcile immediately re-enqueues deferred PENDING rows and clears ErrorMessage.
	disp.err = nil
	if err := a.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(disp.enqueued) != 1 || disp.enqueued[0] != ep.ID {
		t.Fatalf("expected deferred episode re-enqueued, got %v", disp.enqueued)
	}
	reloaded, err := st.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ErrorMessage != "" {
		t.Fatalf("expected deferred enqueue ErrorMessage cleared, got %q", reloaded.ErrorMessage)
	}
}
