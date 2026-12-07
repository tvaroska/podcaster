package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
)

func TestSQLiteCRUD(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC().Truncate(time.Millisecond)
	ep := &episode.Episode{
		ID:          "ep_abc",
		Title:       "Hello",
		Description: "Initial episode description",
		ScriptText:  "Hello world from the briefing.",
		ImageURL:    "https://example.com/ep1.png",
		Chapters: []episode.Chapter{
			{StartSeconds: 0, Title: "Intro", URL: "https://example.com/intro"},
			{StartSeconds: 12.5, Title: "Main Topic", ImageURL: "https://example.com/topic.png"},
		},
		Status:    episode.StatusPending,
		CreatedAt: now,
	}
	if err := s.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	got, err := s.Get(ctx, ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != ep.Title || got.Status != episode.StatusPending ||
		got.Description != ep.Description || got.ImageURL != ep.ImageURL || len(got.Chapters) != 2 ||
		got.Chapters[0].Title != "Intro" || got.Chapters[1].StartSeconds != 12.5 {
		t.Fatalf("got %+v", got)
	}

	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}

	swapped, err := s.CompareAndSwapStatus(ctx, ep.ID, episode.StatusPending, episode.StatusProcessing)
	if err != nil {
		t.Fatal(err)
	}
	if swapped.Status != episode.StatusProcessing {
		t.Fatalf("status %s", swapped.Status)
	}
	if _, err := s.CompareAndSwapStatus(ctx, ep.ID, episode.StatusPending, episode.StatusReady); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}

	pub := now.Add(time.Minute)
	swapped.Status = episode.StatusReady
	swapped.AudioURI = "audio/ep_abc.mp3"
	swapped.Description = "Updated episode description"
	swapped.ImageURL = "https://example.com/ep1-updated.png"
	swapped.Chapters = []episode.Chapter{{StartSeconds: 0, Title: "Single Chapter"}}
	swapped.PublishedAt = &pub
	if err := s.Update(ctx, swapped); err != nil {
		t.Fatal(err)
	}

	list, err := s.List(ctx, episode.ListFilter{Status: episode.StatusReady, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].AudioURI == "" || list[0].PublishedAt == nil ||
		list[0].Description != "Updated episode description" ||
		list[0].ImageURL != "https://example.com/ep1-updated.png" ||
		len(list[0].Chapters) != 1 || list[0].Chapters[0].Title != "Single Chapter" {
		t.Fatalf("list: %+v", list)
	}

	if err := s.Delete(ctx, ep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, ep.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found after delete, got %v", err)
	}
}

