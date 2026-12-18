package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
)

// runStoreContractSuite validates every Store Port invariant identically across
// SQLite and Firestore (emulator) Adapters.
func runStoreContractSuite(t *testing.T, newStore func(t *testing.T) Store) {
	t.Helper()

	t.Run("EpisodeCRUDAndUpdatePreservesCreatedAt", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		if err := s.Ping(ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}

		created := time.Date(2026, 7, 1, 10, 0, 0, 123000000, time.UTC)
		ep := &episode.Episode{
			ID:          "ep_contract_1",
			PodcastID:   "alice",
			Title:       "Contract Episode",
			Description: "Initial notes",
			ScriptText:  "Hello world from contract test.",
			Category:    "Briefing",
			VoiceID:     "af_heart",
			ImageURL:    "https://example.com/ep1.png",
			Chapters: []episode.Chapter{
				{StartSeconds: 0, Title: "Intro", URL: "https://example.com/intro"},
				{StartSeconds: 14.5, Title: "Deep Dive", ImageURL: "https://example.com/dd.png"},
			},
			Status:        episode.StatusPending,
			DispatchCount: 1,
			CreatedAt:     created,
		}
		if err := s.Create(ctx, ep); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := s.Create(ctx, ep); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("duplicate Create: got %v, want ErrAlreadyExists", err)
		}

		got, err := s.Get(ctx, ep.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Title != ep.Title || got.PodcastID != "alice" || got.Description != "Initial notes" ||
			got.ImageURL != ep.ImageURL || len(got.Chapters) != 2 || got.Chapters[1].StartSeconds != 14.5 ||
			got.DispatchCount != 1 || !got.CreatedAt.Equal(created) || got.PublishedAt != nil {
			t.Fatalf("Get mismatch: %+v", got)
		}
		if _, err := s.Get(ctx, "ep_nonexistent"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing Get: got %v, want ErrNotFound", err)
		}

		// Update mutable fields; attempt to overwrite CreatedAt must be ignored so CreatedAt is preserved.
		pub := created.Add(2 * time.Minute)
		updated := *got
		updated.Title = "Contract Episode v2"
		updated.Description = "Updated notes"
		updated.Status = episode.StatusReady
		updated.AudioURI = "audio/ep_contract_1.mp3"
		updated.DurationSeconds = 42.25
		updated.FileSizeBytes = 678900
		updated.ContentType = "audio/mpeg"
		updated.Chapters = []episode.Chapter{{StartSeconds: 0, Title: "Only Chapter"}}
		updated.DispatchCount = 2
		updated.CreatedAt = time.Time{} // must not clobber stored CreatedAt
		updated.PublishedAt = &pub
		if err := s.Update(ctx, &updated); err != nil {
			t.Fatalf("Update: %v", err)
		}

		after, err := s.Get(ctx, ep.ID)
		if err != nil {
			t.Fatalf("Get after Update: %v", err)
		}
		if after.Title != "Contract Episode v2" || after.Status != episode.StatusReady ||
			after.AudioURI != "audio/ep_contract_1.mp3" || len(after.Chapters) != 1 || after.DispatchCount != 2 ||
			!after.CreatedAt.Equal(created) || after.PublishedAt == nil || !after.PublishedAt.Equal(pub) {
			t.Fatalf("after Update mismatch: %+v", after)
		}

		if err := s.Update(ctx, &episode.Episode{ID: "ep_nonexistent", Title: "Ghost"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Update missing: got %v, want ErrNotFound", err)
		}
	})

	t.Run("CompareAndSwapStatus", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		ep := &episode.Episode{
			ID:         "ep_cas_1",
			Title:      "CAS Test",
			ScriptText: "Testing atomic status swap.",
			Status:     episode.StatusPending,
			CreatedAt:  time.Now().UTC().Truncate(time.Millisecond),
		}
		if err := s.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}

		swapped, err := s.CompareAndSwapStatus(ctx, ep.ID, episode.StatusPending, episode.StatusProcessing)
		if err != nil {
			t.Fatalf("CAS PENDING->PROCESSING: %v", err)
		}
		if swapped.Status != episode.StatusProcessing {
			t.Fatalf("expected PROCESSING, got %s", swapped.Status)
		}
		if swapped.ClaimedAt == nil || swapped.ClaimedAt.IsZero() {
			t.Fatalf("expected ClaimedAt to be stamped on transition to PROCESSING, got %+v", swapped)
		}

		current, err := s.CompareAndSwapStatus(ctx, ep.ID, episode.StatusPending, episode.StatusReady)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("stale CAS: got err=%v, want ErrConflict", err)
		}
		if current == nil || current.Status != episode.StatusProcessing {
			t.Fatalf("stale CAS should return current episode in PROCESSING, got %+v", current)
		}

		if _, err := s.CompareAndSwapStatus(ctx, "ep_missing", episode.StatusPending, episode.StatusProcessing); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing CAS: got %v, want ErrNotFound", err)
		}
	})

	t.Run("MutateEpisodeAtomicAndRollback", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		created := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
		ep := &episode.Episode{
			ID:         "ep_mutate_1",
			Title:      "Original",
			ScriptText: "Hello",
			Status:     episode.StatusProcessing,
			CreatedAt:  created,
		}
		if err := s.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}

		// Atomic cancellation sets status + error message together while preserving CreatedAt.
		mut, err := s.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
			cur.Status = episode.StatusFailed
			cur.ErrorMessage = episode.CancelledErrorPrefix + " stopped"
			cur.DispatchCount = 3
			cur.CreatedAt = time.Time{} // must be preserved
			return nil
		})
		if err != nil {
			t.Fatalf("MutateEpisode commit: %v", err)
		}
		if mut.Status != episode.StatusFailed || !episode.IsCancelledMessage(mut.ErrorMessage) || mut.DispatchCount != 3 || !mut.CreatedAt.Equal(created) {
			t.Fatalf("MutateEpisode result mismatch: %+v", mut)
		}

		// Returning an error aborts mutation without writing.
		curSnap, err := s.MutateEpisode(ctx, ep.ID, func(cur *episode.Episode) error {
			cur.Title = "Should Not Persist"
			return ErrConflict
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
		if curSnap == nil || curSnap.Status != episode.StatusFailed || curSnap.Title != "Original" {
			t.Fatalf("expected pre-mutation snapshot on aborted MutateEpisode, got %+v", curSnap)
		}
		reloaded, err := s.Get(ctx, ep.ID)
		if err != nil || reloaded.Title != "Original" || reloaded.Status != episode.StatusFailed {
			t.Fatalf("aborted MutateEpisode leaked write: %+v err=%v", reloaded, err)
		}
		if _, err := s.MutateEpisode(ctx, "ep_missing", func(cur *episode.Episode) error { return nil }); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing MutateEpisode: got %v, want ErrNotFound", err)
		}
	})

	t.Run("ListFiltersCompositeQueriesAndPreLimitIsolation", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		seed := []*episode.Episode{
			// Two older default-show episodes.
			{ID: "ep_def_old", PodcastID: "", Title: "Default Old", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base},
			{ID: "ep_def_new", PodcastID: "", Title: "Default New", ScriptText: "x", Status: episode.StatusPending, CreatedAt: base.Add(250 * time.Millisecond)},
			// Three newer per-show episodes (would push default rows past LIMIT if OnlyDefault were filtered post-LIMIT).
			{ID: "ep_alice_ready_1", PodcastID: "alice", Title: "Alice Ready 1", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(500 * time.Millisecond)},
			{ID: "ep_alice_pend", PodcastID: "alice", Title: "Alice Pending", ScriptText: "x", Status: episode.StatusPending, CreatedAt: base.Add(750 * time.Millisecond)},
			{ID: "ep_alice_ready_2", PodcastID: "alice", Title: "Alice Ready 2", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(1 * time.Second)},
			{ID: "ep_bob_ready", PodcastID: "bob", Title: "Bob Ready", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(1500 * time.Millisecond)},
		}
		for _, ep := range seed {
			if err := s.Create(ctx, ep); err != nil {
				t.Fatalf("seed %s: %v", ep.ID, err)
			}
		}

		// OnlyDefault pushed down before LIMIT (with sub-second newest-first order).
		defOnly, err := s.List(ctx, episode.ListFilter{OnlyDefault: true, Limit: 2})
		if err != nil {
			t.Fatalf("List OnlyDefault: %v", err)
		}
		if len(defOnly) != 2 || defOnly[0].ID != "ep_def_new" || defOnly[1].ID != "ep_def_old" {
			t.Fatalf("OnlyDefault pre-LIMIT isolation failed: got %+v", idsOf(defOnly))
		}

		// Composite index shape: status + created_at DESC (including StatusQueued -> StatusPending alias).
		queued, err := s.List(ctx, episode.ListFilter{Status: episode.StatusQueued, Limit: 10})
		if err != nil {
			t.Fatalf("List StatusQueued: %v", err)
		}
		if len(queued) != 2 || queued[0].ID != "ep_alice_pend" || queued[1].ID != "ep_def_new" {
			t.Fatalf("StatusQueued filter mismatch: got %v", idsOf(queued))
		}

		// Composite index shape: podcast_id + created_at DESC.
		aliceAll, err := s.List(ctx, episode.ListFilter{PodcastID: "alice", Limit: 10})
		if err != nil {
			t.Fatalf("List PodcastID=alice: %v", err)
		}
		if len(aliceAll) != 3 || aliceAll[0].ID != "ep_alice_ready_2" || aliceAll[1].ID != "ep_alice_pend" || aliceAll[2].ID != "ep_alice_ready_1" {
			t.Fatalf("aliceAll mismatch: got %v", idsOf(aliceAll))
		}

		// Composite index shape: podcast_id + status + created_at DESC (+ Offset).
		aliceReady, err := s.List(ctx, episode.ListFilter{PodcastID: "alice", Status: episode.StatusReady, Limit: 10})
		if err != nil {
			t.Fatalf("List PodcastID=alice Status=READY: %v", err)
		}
		if len(aliceReady) != 2 || aliceReady[0].ID != "ep_alice_ready_2" || aliceReady[1].ID != "ep_alice_ready_1" {
			t.Fatalf("aliceReady mismatch: got %v", idsOf(aliceReady))
		}
		alicePage2, err := s.List(ctx, episode.ListFilter{PodcastID: "alice", Status: episode.StatusReady, Limit: 1, Offset: 1})
		if err != nil {
			t.Fatalf("List Offset: %v", err)
		}
		if len(alicePage2) != 1 || alicePage2[0].ID != "ep_alice_ready_1" {
			t.Fatalf("Offset pagination mismatch: got %v", idsOf(alicePage2))
		}

		// Multi-status (Statuses) and Cancelled error-prefix filtering before LIMIT.
		extra := []*episode.Episode{
			{ID: "ep_alice_proc", PodcastID: "alice", Title: "Alice Proc", ScriptText: "x", Status: episode.StatusProcessing, CreatedAt: base.Add(2 * time.Second)},
			{ID: "ep_alice_canc", PodcastID: "alice", Title: "Alice Canc", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: episode.CancelledErrorPrefix + " user", CreatedAt: base.Add(2500 * time.Millisecond)},
			{ID: "ep_alice_fail_1", PodcastID: "alice", Title: "Alice Fail 1", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: "boom 1", CreatedAt: base.Add(3 * time.Second)},
			{ID: "ep_alice_fail_2", PodcastID: "alice", Title: "Alice Fail 2", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: "boom 2", CreatedAt: base.Add(3500 * time.Millisecond)},
		}
		for _, ep := range extra {
			if err := s.Create(ctx, ep); err != nil {
				t.Fatalf("seed %s: %v", ep.ID, err)
			}
		}
		working, err := s.List(ctx, episode.ListFilter{
			PodcastID: "alice",
			Statuses:  []episode.Status{episode.StatusPending, episode.StatusProcessing},
			Limit:     2,
		})
		if err != nil {
			t.Fatalf("List Statuses: %v", err)
		}
		if len(working) != 2 || working[0].ID != "ep_alice_proc" || working[1].ID != "ep_alice_pend" {
			t.Fatalf("Statuses working filter mismatch: got %v", idsOf(working))
		}
		wantCanc := true
		cancOnly, err := s.List(ctx, episode.ListFilter{
			PodcastID: "alice",
			Status:    episode.StatusFailed,
			Cancelled: &wantCanc,
			Limit:     1,
		})
		if err != nil {
			t.Fatalf("List Cancelled=true: %v", err)
		}
		if len(cancOnly) != 1 || cancOnly[0].ID != "ep_alice_canc" {
			t.Fatalf("Cancelled=true behind newer failed mismatch: got %v", idsOf(cancOnly))
		}
		wantFail := false
		failOnly, err := s.List(ctx, episode.ListFilter{
			PodcastID: "alice",
			Status:    episode.StatusFailed,
			Cancelled: &wantFail,
			Limit:     10,
		})
		if err != nil {
			t.Fatalf("List Cancelled=false: %v", err)
		}
		if len(failOnly) != 2 || failOnly[0].ID != "ep_alice_fail_2" || failOnly[1].ID != "ep_alice_fail_1" {
			t.Fatalf("Cancelled=false filter mismatch: got %v", idsOf(failOnly))
		}
	})

	t.Run("MutatePodcastAtomicAndRollback", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		base := time.Date(2026, 8, 2, 7, 0, 0, 0, time.UTC)
		show := &podcast.Podcast{
			ID: "mutshow", Title: "Orig", Username: "mutshow",
			Password: "pw-initial", Token: "tok-initial", SubmitKey: "sk-initial",
			CreatedAt: base,
		}
		if err := s.CreatePodcast(ctx, show); err != nil {
			t.Fatal(err)
		}
		updated, err := s.MutatePodcast(ctx, "mutshow", func(p *podcast.Podcast) error {
			p.Title = "Updated"
			p.CreatedAt = time.Time{}
			return nil
		})
		if err != nil {
			t.Fatalf("MutatePodcast commit: %v", err)
		}
		if updated.Title != "Updated" || updated.Password != "pw-initial" || !updated.CreatedAt.Equal(base) {
			t.Fatalf("MutatePodcast result mismatch: %+v", updated)
		}
		snap, err := s.MutatePodcast(ctx, "mutshow", func(p *podcast.Podcast) error {
			p.Title = "Aborted"
			return ErrConflict
		})
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
		if snap == nil || snap.Title != "Updated" {
			t.Fatalf("expected pre-mutation snapshot on abort, got %+v", snap)
		}
		reloaded, err := s.GetPodcast(ctx, "mutshow")
		if err != nil || reloaded.Title != "Updated" {
			t.Fatalf("aborted MutatePodcast leaked write: %+v err=%v", reloaded, err)
		}
		if _, err := s.MutatePodcast(ctx, "missing", func(p *podcast.Podcast) error { return nil }); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing MutatePodcast: got %v, want ErrNotFound", err)
		}
	})

	t.Run("PodcastCRUDAndSubmitKeyLookup", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)

		base := time.Date(2026, 8, 2, 8, 0, 0, 0, time.UTC)
		alice := &podcast.Podcast{
			ID: "alice", Title: "Alice Show", Description: "Alice brief", Author: "Bot",
			ImageURL: "https://example.com/a.png", Username: "alice", Password: "pw1",
			Token: "tok1", SubmitKey: "sk_alice_v1", CreatedAt: base,
		}
		bob := &podcast.Podcast{
			ID: "bob", Title: "Bob Show", Username: "bob", Password: "pw2",
			Token: "tok2", SubmitKey: "sk_bob_v1", CreatedAt: base.Add(time.Second),
		}
		if err := s.CreatePodcast(ctx, alice); err != nil {
			t.Fatalf("CreatePodcast alice: %v", err)
		}
		if err := s.CreatePodcast(ctx, alice); !errors.Is(err, ErrAlreadyExists) {
			t.Fatalf("dup CreatePodcast: got %v, want ErrAlreadyExists", err)
		}
		if err := s.CreatePodcast(ctx, bob); err != nil {
			t.Fatalf("CreatePodcast bob: %v", err)
		}

		list, err := s.ListPodcasts(ctx)
		if err != nil {
			t.Fatalf("ListPodcasts: %v", err)
		}
		if len(list) != 2 || list[0].ID != "bob" || list[1].ID != "alice" {
			t.Fatalf("ListPodcasts order mismatch: %+v", list)
		}

		byKey, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_v1")
		if err != nil || byKey.ID != "alice" {
			t.Fatalf("GetPodcastBySubmitKey: got %+v err=%v", byKey, err)
		}
		if _, err := s.GetPodcastBySubmitKey(ctx, "wrong"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong submit key: got %v, want ErrNotFound", err)
		}
		if _, err := s.GetPodcastBySubmitKey(ctx, "   "); !errors.Is(err, ErrNotFound) {
			t.Fatalf("blank submit key: got %v, want ErrNotFound", err)
		}

		alice.Title = "Alice Show v2"
		alice.SubmitKey = "sk_alice_v2"
		alice.CreatedAt = time.Time{} // must preserve stored CreatedAt
		if err := s.UpdatePodcast(ctx, alice); err != nil {
			t.Fatalf("UpdatePodcast: %v", err)
		}
		got, err := s.GetPodcast(ctx, "alice")
		if err != nil || got.Title != "Alice Show v2" || got.SubmitKey != "sk_alice_v2" || !got.CreatedAt.Equal(base) {
			t.Fatalf("GetPodcast after update: %+v err=%v", got, err)
		}
		if _, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_v1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rotated old submit key should fail: got %v", err)
		}
		if _, err := s.GetPodcastBySubmitKey(ctx, "sk_alice_v2"); err != nil {
			t.Fatalf("rotated new submit key should succeed: %v", err)
		}
		if err := s.UpdatePodcast(ctx, &podcast.Podcast{ID: "missing", Title: "Missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("UpdatePodcast missing: got %v, want ErrNotFound", err)
		}
	})

	t.Run("InvalidDocumentIDsReturnNotFound", func(t *testing.T) {
		ctx := t.Context()
		s := newStore(t)
		for _, id := range []string{"", ".", "..", "a/b", "a/b/c", "\xff", "__reserved__", "____", strings.Repeat("a", 1501), strings.Repeat("é", 751)} {
			if _, err := s.Get(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if err := s.Update(ctx, &episode.Episode{ID: id}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Update(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if _, err := s.MutateEpisode(ctx, id, func(*episode.Episode) error { return nil }); !errors.Is(err, ErrNotFound) {
				t.Fatalf("MutateEpisode(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if _, err := s.CompareAndSwapStatus(ctx, id, episode.StatusPending, episode.StatusProcessing); !errors.Is(err, ErrNotFound) {
				t.Fatalf("CompareAndSwapStatus(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if _, err := s.GetPodcast(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetPodcast(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if err := s.UpdatePodcast(ctx, &podcast.Podcast{ID: id}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("UpdatePodcast(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
			if _, err := s.MutatePodcast(ctx, id, func(*podcast.Podcast) error { return nil }); !errors.Is(err, ErrNotFound) {
				t.Fatalf("MutatePodcast(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
			}
		}
	})
}

func idsOf(eps []*episode.Episode) []string {
	out := make([]string, 0, len(eps))
	for _, ep := range eps {
		out = append(out, ep.ID)
	}
	return out
}

func TestSQLiteStoreContract(t *testing.T) {
	runStoreContractSuite(t, func(t *testing.T) Store {
		t.Helper()
		s, err := OpenSQLite(filepath.Join(t.TempDir(), "contract.db"))
		if err != nil {
			t.Fatalf("OpenSQLite: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}

func TestFirestoreEmulatorStoreContract(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		if os.Getenv("PODCASTER_REQUIRE_FIRESTORE_EMULATOR") == "1" {
			t.Fatal("PODCASTER_REQUIRE_FIRESTORE_EMULATOR=1 but FIRESTORE_EMULATOR_HOST is unset")
		}
		t.Skip("FIRESTORE_EMULATOR_HOST not set; skipping Firestore emulator contract suite")
	}
	runStoreContractSuite(t, func(t *testing.T) Store {
		t.Helper()
		project := fmt.Sprintf("podcaster-contract-%d", time.Now().UnixNano())
		s, err := OpenFirestore(t.Context(), project)
		if err != nil {
			t.Fatalf("OpenFirestore(%s): %v", project, err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	})

	// Pin Firestore equality behaviour on a raw legacy document missing podcast_id;
	// Update backfills explicit "" so OnlyDefault includes it.
	t.Run("LegacyMissingPodcastIDDocument", func(t *testing.T) {
		ctx := t.Context()
		project := fmt.Sprintf("podcaster-legacy-%d", time.Now().UnixNano())
		s, err := OpenFirestore(ctx, project)
		if err != nil {
			t.Fatalf("OpenFirestore(%s): %v", project, err)
		}
		t.Cleanup(func() { _ = s.Close() })

		now := time.Now().UTC().Truncate(time.Millisecond)
		if _, err := s.col().Doc("ep_legacy_no_pid").Create(ctx, map[string]any{
			"id":          "ep_legacy_no_pid",
			"title":       "Legacy",
			"script_text": "Old doc without podcast_id",
			"status":      string(episode.StatusReady),
			"created_at":  now,
		}); err != nil {
			t.Fatalf("seed raw legacy doc: %v", err)
		}

		got, err := s.Get(ctx, "ep_legacy_no_pid")
		if err != nil || got.PodcastID != "" {
			t.Fatalf("Get legacy doc: got=%+v err=%v", got, err)
		}
		before, err := s.List(ctx, episode.ListFilter{OnlyDefault: true, Limit: 10})
		if err != nil {
			t.Fatalf("List OnlyDefault before backfill: %v", err)
		}
		if len(before) != 0 {
			t.Fatalf("expected Firestore equality filter to skip doc missing podcast_id, got %v", idsOf(before))
		}
		// Backfilling via Update writes explicit podcast_id: "" so OnlyDefault includes it.
		if err := s.Update(ctx, got); err != nil {
			t.Fatalf("Update legacy doc backfill: %v", err)
		}
		after, err := s.List(ctx, episode.ListFilter{OnlyDefault: true, Limit: 10})
		if err != nil {
			t.Fatalf("List OnlyDefault after backfill: %v", err)
		}
		if len(after) != 1 || after[0].ID != "ep_legacy_no_pid" {
			t.Fatalf("expected backfilled legacy doc in OnlyDefault list, got %v", idsOf(after))
		}
	})
}
