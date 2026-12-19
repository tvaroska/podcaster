package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
)

func TestFirestoreDocConversionAndUTC(t *testing.T) {
	loc := time.FixedZone("CET", 2*3600)
	created := time.Date(2026, 6, 15, 14, 30, 0, 123000000, loc)
	published := time.Date(2026, 6, 15, 15, 0, 0, 456000000, loc)

	ep := &episode.Episode{
		ID:          "ep_fs1",
		PodcastID:   "daily-news",
		Title:       "Test Firestore Doc",
		Description: "Detailed episode summary",
		ScriptText:  "Hello Firestore",
		Category:    "tech",
		VoiceID:     "en_US-lessac-medium",
		ImageURL:    "https://example.com/fs-ep.png",
		Chapters: []episode.Chapter{
			{StartSeconds: 0, Title: "Opening", URL: "https://example.com/open"},
			{StartSeconds: 30, Title: "Closing", ImageURL: "https://example.com/close.png"},
		},
		Status:          episode.StatusReady,
		AudioURI:        "audio/ep_fs1.mp3",
		DurationSeconds: 42.5,
		FileSizeBytes:   680000,
		ContentType:     "audio/mpeg",
		ErrorMessage:    "",
		DispatchCount:   2,
		CreatedAt:       created,
		PublishedAt:     &published,
	}

	doc := toDoc(ep)
	if doc.CreatedAt.Location() != time.UTC {
		t.Fatalf("expected doc.CreatedAt in UTC, got %v", doc.CreatedAt.Location())
	}
	if doc.PublishedAt == nil || doc.PublishedAt.Location() != time.UTC {
		t.Fatalf("expected doc.PublishedAt in UTC, got %v", doc.PublishedAt)
	}
	if !doc.CreatedAt.Equal(created) || !doc.PublishedAt.Equal(published) {
		t.Fatalf("timestamps changed value during UTC normalization")
	}

	// Ensure fromDoc also normalizes non-UTC timestamps from raw fsDoc
	rawPub := time.Date(2026, 6, 15, 16, 0, 0, 0, loc)
	doc.CreatedAt = created
	doc.PublishedAt = &rawPub

	roundTrip := fromDoc(doc)
	if roundTrip.ID != ep.ID || roundTrip.PodcastID != ep.PodcastID || roundTrip.Title != ep.Title ||
		roundTrip.Description != ep.Description || roundTrip.ImageURL != ep.ImageURL ||
		len(roundTrip.Chapters) != 2 || roundTrip.Chapters[0].Title != "Opening" || roundTrip.Chapters[1].StartSeconds != 30 ||
		roundTrip.ScriptText != ep.ScriptText || roundTrip.Category != ep.Category || roundTrip.VoiceID != ep.VoiceID ||
		roundTrip.Status != ep.Status || roundTrip.AudioURI != ep.AudioURI ||
		roundTrip.DurationSeconds != ep.DurationSeconds || roundTrip.FileSizeBytes != ep.FileSizeBytes ||
		roundTrip.ContentType != ep.ContentType || roundTrip.DispatchCount != ep.DispatchCount {
		t.Fatalf("roundTrip mismatch: %+v", roundTrip)
	}
	if roundTrip.CreatedAt.Location() != time.UTC {
		t.Fatalf("expected roundTrip.CreatedAt in UTC, got %v", roundTrip.CreatedAt.Location())
	}
	if roundTrip.PublishedAt == nil || roundTrip.PublishedAt.Location() != time.UTC {
		t.Fatalf("expected roundTrip.PublishedAt in UTC, got %v", roundTrip.PublishedAt)
	}

	// Nil PublishedAt should stay nil
	epNoPub := &episode.Episode{
		ID:        "ep_fs2",
		Status:    episode.StatusPending,
		CreatedAt: created,
	}
	docNoPub := toDoc(epNoPub)
	if docNoPub.PublishedAt != nil {
		t.Fatalf("expected nil PublishedAt, got %v", docNoPub.PublishedAt)
	}
	fromNoPub := fromDoc(docNoPub)
	if fromNoPub.PublishedAt != nil {
		t.Fatalf("expected nil PublishedAt fromDoc, got %v", fromNoPub.PublishedAt)
	}
}