func TestSQLitePodcastIsolation(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC()
	alice := &podcast.Podcast{
		ID: "alice", Title: "Alice", ImageURL: "https://example.com/alice.png",
		Username: "alice", Password: "a", Token: "ta", SubmitKey: "sk_alice_123", CreatedAt: now,
	}
	if err := s.CreatePodcast(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePodcast(ctx, alice); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("dup: %v", err)
	}
	got, err := s.GetPodcast(ctx, "alice")
	if err != nil || got.Title != "Alice" || got.SubmitKey != "sk_alice_123" || got.ImageURL != "https://example.com/alice.png" {
		t.Fatalf("get %+v %v", got, err)
	}

	byKey, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_123")
	if err != nil || byKey.ID != "alice" || byKey.ImageURL != "https://example.com/alice.png" {
		t.Fatalf("GetPodcastBySubmitKey: %+v %v", byKey, err)
	}
	if _, err := s.GetPodcastBySubmitKey(ctx, "wrong_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong key, got %v", err)
	}
	if _, err := s.GetPodcastBySubmitKey(ctx, "   "); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty key, got %v", err)
	}

	alice.Password = "new_pw"
	alice.Token = "new_tok"
	alice.SubmitKey = "sk_alice_456"
	alice.ImageURL = "https://example.com/alice-v2.png"
	if err := s.UpdatePodcast(ctx, alice); err != nil {
		t.Fatalf("UpdatePodcast: %v", err)
	}
	updated, err := s.GetPodcast(ctx, "alice")
	if err != nil || updated.Password != "new_pw" || updated.Token != "new_tok" || updated.SubmitKey != "sk_alice_456" || updated.ImageURL != "https://example.com/alice-v2.png" {
		t.Fatalf("updated podcast mismatch: %+v %v", updated, err)
	}
	if _, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_123"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected old submit key to return ErrNotFound, got %v", err)
	}
	if byNewKey, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_456"); err != nil || byNewKey.ID != "alice" {
		t.Fatalf("expected new submit key to match alice, got %+v %v", byNewKey, err)
	}
	if err := s.UpdatePodcast(ctx, &podcast.Podcast{ID: "missing", Title: "Missing"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing podcast, got %v", err)
	}

	a := &episode.Episode{ID: "ep_a", PodcastID: "alice", Title: "A", ScriptText: "hello", Status: episode.StatusReady, CreatedAt: now}
	b := &episode.Episode{ID: "ep_b", PodcastID: "bob", Title: "B", ScriptText: "hello", Status: episode.StatusReady, CreatedAt: now}
	def := &episode.Episode{ID: "ep_d", Title: "D", ScriptText: "hello", Status: episode.StatusReady, CreatedAt: now}
	for _, ep := range []*episode.Episode{a, b, def} {
		if err := s.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	list, err := s.List(ctx, episode.ListFilter{PodcastID: "alice", Status: episode.StatusReady, Limit: 10})
	if err != nil || len(list) != 1 || list[0].ID != "ep_a" {
		t.Fatalf("alice list %+v %v", list, err)
	}
	list, err = s.List(ctx, episode.ListFilter{OnlyDefault: true, Status: episode.StatusReady, Limit: 10})
	if err != nil || len(list) != 1 || list[0].ID != "ep_d" {
		t.Fatalf("default list %+v %v", list, err)
	}
}

func TestSQLiteSubSecondOrderingAndLimitClamp(t *testing.T) {
	ctx := context.Background()
	s, err := OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	earlier := &episode.Episode{
		ID:         "ep_000ms",
		Title:      "Earlier (0ns)",
		ScriptText: "First",
		Status:     episode.StatusReady,
		CreatedAt:  base,
	}
	later := &episode.Episode{
		ID:         "ep_500ms",
		Title:      "Later (500ms)",
		ScriptText: "Second",
		Status:     episode.StatusReady,
		CreatedAt:  base.Add(500 * time.Millisecond),
	}
	if err := s.Create(ctx, earlier); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(ctx, later); err != nil {
		t.Fatal(err)
	}

	list, err := s.List(ctx, episode.ListFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != "ep_500ms" || list[1].ID != "ep_000ms" {
		t.Fatalf("expected newest-first [ep_500ms, ep_000ms], got [%s, %s]", list[0].ID, list[1].ID)
	}

	// Insert enough additional episodes to exceed 100 and verify Limit: 200 clamps to 100.
	for i := 0; i < 105; i++ {
		ep := &episode.Episode{
			ID:         fmt.Sprintf("ep_bulk_%03d", i),
			Title:      "Bulk",
			ScriptText: "Text",
			Status:     episode.StatusReady,
			CreatedAt:  base.Add(time.Duration(i+1) * time.Second),
		}
		if err := s.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}
	clamped, err := s.List(ctx, episode.ListFilter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(clamped) != 100 {
		t.Fatalf("expected Limit: 200 to clamp to 100 results, got %d", len(clamped))
	}
}

func TestSQLiteLegacySchemaMigrations(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Seed a v0 schema missing all 6 columns added by ensureColumn():
	// episodes.{podcast_id, description, image_url, chapters_json}
	// podcasts.{submit_key, image_url}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw legacy db: %v", err)
	}
	legacyDDL := `
CREATE TABLE episodes (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    script_text TEXT NOT NULL,
    category TEXT NOT NULL DEFAULT '',
    voice_id TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL,
    audio_uri TEXT NOT NULL DEFAULT '',
    duration_seconds REAL NOT NULL DEFAULT 0,
    file_size_bytes INTEGER NOT NULL DEFAULT 0,
    content_type TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    published_at TEXT
);
CREATE TABLE podcasts (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL DEFAULT '',
    username TEXT NOT NULL,
    password TEXT NOT NULL,
    token TEXT NOT NULL,
    created_at TEXT NOT NULL
);
`
	if _, err := rawDB.Exec(legacyDDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := rawDB.Exec(`
INSERT INTO episodes (id, title, script_text, category, voice_id, status, audio_uri, duration_seconds, file_size_bytes, content_type, error_message, created_at, published_at)
VALUES ('ep_legacy_1', 'Legacy Episode', 'Old script text.', 'Briefing', 'af_heart', 'READY', 'audio/ep_legacy_1.mp3', 12.5, 4096, 'audio/mpeg', '', '2026-01-02T03:04:05Z', '2026-01-02T03:05:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy episode: %v", err)
	}
	if _, err := rawDB.Exec(`
INSERT INTO podcasts (id, title, description, author, username, password, token, created_at)
VALUES ('legacy-show', 'Legacy Show', 'Desc', 'Author', 'legacy-show', 'pw', 'tok', '2026-01-01T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy podcast: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw legacy db: %v", err)
	}

	// Open via OpenSQLite — must migrate all 6 columns in place without data loss.
	s, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite on legacy db: %v", err)
	}

	assertHasCols := func(table string, want []string) {
		t.Helper()
		rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", table, err)
		}
		defer rows.Close()
		cols := map[string]bool{}
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				t.Fatal(err)
			}
			cols[name] = true
		}
		for _, col := range want {
			if !cols[col] {
				t.Fatalf("table %s missing migrated column %q (have %v)", table, col, cols)
			}
		}
	}
	assertHasCols("episodes", []string{"podcast_id", "description", "image_url", "chapters_json", "claimed_at"})
	assertHasCols("podcasts", []string{"submit_key", "image_url"})

	// Verify legacy rows read cleanly with expected defaults.
	legacyEp, err := s.Get(ctx, "ep_legacy_1")
	if err != nil {
		t.Fatalf("Get legacy episode: %v", err)
	}
	if legacyEp.PodcastID != "" || legacyEp.Description != "" || legacyEp.ImageURL != "" || len(legacyEp.Chapters) != 0 {
		t.Fatalf("unexpected legacy episode defaults: %+v", legacyEp)
	}
	defList, err := s.List(ctx, episode.ListFilter{OnlyDefault: true, Status: episode.StatusReady})
	if err != nil || len(defList) != 1 || defList[0].ID != "ep_legacy_1" {
		t.Fatalf("expected legacy episode in OnlyDefault list, got %+v err=%v", defList, err)
	}
	legacyShow, err := s.GetPodcast(ctx, "legacy-show")
	if err != nil {
		t.Fatalf("GetPodcast legacy show: %v", err)
	}
	if legacyShow.SubmitKey != "" || legacyShow.ImageURL != "" {
		t.Fatalf("unexpected legacy show defaults: %+v", legacyShow)
	}

	// Verify writes using all newly migrated columns work cleanly.
	now := time.Now().UTC().Truncate(time.Millisecond)
	newShow := &podcast.Podcast{
		ID: "migrated-show", Title: "Migrated", ImageURL: "https://example.com/s.png",
		Username: "migrated-show", Password: "p", Token: "t", SubmitKey: "sk_migrated", CreatedAt: now,
	}
	if err := s.CreatePodcast(ctx, newShow); err != nil {
		t.Fatalf("CreatePodcast post-migration: %v", err)
	}
	if byKey, err := s.GetPodcastBySubmitKey(ctx, "sk_migrated"); err != nil || byKey.ID != "migrated-show" {
		t.Fatalf("GetPodcastBySubmitKey post-migration: %+v err=%v", byKey, err)
	}
	newEp := &episode.Episode{
		ID: "ep_post_mig", PodcastID: "migrated-show", Title: "Post Migration",
		Description: "Rich show notes", ScriptText: "Hello", ImageURL: "https://example.com/e.png",
		Chapters:  []episode.Chapter{{StartSeconds: 0, Title: "Intro"}, {StartSeconds: 5.5, Title: "Body"}},
		Status:    episode.StatusReady,
		CreatedAt: now,
	}
	if err := s.Create(ctx, newEp); err != nil {
		t.Fatalf("Create episode post-migration: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close after migration: %v", err)
	}

	// Re-open to verify ensureColumn() is idempotent across restarts.
	s2, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("re-open migrated db: %v", err)
	}
	defer func() { _ = s2.Close() }()
	got, err := s2.Get(ctx, "ep_post_mig")
	if err != nil || got.PodcastID != "migrated-show" || got.Description != "Rich show notes" ||
		got.ImageURL != "https://example.com/e.png" || len(got.Chapters) != 2 {
		t.Fatalf("post-reopen episode mismatch: %+v err=%v", got, err)
	}
}
