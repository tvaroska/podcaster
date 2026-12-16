package api

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/store"
)

type countingListStore struct {
	store.Store
	listCalls atomic.Int32
	episodes  []*episode.Episode
}

func (s *countingListStore) List(ctx context.Context, f episode.ListFilter) ([]*episode.Episode, error) {
	s.listCalls.Add(1)
	if s.episodes == nil {
		return s.Store.List(ctx, f)
	}
	if f.Offset >= len(s.episodes) {
		return nil, nil
	}
	end := min(f.Offset+f.Limit, len(s.episodes))
	return s.episodes[f.Offset:end], nil
}

func TestFeedSizeIsBoundedAndHeadSkipsList(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	show, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "bounded", Title: "Bounded Show"})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated HEAD must still fail closed.
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodHead, "/p/bounded/podcast.xml", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth HEAD status = %d, want 401", unauth.Code)
	}

	longScript := strings.Repeat("x", 100_000)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const total = 1050
	eps := make([]*episode.Episode, total)
	for i := range total {
		ts := base.Add(time.Duration(total-i) * time.Minute)
		script := "short"
		desc := "notes"
		if i < 5 {
			script = longScript
			desc = ""
		}
		eps[i] = &episode.Episode{
			ID:          fmt.Sprintf("ep_b_%04d", i),
			PodcastID:   "bounded",
			Title:       fmt.Sprintf("Episode %04d", i),
			Category:    "Daily",
			Description: desc,
			ScriptText:  script,
			Status:      episode.StatusReady,
			ContentType: "audio/mpeg",
			CreatedAt:   ts,
			PublishedAt: &ts,
		}
	}
	cs := &countingListStore{Store: application.Store, episodes: eps}
	application.Store = cs

	headRR := httptest.NewRecorder()
	h.ServeHTTP(headRR, httptest.NewRequest(http.MethodHead, "/p/bounded/podcast.xml?token="+show.Token, nil))
	if headRR.Code != http.StatusOK || headRR.Body.Len() != 0 {
		t.Fatalf("HEAD code=%d bodyLen=%d", headRR.Code, headRR.Body.Len())
	}
	if ct := headRR.Header().Get("Content-Type"); ct != "application/rss+xml; charset=utf-8" {
		t.Fatalf("HEAD Content-Type=%q", ct)
	}
	if cc := headRR.Header().Get("Cache-Control"); cc != "private, max-age=60" {
		t.Fatalf("HEAD Cache-Control=%q", cc)
	}
	if got := cs.listCalls.Load(); got != 0 {
		t.Fatalf("HEAD called Store.List %d times, want 0", got)
	}

	getRR := httptest.NewRecorder()
	h.ServeHTTP(getRR, httptest.NewRequest(http.MethodGet, "/p/bounded/podcast.xml?token="+show.Token, nil))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET code=%d body=%s", getRR.Code, getRR.Body.String())
	}
	// Shared backing slice entry must not be mutated in place.
	if len(eps[0].ScriptText) != len(longScript) {
		t.Fatalf("store episode ScriptText mutated: len=%d", len(eps[0].ScriptText))
	}
	var doc struct {
		Channel struct {
			Items []struct {
				GUID        string `xml:"guid"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(getRR.Body.Bytes(), &doc); err != nil {
		t.Fatalf("xml.Unmarshal: %v", err)
	}
	if len(doc.Channel.Items) != 1000 {
		t.Fatalf("GET items=%d, want 1000", len(doc.Channel.Items))
	}
	if doc.Channel.Items[0].GUID != "ep_b_0000" {
		t.Fatalf("first item=%s, want ep_b_0000", doc.Channel.Items[0].GUID)
	}
	if wantPrefix := "Daily: "; !strings.HasPrefix(doc.Channel.Items[0].Description, wantPrefix) {
		t.Fatalf("expected category prefix on fallback description: %q", doc.Channel.Items[0].Description[:min(30, len(doc.Channel.Items[0].Description))])
	}
	if len(doc.Channel.Items[0].Description) > 4010 {
		t.Fatalf("fallback description not bounded: len=%d", len(doc.Channel.Items[0].Description))
	}
	if cs.listCalls.Load() != 10 {
		t.Fatalf("GET called Store.List %d times, want 10", cs.listCalls.Load())
	}
}