func TestFirestorePodcastDocConversion(t *testing.T) {
	loc := time.FixedZone("EST", -5*3600)
	created := time.Date(2026, 7, 1, 9, 0, 0, 0, loc)

	orig := &podcast.Podcast{
		ID:          "sec-brief",
		Title:       "Security Briefing",
		Description: "Daily sec",
		Author:      "SecBot",
		ImageURL:    "https://example.com/sec.png",
		Username:    "sec-brief",
		Password:    "pw123",
		Token:       "tok456",
		SubmitKey:   "sub789",
		CreatedAt:   created,
	}
	d := toPodcastDoc(orig)
	if d.SubmitKey != "sub789" || d.ImageURL != "https://example.com/sec.png" {
		t.Fatalf("expected SubmitKey and ImageURL in fsPodcastDoc, got %+v", d)
	}
	if d.CreatedAt.Location() != time.UTC || !d.CreatedAt.Equal(created) {
		t.Fatalf("expected d.CreatedAt in UTC, got %v", d.CreatedAt)
	}
	d.CreatedAt = created
	p := podcastFromDoc(d)
	if p.ID != d.ID || p.Title != d.Title || p.Description != d.Description || p.Author != d.Author ||
		p.ImageURL != d.ImageURL ||
		p.Username != d.Username || p.Password != d.Password || p.Token != d.Token || p.SubmitKey != d.SubmitKey {
		t.Fatalf("podcastFromDoc mismatch: %+v", p)
	}
	if p.CreatedAt.Location() != time.UTC || !p.CreatedAt.Equal(created) {
		t.Fatalf("expected CreatedAt in UTC equal to original, got %v", p.CreatedAt)
	}

	var fs Firestore
	if _, err := fs.GetPodcastBySubmitKey(t.Context(), "   "); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on blank submit key, got %v", err)
	}
}

func TestFirestoreIndexesMatchQueries(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "firestore.indexes.json"))
	if err != nil {
		t.Fatalf("read deploy/firestore.indexes.json: %v", err)
	}
	var doc struct {
		Indexes []struct {
			CollectionGroup string `json:"collectionGroup"`
			QueryScope      string `json:"queryScope"`
			Fields          []struct {
				FieldPath string `json:"fieldPath"`
				Order     string `json:"order"`
			} `json:"fields"`
		} `json:"indexes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse firestore.indexes.json: %v", err)
	}

	got := map[string]bool{}
	for _, idx := range doc.Indexes {
		var parts []string
		for _, f := range idx.Fields {
			parts = append(parts, f.FieldPath+":"+f.Order)
		}
		key := idx.CollectionGroup + "|" + idx.QueryScope + "|" + strings.Join(parts, ",")
		got[key] = true
	}

	// Derive every required composite index directly from Firestore.List's query builder
	// across all filter shapes exercised by REST, MCP, RSS, and Reconcile.
	filters := []episode.ListFilter{
		{},
		{Status: episode.StatusReady},
		{Statuses: []episode.Status{episode.StatusPending, episode.StatusProcessing}},
		{PodcastID: "alice"},
		{OnlyDefault: true},
		{PodcastID: "alice", Status: episode.StatusReady},
		{OnlyDefault: true, Status: episode.StatusReady},
		{PodcastID: "alice", Statuses: []episode.Status{episode.StatusPending, episode.StatusProcessing}},
		{OnlyDefault: true, Statuses: []episode.Status{episode.StatusPending, episode.StatusProcessing}},
	}
	needed := map[string]bool{}
	for _, f := range filters {
		spec := episodeListQuerySpec(f)
		if len(spec.wheres) == 0 {
			continue
		}
		parts := make([]string, 0, len(spec.wheres)+1)
		for _, w := range spec.wheres {
			parts = append(parts, w.field+":ASCENDING")
		}
		dir := "ASCENDING"
		if spec.orderDir == firestore.Desc {
			dir = "DESCENDING"
		}
		parts = append(parts, spec.orderBy+":"+dir)
		key := firestoreCollection + "|COLLECTION|" + strings.Join(parts, ",")
		needed[key] = true
		if !got[key] {
			t.Fatalf("deploy/firestore.indexes.json missing composite index %q required by query %+v (have %v)", key, f, got)
		}
	}
	for k := range got {
		if !needed[k] {
			t.Fatalf("deploy/firestore.indexes.json has unused composite index %q not produced by episodeListQuerySpec", k)
		}
	}
}

func TestBootstrapIndexesMatchJSON(t *testing.T) {
	rawJSON, err := os.ReadFile(filepath.Join("..", "..", "deploy", "firestore.indexes.json"))
	if err != nil {
		t.Fatalf("read deploy/firestore.indexes.json: %v", err)
	}
	var doc struct {
		Indexes []struct {
			CollectionGroup string `json:"collectionGroup"`
			QueryScope      string `json:"queryScope"`
			Fields          []struct {
				FieldPath string `json:"fieldPath"`
				Order     string `json:"order"`
			} `json:"fields"`
		} `json:"indexes"`
	}
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatalf("parse firestore.indexes.json: %v", err)
	}
	jsonIndexes := make(map[string]int, len(doc.Indexes))
	for _, idx := range doc.Indexes {
		parts := make([]string, 0, len(idx.Fields))
		for _, f := range idx.Fields {
			parts = append(parts, f.FieldPath+":"+f.Order)
		}
		key := idx.CollectionGroup + "|" + idx.QueryScope + "|" + strings.Join(parts, ",")
		jsonIndexes[key]++
	}

	rawScript, err := os.ReadFile(filepath.Join("..", "..", "deploy", "bootstrap-gcp.sh"))
	if err != nil {
		t.Fatalf("read deploy/bootstrap-gcp.sh: %v", err)
	}
	// Join shell line continuations so multi-line ensure_index calls parse as single lines.
	joined := strings.ReplaceAll(string(rawScript), "\\\n", " ")

	var colGroup, queryScope string
	scriptIndexes := map[string]int{}
	for _, rawLine := range strings.Split(joined, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.Contains(line, "gcloud firestore indexes composite create") {
			for _, tok := range strings.Fields(line) {
				if v, ok := strings.CutPrefix(tok, "--collection-group="); ok {
					colGroup = strings.Trim(v, `"'`)
				}
				if v, ok := strings.CutPrefix(tok, "--query-scope="); ok {
					queryScope = strings.Trim(v, `"'`)
				}
			}
			continue
		}
		if !strings.HasPrefix(line, "ensure_index ") {
			continue
		}
		var parts []string
		for _, tok := range strings.Fields(line)[1:] {
			cfg, ok := strings.CutPrefix(tok, "--field-config=")
			if !ok {
				t.Fatalf("unexpected token %q in bootstrap ensure_index call: %s", tok, line)
			}
			var fieldPath, order string
			for _, kv := range strings.Split(cfg, ",") {
				k, v, found := strings.Cut(kv, "=")
				if !found {
					t.Fatalf("malformed --field-config %q in bootstrap-gcp.sh", cfg)
				}
				switch k {
				case "field-path":
					fieldPath = v
				case "order":
					order = v
				default:
					t.Fatalf("unexpected --field-config key %q in bootstrap-gcp.sh", k)
				}
			}
			if fieldPath == "" || order == "" {
				t.Fatalf("incomplete --field-config %q in bootstrap-gcp.sh", cfg)
			}
			parts = append(parts, fieldPath+":"+order)
		}
		if len(parts) == 0 {
			t.Fatalf("ensure_index call with no --field-config flags: %s", line)
		}
		key := colGroup + "|" + queryScope + "|" + strings.Join(parts, ",")
		scriptIndexes[key]++
	}

	if colGroup == "" || queryScope == "" {
		t.Fatalf("failed to parse collection-group (%q) or query-scope (%q) from deploy/bootstrap-gcp.sh", colGroup, queryScope)
	}
	if len(scriptIndexes) == 0 {
		t.Fatal("found no ensure_index invocations in deploy/bootstrap-gcp.sh")
	}
	if len(scriptIndexes) != len(jsonIndexes) {
		t.Fatalf("index count mismatch: bootstrap-gcp.sh has %v, firestore.indexes.json has %v", scriptIndexes, jsonIndexes)
	}
	for k, wantCount := range jsonIndexes {
		if scriptIndexes[k] != wantCount {
			t.Fatalf("index %q mismatch: bootstrap-gcp.sh count=%d, firestore.indexes.json count=%d", k, scriptIndexes[k], wantCount)
		}
	}
}

