package rss

import (
	"bytes"
	"encoding/xml"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tvaroska/podcaster/internal/episode"
)

func TestBuild(t *testing.T) {
	pub := time.Date(2026, 9, 26, 13, 30, 0, 0, time.UTC)
	xmlb, err := Build(Channel{
		Title:       "Private Agent Briefing",
		Link:        "https://podcast.example.com",
		Description: "Daily agent updates",
		Language:    "en-us",
		Author:      "Agent",
		OwnerEmail:  "agent@example.com",
		Category:    "Technology",
		ImageURL:    "https://podcast.example.com/cover.png",
		FeedURL:     "https://podcast.example.com/podcast.xml",
	}, []*episode.Episode{
		{
			ID:              "ep_ready",
			Title:           "Morning Briefing",
			ScriptText:      "Here are your top updates for today.",
			Category:        "Daily Briefing",
			Status:          episode.StatusReady,
			FileSizeBytes:   12345,
			ContentType:     "audio/mpeg",
			DurationSeconds: 125,
			PublishedAt:     &pub,
			CreatedAt:       pub,
		},
		{
			ID:              "ep_aac",
			Title:           "AAC Update",
			ScriptText:      "AAC script text only.",
			Status:          episode.StatusReady,
			FileSizeBytes:   6789,
			ContentType:     "audio/aac",
			DurationSeconds: 30,
			CreatedAt:       pub,
		},
		{
			ID:     "ep_pending",
			Title:  "Not yet",
			Status: episode.StatusPending,
		},
	}, ItemOptions{BaseURL: "https://podcast.example.com", Token: "tok+1"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(xmlb)
	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<rss version="2.0"`,
		`xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"`,
		`<title>Private Agent Briefing</title>`,
		`<atom:link href="https://podcast.example.com/podcast.xml?token=tok%2B1" rel="self" type="application/rss+xml"></atom:link>`,
		`<itunes:block>yes</itunes:block>`,
		`<title>Morning Briefing</title>`,
		`<description>Daily Briefing: Here are your top updates for today.</description>`,
		`url="https://podcast.example.com/audio/ep_ready.mp3?token=tok%2B1"`,
		`type="audio/mpeg"`,
		`<itunes:duration>2:05</itunes:duration>`,
		`<guid isPermaLink="false">ep_ready</guid>`,
		`<description>AAC script text only.</description>`,
		`url="https://podcast.example.com/audio/ep_aac.aac?token=tok%2B1"`,
		`type="audio/aac"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "Not yet") {
		t.Fatal("pending episode leaked into feed")
	}
}

func TestFormatDuration(t *testing.T) {
	if g := formatDuration(0); g != "0" {
		t.Fatalf("got %s", g)
	}
	if g := formatDuration(5); g != "0:05" {
		t.Fatalf("got %s", g)
	}
	if g := formatDuration(3661); g != "1:01:01" {
		t.Fatalf("got %s", g)
	}
}

func TestBuildMetadataAndChapters(t *testing.T) {
	pub := time.Date(2026, 9, 26, 13, 30, 0, 0, time.UTC)
	xmlb, err := Build(Channel{
		Title:       "Alice Briefing",
		Link:        "https://podcast.example.com/p/alice",
		Description: "Private updates for Alice",
		Language:    "en-us",
		Author:      "Alice Agent",
		Category:    "Technology",
		ImageURL:    "https://podcast.example.com/alice-cover.png",
		FeedURL:     "https://podcast.example.com/p/alice/podcast.xml",
	}, []*episode.Episode{
		{
			ID:          "ep_chap",
			PodcastID:   "alice",
			Title:       "Episode With Chapters",
			Description: "Custom show notes for this episode.",
			ScriptText:  "Full spoken script text.",
			Category:    "Deep Dive",
			ImageURL:    "https://podcast.example.com/ep-icon.png",
			Chapters: []episode.Chapter{
				{
					StartSeconds: 0,
					Title:        "Intro",
					URL:          "https://example.com/intro",
					ImageURL:     "https://example.com/intro.png",
				},
				{
					StartSeconds: 135,
					Title:        "Main Topic",
				},
			},
			Status:          episode.StatusReady,
			FileSizeBytes:   54321,
			ContentType:     "audio/mpeg",
			DurationSeconds: 300,
			PublishedAt:     &pub,
			CreatedAt:       pub,
		},
		{
			ID:              "ep_fallback_cover",
			PodcastID:       "alice",
			Title:           "Fallback Artwork Episode",
			ScriptText:      "Script without custom episode icon.",
			Status:          episode.StatusReady,
			FileSizeBytes:   11111,
			ContentType:     "audio/mpeg",
			DurationSeconds: 60,
			PublishedAt:     &pub,
			CreatedAt:       pub,
		},
	}, Options{
		BaseURL:      "https://podcast.example.com",
		Token:        "alice-tok",
		AudioPath:    "/p/alice/audio",
		ChaptersPath: "/p/alice/episodes",
		CoverURL:     "https://podcast.example.com/alice-cover.png",
	})
	if err != nil {
		t.Fatal(err)
	}
	s := string(xmlb)
	for _, want := range []string{
		`xmlns:psc="http://podlove.org/simple-chapters"`,
		`xmlns:podcast="https://podcastindex.org/namespace/1.0"`,
		`Custom show notes for this episode.`,
		`Chapters:`,
		`0 Intro`,
		`2:15 Main Topic`,
		`<itunes:summary>Custom show notes for this episode.`,
		`<content:encoded>Custom show notes for this episode.`,
		`<itunes:image href="https://podcast.example.com/ep-icon.png"></itunes:image>`,
		`<itunes:image href="https://podcast.example.com/alice-cover.png"></itunes:image>`,
		`<psc:chapters version="1.2">`,
		`<psc:chapter start="00:00:00" title="Intro" href="https://example.com/intro" image="https://example.com/intro.png"></psc:chapter>`,
		`<psc:chapter start="00:02:15" title="Main Topic"></psc:chapter>`,
		`<podcast:chapters url="https://podcast.example.com/p/alice/episodes/ep_chap/chapters.json?token=alice-tok" type="application/json+chapters"></podcast:chapters>`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "Deep Dive: Custom show notes") {
		t.Errorf("expected custom Description not to be prefixed with Category in:\n%s", s)
	}
}

type parsedRSS struct {
	Channel struct {
		LastBuildDate string `xml:"lastBuildDate"`
		Items         []struct {
			Title   string `xml:"title"`
			PubDate string `xml:"pubDate"`
			GUID    string `xml:"guid"`
		} `xml:"item"`
	} `xml:"channel"`
}

func decodeRSS(t *testing.T, raw []byte) parsedRSS {
	t.Helper()
	var doc parsedRSS
	if err := xml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("xml.Unmarshal: %v\n%s", err, string(raw))
	}
	return doc
}

func TestBuildRequestOrderWithOutOfOrderCompletion(t *testing.T) {
	ch := Channel{Title: "Flight Prep", Link: "https://podcast.example.com/p/alice"}

	c1 := time.Date(2026, 12, 3, 17, 48, 53, 0, time.UTC)
	p1 := time.Date(2026, 12, 3, 17, 59, 58, 0, time.UTC)
	c2 := time.Date(2026, 12, 3, 17, 49, 15, 0, time.UTC)
	p2 := time.Date(2026, 12, 3, 18, 0, 17, 0, time.UTC)
	c3 := time.Date(2026, 12, 3, 17, 49, 37, 0, time.UTC)
	p3 := time.Date(2026, 12, 3, 17, 59, 9, 0, time.UTC)

	part1 := &episode.Episode{
		ID: "ep_part1", Title: "Flight Prep Part 1", ScriptText: "Part one.",
		Status: episode.StatusReady, FileSizeBytes: 100, ContentType: "audio/mpeg",
		CreatedAt: c1, PublishedAt: &p1,
	}
	part2 := &episode.Episode{
		ID: "ep_part2", Title: "Flight Prep Part 2", ScriptText: "Part two.",
		Status: episode.StatusReady, FileSizeBytes: 100, ContentType: "audio/mpeg",
		CreatedAt: c2, PublishedAt: &p2,
	}
	part3 := &episode.Episode{
		ID: "ep_part3", Title: "Flight Prep Part 3", ScriptText: "Part three.",
		Status: episode.StatusReady, FileSizeBytes: 100, ContentType: "audio/mpeg",
		CreatedAt: c3, PublishedAt: &p3,
	}

	inputs := []struct {
		name string
		eps  []*episode.Episode
	}{
		{name: "created_at_desc", eps: []*episode.Episode{part3, part2, part1}},
		{name: "scrambled_completion_order", eps: []*episode.Episode{part2, part1, part3}},
	}

	for _, tc := range inputs {
		t.Run(tc.name, func(t *testing.T) {
			origFirst := tc.eps[0].ID
			origLast := tc.eps[len(tc.eps)-1].ID

			xmlb, err := Build(ch, tc.eps, ItemOptions{BaseURL: "https://podcast.example.com"})
			if err != nil {
				t.Fatal(err)
			}
			// Caller's input slice must not be mutated in place.
			if tc.eps[0].ID != origFirst || tc.eps[len(tc.eps)-1].ID != origLast {
				t.Fatalf("Build mutated caller slice order")
			}

			doc := decodeRSS(t, xmlb)
			if len(doc.Channel.Items) != 3 {
				t.Fatalf("got %d items, want 3", len(doc.Channel.Items))
			}

			wantGUIDs := []string{"ep_part3", "ep_part2", "ep_part1"}
			wantPubs := []string{
				c3.Format(time.RFC1123Z),
				c2.Format(time.RFC1123Z),
				c1.Format(time.RFC1123Z),
			}
			for i := range doc.Channel.Items {
				if doc.Channel.Items[i].GUID != wantGUIDs[i] {
					t.Errorf("item[%d] GUID = %s, want %s", i, doc.Channel.Items[i].GUID, wantGUIDs[i])
				}
				if doc.Channel.Items[i].PubDate != wantPubs[i] {
					t.Errorf("item[%d] pubDate = %q, want %q", i, doc.Channel.Items[i].PubDate, wantPubs[i])
				}
			}

			wantLastBuild := p2.Format(time.RFC1123Z)
			if doc.Channel.LastBuildDate != wantLastBuild {
				t.Fatalf("lastBuildDate = %q, want %q", doc.Channel.LastBuildDate, wantLastBuild)
			}
		})
	}
}

func TestBuildPubDateStableAcrossFetches(t *testing.T) {
	ch := Channel{Title: "Burst Show", Link: "https://podcast.example.com"}
	base := time.Date(2026, 12, 3, 17, 49, 53, 0, time.UTC)
	pubLater := base.Add(2 * time.Minute)

	p1 := &episode.Episode{
		ID: "ep_p1", Title: "Part 1", ScriptText: "One", Status: episode.StatusReady,
		CreatedAt: base.Add(100 * time.Millisecond), PublishedAt: &pubLater,
	}
	p2Pending := &episode.Episode{
		ID: "ep_p2", Title: "Part 2", ScriptText: "Two", Status: episode.StatusProcessing,
		CreatedAt: base.Add(300 * time.Millisecond),
	}
	p3Pending := &episode.Episode{
		ID: "ep_p3", Title: "Part 3", ScriptText: "Three", Status: episode.StatusPending,
		CreatedAt: base.Add(500 * time.Millisecond),
	}

	firstXML, err := Build(ch, []*episode.Episode{p1, p2Pending, p3Pending}, ItemOptions{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	firstDoc := decodeRSS(t, firstXML)
	if len(firstDoc.Channel.Items) != 1 || firstDoc.Channel.Items[0].GUID != "ep_p1" {
		t.Fatalf("unexpected initial feed items: %+v", firstDoc.Channel.Items)
	}
	initialP1Pub := firstDoc.Channel.Items[0].PubDate

	p2Ready := *p2Pending
	p2Ready.Status = episode.StatusReady
	p2Ready.PublishedAt = &pubLater
	p3Ready := *p3Pending
	p3Ready.Status = episode.StatusReady
	p3Ready.PublishedAt = &pubLater

	secondXML, err := Build(ch, []*episode.Episode{p1, &p3Ready, &p2Ready}, ItemOptions{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	secondDoc := decodeRSS(t, secondXML)
	if len(secondDoc.Channel.Items) != 3 {
		t.Fatalf("got %d items, want 3", len(secondDoc.Channel.Items))
	}

	wantGUIDs := []string{"ep_p3", "ep_p2", "ep_p1"}
	wantPub := base.Format(time.RFC1123Z)
	for i, it := range secondDoc.Channel.Items {
		if it.GUID != wantGUIDs[i] {
			t.Errorf("item[%d] GUID = %s, want %s", i, it.GUID, wantGUIDs[i])
		}
		if it.PubDate != wantPub {
			t.Errorf("item[%d] pubDate = %q, want %q", i, it.PubDate, wantPub)
		}
	}
	if secondDoc.Channel.Items[2].PubDate != initialP1Pub {
		t.Fatalf("ep_p1 pubDate mutated across fetches: first=%q second=%q", initialP1Pub, secondDoc.Channel.Items[2].PubDate)
	}
}

func TestBuildLastBuildDateAdvancesOnLateOlderEpisode(t *testing.T) {
	ch := Channel{Title: "Progress Show", Link: "https://podcast.example.com"}
	c1 := time.Date(2026, 12, 3, 17, 48, 53, 0, time.UTC)
	p1 := time.Date(2026, 12, 3, 17, 59, 58, 0, time.UTC)
	c3 := time.Date(2026, 12, 3, 17, 49, 37, 0, time.UTC)
	p3 := time.Date(2026, 12, 3, 17, 59, 9, 0, time.UTC)

	ep3 := &episode.Episode{
		ID: "ep_part3", Title: "Part 3", ScriptText: "Three",
		Status: episode.StatusReady, CreatedAt: c3, PublishedAt: &p3,
	}
	ep1Pending := &episode.Episode{
		ID: "ep_part1", Title: "Part 1", ScriptText: "One",
		Status: episode.StatusProcessing, CreatedAt: c1,
	}

	firstXML, err := Build(ch, []*episode.Episode{ep3, ep1Pending}, ItemOptions{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	firstDoc := decodeRSS(t, firstXML)
	if firstDoc.Channel.LastBuildDate != p3.Format(time.RFC1123Z) {
		t.Fatalf("initial lastBuildDate = %q, want %q", firstDoc.Channel.LastBuildDate, p3.Format(time.RFC1123Z))
	}

	ep1Ready := &episode.Episode{
		ID: "ep_part1", Title: "Part 1", ScriptText: "One",
		Status: episode.StatusReady, CreatedAt: c1, PublishedAt: &p1,
	}
	secondXML, err := Build(ch, []*episode.Episode{ep3, ep1Ready}, ItemOptions{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	secondDoc := decodeRSS(t, secondXML)
	if secondDoc.Channel.LastBuildDate != p1.Format(time.RFC1123Z) {
		t.Fatalf("advanced lastBuildDate = %q, want %q", secondDoc.Channel.LastBuildDate, p1.Format(time.RFC1123Z))
	}
}

func TestBuildZeroCreatedAtFallsBackToPublishedAt(t *testing.T) {
	ch := Channel{Title: "Legacy Show", Link: "https://podcast.example.com"}
	pub := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	xmlb, err := Build(ch, []*episode.Episode{
		{
			ID:          "ep_legacy",
			Title:       "Legacy Item",
			ScriptText:  "Hello",
			Status:      episode.StatusReady,
			PublishedAt: &pub,
		},
	}, ItemOptions{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	doc := decodeRSS(t, xmlb)
	if len(doc.Channel.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(doc.Channel.Items))
	}
	if doc.Channel.Items[0].PubDate != pub.Format(time.RFC1123Z) {
		t.Fatalf("pubDate = %q, want %q", doc.Channel.Items[0].PubDate, pub.Format(time.RFC1123Z))
	}
	if strings.Contains(doc.Channel.Items[0].PubDate, "0001") {
		t.Fatalf("pubDate leaked zero year: %q", doc.Channel.Items[0].PubDate)
	}
}

func TestBuildTruncatesFallbackScript(t *testing.T) {
	pub := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	exactUnicode := strings.Repeat("é", maxFallbackDescriptionRunes)
	longUnicode := strings.Repeat("é", maxFallbackDescriptionRunes+500)
	explicitDesc := strings.Repeat("d", maxFallbackDescriptionRunes+500)

	if got := FallbackExcerpt(exactUnicode); got != exactUnicode {
		t.Fatalf("exact %d-rune string was altered (len=%d)", maxFallbackDescriptionRunes, utf8.RuneCountInString(got))
	}
	xmlb, err := Build(Channel{Title: "Show", Link: "https://podcast.example.com"}, []*episode.Episode{
		{ID: "ep_long", Title: "Long", ScriptText: longUnicode, Status: episode.StatusReady, CreatedAt: pub.Add(2 * time.Minute)},
		{ID: "ep_exact", Title: "Exact", ScriptText: exactUnicode, Status: episode.StatusReady, CreatedAt: pub.Add(time.Minute)},
		{ID: "ep_desc", Title: "Desc", Description: explicitDesc, ScriptText: longUnicode, Status: episode.StatusReady, CreatedAt: pub},
	}, Options{BaseURL: "https://podcast.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Channel struct {
			Items []struct {
				GUID        string `xml:"guid"`
				Description string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(xmlb, &parsed); err != nil {
		t.Fatalf("xml.Unmarshal: %v", err)
	}
	if got := parsed.Channel.Items[0].Description; utf8.RuneCountInString(got) != 4000 || !strings.HasSuffix(got, "...") {
		t.Fatalf("long fallback runes=%d, want 4000, suffix=%v", utf8.RuneCountInString(got), strings.HasSuffix(got, "..."))
	}
	if parsed.Channel.Items[1].Description != exactUnicode {
		t.Fatalf("exact fallback altered")
	}
	if parsed.Channel.Items[2].Description != explicitDesc {
		t.Fatalf("explicit description truncated unexpectedly: len=%d", len(parsed.Channel.Items[2].Description))
	}

	var streamed bytes.Buffer
	if err := Write(&streamed, Channel{Title: "Show", Link: "https://podcast.example.com"}, []*episode.Episode{
		{ID: "ep_long", Title: "Long", ScriptText: longUnicode, Status: episode.StatusReady, CreatedAt: pub},
	}, ItemOptions{BaseURL: "https://podcast.example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(streamed.String(), xml.Header+"<rss ") {
		t.Fatalf("unexpected streamed prefix: %q", streamed.String()[:min(60, streamed.Len())])
	}
}
