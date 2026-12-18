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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/auth"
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

func TestPodcastSubmitKeyRotationAndAuthenticateBearer(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := &App{
		Cfg: &config.Config{
			AgentAPIKey:        "default-agent-key",
			PodcastAuthor:      "Podcaster",
			PodcastDescription: "Default desc",
		},
		Store: st,
		Jobs:  &spyDispatcher{},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	p, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:    "alice",
		Title: "Alice Show",
	})
	if err != nil {
		t.Fatalf("CreatePodcast: %v", err)
	}
	if p.SubmitKey == "" || p.Password == "" || p.Token == "" {
		t.Fatalf("expected non-empty credentials, got %+v", p)
	}
	origPass := p.Password
	origTok := p.Token
	origSubmitKey := p.SubmitKey

	// When AdminAPIKey is unset, AgentAPIKey acts as RoleAdmin.
	pr, ok, err := a.AuthenticateBearer(ctx, "default-agent-key")
	if err != nil || !ok || pr.Role != auth.RoleAdmin {
		t.Fatalf("expected RoleAdmin when AdminAPIKey is unset, got %+v ok=%v err=%v", pr, ok, err)
	}

	// When AdminAPIKey is set, AdminAPIKey -> RoleAdmin and AgentAPIKey -> RoleDefaultSubmitter.
	a.Cfg.AdminAPIKey = "super-admin-key"
	pr, ok, err = a.AuthenticateBearer(ctx, "super-admin-key")
	if err != nil || !ok || pr.Role != auth.RoleAdmin {
		t.Fatalf("expected RoleAdmin for AdminAPIKey, got %+v ok=%v err=%v", pr, ok, err)
	}
	pr, ok, err = a.AuthenticateBearer(ctx, "default-agent-key")
	if err != nil || !ok || pr.Role != auth.RoleDefaultSubmitter {
		t.Fatalf("expected RoleDefaultSubmitter for AgentAPIKey, got %+v ok=%v err=%v", pr, ok, err)
	}

	// Per-user submit key -> RolePodcastSubmitter for "alice".
	pr, ok, err = a.AuthenticateBearer(ctx, origSubmitKey)
	if err != nil || !ok || pr.Role != auth.RolePodcastSubmitter || pr.PodcastID != "alice" {
		t.Fatalf("expected RolePodcastSubmitter(alice), got %+v ok=%v err=%v", pr, ok, err)
	}

	// Invalid or empty token -> false.
	if _, ok, err := a.AuthenticateBearer(ctx, "bad-token"); err != nil || ok {
		t.Fatalf("expected false for bad token, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := a.AuthenticateBearer(ctx, ""); err != nil || ok {
		t.Fatalf("expected false for empty token, got ok=%v err=%v", ok, err)
	}

	// Default RotatePodcastCredentials rotates listener Password & Token, keeping SubmitKey.
	rotated1, err := a.RotatePodcastCredentials(ctx, "alice", podcast.RotateOptions{})
	if err != nil {
		t.Fatalf("RotatePodcastCredentials default: %v", err)
	}
	if rotated1.Password == origPass || rotated1.Token == origTok {
		t.Fatalf("expected rotated listener credentials, got %+v", rotated1)
	}
	if rotated1.SubmitKey != origSubmitKey {
		t.Fatalf("expected SubmitKey unchanged, got %q != %q", rotated1.SubmitKey, origSubmitKey)
	}

	// Custom Password & Token + RotateSubmitKey.
	rotated2, err := a.RotatePodcastCredentials(ctx, "alice", podcast.RotateOptions{
		RotateSubmitKey: true,
		Password:        "custom-pass",
		Token:           "custom-token",
	})
	if err != nil {
		t.Fatalf("RotatePodcastCredentials custom+submit: %v", err)
	}
	if rotated2.Password != "custom-pass" || rotated2.Token != "custom-token" {
		t.Fatalf("expected custom password/token, got %+v", rotated2)
	}
	if rotated2.SubmitKey == origSubmitKey || rotated2.SubmitKey == "" {
		t.Fatalf("expected rotated SubmitKey, got %q", rotated2.SubmitKey)
	}

	// Old submit key is rejected, new submit key is accepted
	if _, ok, err := a.AuthenticateBearer(ctx, origSubmitKey); err != nil || ok {
		t.Fatalf("expected old submit key rejected, got ok=%v err=%v", ok, err)
	}
	pr, ok, err = a.AuthenticateBearer(ctx, rotated2.SubmitKey)
	if err != nil || !ok || pr.Role != auth.RolePodcastSubmitter || pr.PodcastID != "alice" {
		t.Fatalf("expected new submit key accepted, got %+v ok=%v err=%v", pr, ok, err)
	}

	// Validation error on empty id and ErrNotFound on unknown podcast
	if _, err := a.RotatePodcastCredentials(ctx, "  ", podcast.RotateOptions{}); err == nil {
		t.Fatal("expected error for empty podcast_id")
	}
	if _, err := a.RotatePodcastCredentials(ctx, "unknown", podcast.RotateOptions{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected store.ErrNotFound for unknown podcast, got %v", err)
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

func TestRotatePasswordInvalidatesOldPasswordToken(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "rotate_alias.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := &App{
		Cfg:   &config.Config{PodcastAuthor: "Podcaster", PodcastDescription: "Desc"},
		Store: st,
		Jobs:  &spyDispatcher{},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// New show with custom password and omitted token must generate an independent token.
	show, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "alice",
		Title:    "Alice",
		Password: "initial-password-1",
	})
	if err != nil {
		t.Fatalf("CreatePodcast: %v", err)
	}
	if show.Token == "" || show.Token == show.Password {
		t.Fatalf("token must not alias password on create: pass=%q tok=%q", show.Password, show.Token)
	}

	// Legacy show whose stored token == password: password-only rotate must also rotate token.
	legacy := &podcast.Podcast{
		ID:        "legacy",
		Title:     "Legacy",
		Username:  "legacy",
		Password:  "legacy-pass-123",
		Token:     "legacy-pass-123",
		SubmitKey: "sk_legacy_123",
		CreatedAt: time.Now().UTC(),
	}
	if err := st.CreatePodcast(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	rotated, err := a.RotatePodcastCredentials(ctx, "legacy", podcast.RotateOptions{
		Password: "new-password-456",
	})
	if err != nil {
		t.Fatalf("RotatePodcastCredentials: %v", err)
	}
	if rotated.Password != "new-password-456" {
		t.Fatalf("password=%q, want new-password-456", rotated.Password)
	}
	if rotated.Token == "legacy-pass-123" || rotated.Token == "" {
		t.Fatalf("legacy aliased token was not invalidated on password rotation: tok=%q", rotated.Token)
	}
}

type hookPutStorage struct {
	storage.Storage
	onPut func(key string)
}

func (s *hookPutStorage) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if err := s.Storage.Put(ctx, key, r, size, contentType); err != nil {
		return err
	}
	if s.onPut != nil {
		s.onPut(key)
	}
	return nil
}

func TestPodcastPatchKeepsConcurrentRotation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dir, "concurrent_patch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	localBlob, err := storage.OpenLocal(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}

	var rotated *podcast.Podcast
	var rotErr error
	hooked := &hookPutStorage{Storage: localBlob}
	a := &App{
		Cfg:     &config.Config{PublicBaseURL: "http://podcast.example.com"},
		Store:   st,
		Storage: hooked,
		Jobs:    &spyDispatcher{},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	orig, err := a.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice v1"})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an overlapping RotatePodcastCredentials occurring while UpdatePodcast uploads cover bytes.
	hooked.onPut = func(string) {
		yes := true
		rotated, rotErr = a.RotatePodcastCredentials(ctx, "alice", podcast.RotateOptions{
			RotateListener:  &yes,
			RotateSubmitKey: true,
		})
	}

	_, uri := makeTestPNG(t, color.RGBA{R: 10, G: 20, B: 240, A: 255})
	newTitle := "Alice v2"
	patched, err := a.UpdatePodcast(ctx, "alice", podcast.UpdateInput{
		Title:    &newTitle,
		ImageURL: &uri,
	})
	if err != nil {
		t.Fatalf("UpdatePodcast: %v", err)
	}
	if rotErr != nil {
		t.Fatalf("concurrent RotatePodcastCredentials: %v", rotErr)
	}

	got, err := st.GetPodcast(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Alice v2" || patched.ImageURL != "http://podcast.example.com/p/alice/cover.png" {
		t.Fatalf("PATCH metadata lost: %+v", got)
	}
	if got.Password != rotated.Password || got.Token != rotated.Token || got.SubmitKey != rotated.SubmitKey {
		t.Fatalf("PATCH reverted concurrent rotation: got=(%q,%q,%q) want=(%q,%q,%q) orig=(%q,%q,%q)",
			got.Password, got.Token, got.SubmitKey,
			rotated.Password, rotated.Token, rotated.SubmitKey,
			orig.Password, orig.Token, orig.SubmitKey)
	}
}

type spySubmitKeyStore struct {
	store.Store
	lookupCalls int
}

func (s *spySubmitKeyStore) GetPodcastBySubmitKey(ctx context.Context, submitKey string) (*podcast.Podcast, error) {
	s.lookupCalls++
	return s.Store.GetPodcastBySubmitKey(ctx, submitKey)
}

func TestAuthenticateBearerSkipsStoreOnMalformedTokens(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "spy_auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	spy := &spySubmitKeyStore{Store: st}
	a := &App{
		Cfg: &config.Config{
			AdminAPIKey: "admin-key",
			AgentAPIKey: "default-key",
		},
		Store: spy,
		Jobs:  &spyDispatcher{},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	show, err := a.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice"})
	if err != nil {
		t.Fatal(err)
	}

	for _, tok := range []string{"", "bad-token", "NOT-32-HEX-CHARS", strings.Repeat("A", 32)} {
		if _, ok, err := a.AuthenticateBearer(ctx, tok); err != nil || ok {
			t.Fatalf("token %q: expected unauthenticated, got ok=%v err=%v", tok, ok, err)
		}
	}
	if spy.lookupCalls != 0 {
		t.Fatalf("malformed bearer tokens hit store %d times, want 0", spy.lookupCalls)
	}

	// Well-formed 32-hex unknown key queries once and fails.
	if _, ok, err := a.AuthenticateBearer(ctx, strings.Repeat("0", 32)); err != nil || ok {
		t.Fatalf("unknown 32-hex key: got ok=%v err=%v", ok, err)
	}
	if spy.lookupCalls != 1 {
		t.Fatalf("expected 1 store lookup for well-formed unknown key, got %d", spy.lookupCalls)
	}

	// Real submit key authenticates as RolePodcastSubmitter.
	pr, ok, err := a.AuthenticateBearer(ctx, show.SubmitKey)
	if err != nil || !ok || pr.Role != auth.RolePodcastSubmitter || pr.PodcastID != "alice" {
		t.Fatalf("real submit key failed: pr=%+v ok=%v err=%v", pr, ok, err)
	}
	if spy.lookupCalls != 2 {
		t.Fatalf("expected 2 total store lookups, got %d", spy.lookupCalls)
	}
}

func TestDuplicateCreatePodcastPreservesExistingCover(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dir, "dup_cover.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blob, err := storage.OpenLocal(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}

	a := &App{
		Cfg:     &config.Config{PublicBaseURL: "http://podcast.example.com"},
		Store:   st,
		Storage: blob,
		Jobs:    &spyDispatcher{},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	origPNG, origURI := makeTestPNG(t, color.RGBA{R: 200, A: 255})
	_, attackerURI := makeTestPNG(t, color.RGBA{B: 200, A: 255})

	if _, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "alice",
		Title:    "Alice Original",
		ImageURL: origURI,
	}); err != nil {
		t.Fatalf("initial CreatePodcast: %v", err)
	}

	if _, err := a.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "alice",
		Title:    "Alice Duplicate",
		ImageURL: attackerURI,
	}); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("duplicate CreatePodcast: got %v, want store.ErrAlreadyExists", err)
	}

	rc, err := blob.Open(ctx, cover.PodcastCoverKey("alice"))
	if err != nil {
		t.Fatalf("Open existing cover: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, origPNG) {
		t.Fatal("duplicate CreatePodcast overwrote existing podcast cover bytes")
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

func TestRotatePodcastRejectsExplicitNoOp(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "rot_noop.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := &App{
		Cfg:   &config.Config{},
		Store: st,
		Jobs:  &spyDispatcher{},
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	orig, err := a.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice"})
	if err != nil {
		t.Fatal(err)
	}

	no := false
	_, err = a.RotatePodcastCredentials(ctx, "alice", podcast.RotateOptions{RotateListener: &no})
	var ve *episode.ValidationError
	if !errors.As(err, &ve) || ve.Field != "rotate_listener" {
		t.Fatalf("expected rotate_listener ValidationError on explicit false, got %v", err)
	}
	afterNoOp, _ := st.GetPodcast(ctx, "alice")
	if afterNoOp.Password != orig.Password || afterNoOp.Token != orig.Token || afterNoOp.SubmitKey != orig.SubmitKey {
		t.Fatal("explicit rotate_listener=false mutated stored credentials")
	}

	// Explicit rotate_listener=false paired with rotate_submit_key=true rotates only submit_key.
	onlySubmit, err := a.RotatePodcastCredentials(ctx, "alice", podcast.RotateOptions{
		RotateListener:  &no,
		RotateSubmitKey: true,
	})
	if err != nil {
		t.Fatalf("rotate_submit_key with rotate_listener=false failed: %v", err)
	}
	if onlySubmit.Password != orig.Password || onlySubmit.Token != orig.Token {
		t.Fatal("rotate_listener=false unexpectedly rotated listener credentials")
	}
	if onlySubmit.SubmitKey == orig.SubmitKey {
		t.Fatal("expected submit_key to rotate")
	}
}