func TestFirestoreInvalidDocumentIDs(t *testing.T) {
	valid := []string{
		"ep_0123456789abcdef",
		"daily-news",
		"__",
		"___",
		"__prefix",
		"suffix__",
		strings.Repeat("a", 1500),
		strings.Repeat("é", 750),
	}
	for _, id := range valid {
		if !validFirestoreDocID(id) {
			t.Fatalf("expected validFirestoreDocID(%q) = true", id[:min(32, len(id))])
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"a/b",
		"a/b/c",
		"\xff",
		"__reserved__",
		"____",
		strings.Repeat("a", 1501),
		strings.Repeat("é", 751),
	}
	// Nil client guarantees every guarded method returns before touching the SDK or starting a tx.
	var fs Firestore
	ctx := t.Context()
	for _, id := range invalid {
		if validFirestoreDocID(id) {
			t.Fatalf("expected validFirestoreDocID(%q) = false", id[:min(32, len(id))])
		}
		if err := fs.Create(ctx, &episode.Episode{ID: id}); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Create(%q) = %v, want non-ErrNotFound error", id[:min(32, len(id))], err)
		}
		if err := fs.CreatePodcast(ctx, &podcast.Podcast{ID: id}); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("CreatePodcast(%q) = %v, want non-ErrNotFound error", id[:min(32, len(id))], err)
		}
		if _, err := fs.Get(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
		}
		if _, err := fs.MutateEpisode(ctx, id, func(*episode.Episode) error {
			t.Fatal("MutateEpisode callback ran for invalid ID")
			return nil
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("MutateEpisode(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
		}
		if _, err := fs.CompareAndSwapStatus(ctx, id, episode.StatusPending, episode.StatusProcessing); !errors.Is(err, ErrNotFound) {
			t.Fatalf("CompareAndSwapStatus(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
		}
		if _, err := fs.GetPodcast(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetPodcast(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
		}
		if _, err := fs.MutatePodcast(ctx, id, func(*podcast.Podcast) error {
			t.Fatal("MutatePodcast callback ran for invalid ID")
			return nil
		}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("MutatePodcast(%q) = %v, want ErrNotFound", id[:min(32, len(id))], err)
		}
	}
}
