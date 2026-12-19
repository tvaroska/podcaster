package app

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
)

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
