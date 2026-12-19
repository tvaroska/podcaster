package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/storage"
)

func TestCreateAndFeed(t *testing.T) {
	_, _, h := testApp(t)
	rr := httptest.NewRecorder()
	payload := `{"title":"Morning Briefing - Sept 26, 2026","content":"Good morning. Here are your top updates for today. Markets opened mixed.","category":"Daily Briefing"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-key")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
	var created struct {
		EpisodeID string `json:"episode_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Status != "QUEUED" || !strings.HasPrefix(created.EpisodeID, "ep_") {
		t.Fatalf("created %+v", created)
	}

	deadline := time.Now().Add(10 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		gr := httptest.NewRecorder()
		greq := httptest.NewRequest(http.MethodGet, "/v1/episodes/"+created.EpisodeID, nil)
		greq.Header.Set("Authorization", "Bearer secret-key")
		h.ServeHTTP(gr, greq)
		if gr.Code != 200 {
			t.Fatalf("get status %d %s", gr.Code, gr.Body.String())
		}
		var got map[string]any
		_ = json.Unmarshal(gr.Body.Bytes(), &got)
		status, _ = got["status"].(string)
		if status == "READY" {
			break
		}
		if status == "FAILED" {
			t.Fatalf("episode failed: %v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if status != "READY" {
		t.Fatalf("never became READY, last status %s", status)
	}

	feedReq := httptest.NewRequest(http.MethodGet, "/podcast.xml", nil)
	feedReq.SetBasicAuth("podcast", "s3cret")
	feedRR := httptest.NewRecorder()
	h.ServeHTTP(feedRR, feedReq)
	if feedRR.Code != 200 {
		t.Fatalf("feed %d %s", feedRR.Code, feedRR.Body.String())
	}
	xml := feedRR.Body.String()
	if !strings.Contains(xml, created.EpisodeID) {
		t.Fatalf("feed missing episode:\n%s", xml)
	}
	if !strings.Contains(xml, "audio/"+created.EpisodeID+".mp3?token=feed-token") {
		t.Fatalf("enclosure missing token:\n%s", xml)
	}
	if !strings.Contains(xml, "<itunes:block>yes</itunes:block>") {
		t.Fatal("expected itunes:block")
	}

	bad := httptest.NewRecorder()
	h.ServeHTTP(bad, httptest.NewRequest(http.MethodGet, "/podcast.xml", nil))
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("unauth feed %d", bad.Code)
	}

	audioReq := httptest.NewRequest(http.MethodGet, "/audio/"+created.EpisodeID+".mp3?token=feed-token", nil)
	audioRR := httptest.NewRecorder()
	h.ServeHTTP(audioRR, audioReq)
	if audioRR.Code != 200 {
		t.Fatalf("audio %d %s", audioRR.Code, audioRR.Body.String())
	}
	if ct := audioRR.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("content-type %s", ct)
	}
	if audioRR.Body.Len() < 100 {
		t.Fatalf("tiny audio %d", audioRR.Body.Len())
	}

	coverRR := httptest.NewRecorder()
	h.ServeHTTP(coverRR, httptest.NewRequest(http.MethodGet, "/cover.png", nil))
	if coverRR.Code != 200 || coverRR.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("cover %d %s", coverRR.Code, coverRR.Header().Get("Content-Type"))
	}
}
func TestParseAudioFile(t *testing.T) {
	id, ok := parseAudioFile("ep_abc.mp3")
	if !ok || id != "ep_abc" {
		t.Fatalf("%s %v", id, ok)
	}
	if _, ok := parseAudioFile("../x.mp3"); ok {
		t.Fatal("traversal")
	}
	if _, ok := parseAudioFile("ep_abc.txt"); ok {
		t.Fatal("bad ext")
	}
}
func TestCoverGenerate(t *testing.T) {
	b := sharedTestCover()
	if len(b) < 100 || !bytes.Equal(b[:8], []byte{137, 80, 78, 71, 13, 10, 26, 10}) {
		t.Fatalf("not a png (%d bytes)", len(b))
	}
}

type mockSignedStorage struct {
	storage.Storage
	signedURL string
	lastOpts  storage.SignedURLOptions
}

func (m *mockSignedStorage) SignedURL(ctx context.Context, key string, opts storage.SignedURLOptions) (string, error) {
	m.lastOpts = opts
	return m.signedURL, nil
}
func TestAudioSignedURLRedirect(t *testing.T) {
	app, _, h := testApp(t)
	// Seed a ready episode
	ep := &episode.Episode{
		ID:        "ep_signed",
		Title:     "Signed Test",
		Status:    episode.StatusReady,
		AudioURI:  "audio/ep_signed.mp3",
		CreatedAt: time.Now().UTC(),
	}
	if err := app.Store.Create(t.Context(), ep); err != nil {
		t.Fatal(err)
	}

	mockBlob := &mockSignedStorage{
		Storage:   app.Storage,
		signedURL: "https://storage.googleapis.com/test-bucket/audio/ep_signed.mp3?signature=xyz",
	}
	app.Storage = mockBlob

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/audio/ep_signed.mp3?token=feed-token", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusTemporaryRedirect {
			t.Fatalf("%s: expected status 307, got %d", method, rr.Code)
		}
		loc := rr.Header().Get("Location")
		if loc != "https://storage.googleapis.com/test-bucket/audio/ep_signed.mp3?signature=xyz" {
			t.Fatalf("%s: unexpected redirect location: %s", method, loc)
		}
		if mockBlob.lastOpts.Method != method {
			t.Fatalf("%s: expected SignedURL method %q, got %q", method, method, mockBlob.lastOpts.Method)
		}
	}
}
func TestInlineCoverEndToEnd(t *testing.T) {
	_, _, h := testApp(t)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer secret-key")
		h.ServeHTTP(rr, req)
		return rr
	}

	podPNG1, podURI1 := makeInlinePNG(t, color.RGBA{R: 200, G: 20, B: 40, A: 255})
	podPNG2, podURI2 := makeInlinePNG(t, color.RGBA{R: 20, G: 200, B: 40, A: 255})
	epPNG1, epURI1 := makeInlinePNG(t, color.RGBA{R: 40, G: 60, B: 220, A: 255})
	epPNG2, epURI2 := makeInlinePNG(t, color.RGBA{R: 220, G: 180, B: 20, A: 255})

	// POST /v1/podcasts with inline data URI
	createPodRR := call(http.MethodPost, "/v1/podcasts", `{"id":"alice","title":"Alice Inline Show","image_url":"`+podURI1+`"}`)
	if createPodRR.Code != http.StatusCreated {
		t.Fatalf("create alice: %d %s", createPodRR.Code, createPodRR.Body.String())
	}
	var alice map[string]any
	if err := json.Unmarshal(createPodRR.Body.Bytes(), &alice); err != nil {
		t.Fatal(err)
	}
	if alice["image_url"] != "http://podcast.example.com/p/alice/cover.png" {
		t.Fatalf("expected rewritten podcast image_url, got %v", alice["image_url"])
	}
	aliceTok, _ := alice["token"].(string)

	// GET /p/alice/cover.png serves exact podPNG1 bytes
	coverRR := httptest.NewRecorder()
	h.ServeHTTP(coverRR, httptest.NewRequest(http.MethodGet, "/p/alice/cover.png", nil))
	if coverRR.Code != http.StatusOK || !bytes.Equal(coverRR.Body.Bytes(), podPNG1) {
		t.Fatalf("GET /p/alice/cover.png status=%d len=%d want=%d", coverRR.Code, coverRR.Body.Len(), len(podPNG1))
	}

	// PATCH /v1/podcasts/alice with updated inline data URI
	patchPodRR := call(http.MethodPatch, "/v1/podcasts/alice", `{"image_url":"`+podURI2+`"}`)
	if patchPodRR.Code != http.StatusOK {
		t.Fatalf("patch alice: %d %s", patchPodRR.Code, patchPodRR.Body.String())
	}
	coverRR2 := httptest.NewRecorder()
	h.ServeHTTP(coverRR2, httptest.NewRequest(http.MethodGet, "/p/alice/cover.png", nil))
	if coverRR2.Code != http.StatusOK || !bytes.Equal(coverRR2.Body.Bytes(), podPNG2) {
		t.Fatalf("GET /p/alice/cover.png after patch status=%d bytes mismatch", coverRR2.Code)
	}

	// POST /v1/episodes for alice with inline data URI
	createEpRR := call(http.MethodPost, "/v1/episodes", `{"title":"Inline Art Episode","content":"Good morning Alice. This episode has an inline PNG cover.","podcast_id":"alice","image_url":"`+epURI1+`"}`)
	if createEpRR.Code != http.StatusAccepted {
		t.Fatalf("create episode: %d %s", createEpRR.Code, createEpRR.Body.String())
	}
	var createdEp struct {
		EpisodeID string `json:"episode_id"`
	}
	if err := json.Unmarshal(createEpRR.Body.Bytes(), &createdEp); err != nil {
		t.Fatal(err)
	}

	wantEpCoverURL := "http://podcast.example.com/p/alice/episodes/" + createdEp.EpisodeID + "/cover.png"

	// Wait for READY
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gr := call(http.MethodGet, "/v1/episodes/"+createdEp.EpisodeID, "")
		var got map[string]any
		_ = json.Unmarshal(gr.Body.Bytes(), &got)
		if got["image_url"] != wantEpCoverURL {
			t.Fatalf("expected episode image_url %q, got %v", wantEpCoverURL, got["image_url"])
		}
		if got["status"] == "READY" {
			break
		}
		if got["status"] == "FAILED" {
			t.Fatalf("episode failed: %v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// GET /p/alice/episodes/{ep}/cover.png serves exact epPNG1 bytes
	epCoverRR := httptest.NewRecorder()
	h.ServeHTTP(epCoverRR, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+createdEp.EpisodeID+"/cover.png", nil))
	if epCoverRR.Code != http.StatusOK || !bytes.Equal(epCoverRR.Body.Bytes(), epPNG1) {
		t.Fatalf("GET /p/alice/episodes/%s/cover.png status=%d bytes mismatch", createdEp.EpisodeID, epCoverRR.Code)
	}

	// Default /episodes/{ep}/cover.png and wrong-show /p/bob/episodes/{ep}/cover.png must 404
	wrongDefRR := httptest.NewRecorder()
	h.ServeHTTP(wrongDefRR, httptest.NewRequest(http.MethodGet, "/episodes/"+createdEp.EpisodeID+"/cover.png", nil))
	if wrongDefRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on default episode cover route for alice episode, got %d", wrongDefRR.Code)
	}
	wrongShowRR := httptest.NewRecorder()
	h.ServeHTTP(wrongShowRR, httptest.NewRequest(http.MethodGet, "/p/bob/episodes/"+createdEp.EpisodeID+"/cover.png", nil))
	if wrongShowRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on wrong show episode cover route, got %d", wrongShowRR.Code)
	}

	// PATCH /v1/episodes/{id} with new inline data URI
	patchEpRR := call(http.MethodPatch, "/v1/episodes/"+createdEp.EpisodeID, `{"image_url":"`+epURI2+`"}`)
	if patchEpRR.Code != http.StatusOK {
		t.Fatalf("patch episode: %d %s", patchEpRR.Code, patchEpRR.Body.String())
	}
	epCoverRR2 := httptest.NewRecorder()
	h.ServeHTTP(epCoverRR2, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+createdEp.EpisodeID+"/cover.png", nil))
	if epCoverRR2.Code != http.StatusOK || !bytes.Equal(epCoverRR2.Body.Bytes(), epPNG2) {
		t.Fatalf("GET /p/alice/episodes/%s/cover.png after patch status=%d bytes mismatch", createdEp.EpisodeID, epCoverRR2.Code)
	}

	// Verify RSS feed <itunes:image> has HTTP URLs (never raw data: URIs)
	feedRR := httptest.NewRecorder()
	h.ServeHTTP(feedRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+aliceTok, nil))
	if feedRR.Code != http.StatusOK {
		t.Fatalf("alice feed: %d %s", feedRR.Code, feedRR.Body.String())
	}
	feedXML := feedRR.Body.String()
	if strings.Contains(feedXML, "data:image/") {
		t.Fatalf("RSS XML must not contain raw data:image/ URI:\n%s", feedXML)
	}
	if !strings.Contains(feedXML, `<itunes:image href="http://podcast.example.com/p/alice/cover.png"></itunes:image>`) {
		t.Fatalf("RSS XML missing hosted podcast cover URL:\n%s", feedXML)
	}
	if !strings.Contains(feedXML, `<itunes:image href="`+wantEpCoverURL+`"></itunes:image>`) {
		t.Fatalf("RSS XML missing hosted episode cover URL:\n%s", feedXML)
	}
}
func TestPodcastXMLPreservesRequestOrderWhenWorkersFinishOutOfOrder(t *testing.T) {
	application, _, h := testApp(t)
	ctx := t.Context()

	createRR := httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/v1/podcasts", strings.NewReader(`{"id":"alice","title":"Alice Flight Prep"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("Authorization", "Bearer secret-key")
	h.ServeHTTP(createRR, createReq)
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create alice: %d %s", createRR.Code, createRR.Body.String())
	}
	var alice map[string]any
	if err := json.Unmarshal(createRR.Body.Bytes(), &alice); err != nil {
		t.Fatal(err)
	}
	aliceTok, _ := alice["token"].(string)

	c1 := time.Date(2026, 12, 3, 17, 48, 53, 0, time.UTC)
	p1 := time.Date(2026, 12, 3, 17, 59, 58, 0, time.UTC)
	c2 := time.Date(2026, 12, 3, 17, 49, 15, 0, time.UTC)
	p2 := time.Date(2026, 12, 3, 18, 0, 17, 0, time.UTC)
	c3 := time.Date(2026, 12, 3, 17, 49, 37, 0, time.UTC)
	p3 := time.Date(2026, 12, 3, 17, 59, 9, 0, time.UTC)

	seed := []*episode.Episode{
		{ID: "ep_p1", PodcastID: "alice", Title: "Part 1", ScriptText: "Part one.", Status: episode.StatusReady, CreatedAt: c1, PublishedAt: &p1},
		{ID: "ep_p2", PodcastID: "alice", Title: "Part 2", ScriptText: "Part two.", Status: episode.StatusReady, CreatedAt: c2, PublishedAt: &p2},
		{ID: "ep_p3", PodcastID: "alice", Title: "Part 3", ScriptText: "Part three.", Status: episode.StatusReady, CreatedAt: c3, PublishedAt: &p3},
	}
	for _, ep := range seed {
		if err := application.Store.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	feedRR := httptest.NewRecorder()
	h.ServeHTTP(feedRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+aliceTok, nil))
	if feedRR.Code != http.StatusOK {
		t.Fatalf("alice feed: %d %s", feedRR.Code, feedRR.Body.String())
	}

	var doc struct {
		Channel struct {
			LastBuildDate string `xml:"lastBuildDate"`
			Items         []struct {
				GUID    string `xml:"guid"`
				PubDate string `xml:"pubDate"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(feedRR.Body.Bytes(), &doc); err != nil {
		t.Fatalf("xml.Unmarshal: %v\n%s", err, feedRR.Body.String())
	}
	if len(doc.Channel.Items) != 3 {
		t.Fatalf("got %d items, want 3", len(doc.Channel.Items))
	}
	wantGUIDs := []string{"ep_p3", "ep_p2", "ep_p1"}
	wantPubs := []string{
		c3.Format(time.RFC1123Z),
		c2.Format(time.RFC1123Z),
		c1.Format(time.RFC1123Z),
	}
	for i, it := range doc.Channel.Items {
		if it.GUID != wantGUIDs[i] || it.PubDate != wantPubs[i] {
			t.Errorf("item[%d] = (%s, %q), want (%s, %q)", i, it.GUID, it.PubDate, wantGUIDs[i], wantPubs[i])
		}
	}
	if doc.Channel.LastBuildDate != p2.Format(time.RFC1123Z) {
		t.Fatalf("lastBuildDate = %q, want %q", doc.Channel.LastBuildDate, p2.Format(time.RFC1123Z))
	}
}
func TestFeedListsEveryReadyEpisode(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	show, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice Archive"})
	if err != nil {
		t.Fatal(err)
	}
	const total = 105
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < total; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		ep := &episode.Episode{
			ID:          fmt.Sprintf("ep_feed_%03d", i),
			PodcastID:   "alice",
			Title:       fmt.Sprintf("Episode %03d", i),
			ScriptText:  "Hello.",
			Status:      episode.StatusReady,
			AudioURI:    fmt.Sprintf("audio/ep_feed_%03d.mp3", i),
			ContentType: "audio/mpeg",
			CreatedAt:   ts,
			PublishedAt: &ts,
		}
		if err := application.Store.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+show.Token, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("feed status %d: %s", rr.Code, rr.Body.String())
	}
	var doc struct {
		Channel struct {
			Items []struct {
				GUID string `xml:"guid"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(rr.Body.Bytes(), &doc); err != nil {
		t.Fatalf("xml.Unmarshal: %v", err)
	}
	if len(doc.Channel.Items) != total {
		t.Fatalf("feed returned %d items, want %d", len(doc.Channel.Items), total)
	}
	if doc.Channel.Items[0].GUID != "ep_feed_104" || doc.Channel.Items[total-1].GUID != "ep_feed_000" {
		t.Fatalf("unexpected feed ends: first=%s last=%s", doc.Channel.Items[0].GUID, doc.Channel.Items[total-1].GUID)
	}
}

type errorOpenStorage struct {
	storage.Storage
	openErr error
}

func (s *errorOpenStorage) Open(ctx context.Context, key string) (storage.Object, error) {
	if s.openErr != nil {
		return nil, s.openErr
	}
	return s.Storage.Open(ctx, key)
}
func TestCoverStorageErrorIsNot200(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice"}); err != nil {
		t.Fatal(err)
	}
	ep := &episode.Episode{ID: "ep_cov_err", PodcastID: "alice", Title: "Ep", ScriptText: "x", Status: episode.StatusReady, CreatedAt: time.Now().UTC()}
	if err := application.Store.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	orig := application.Storage
	defer func() { application.Storage = orig }()

	// Missing object (ErrNotFound) still falls back to built-in default cover (200).
	application.Storage = &errorOpenStorage{Storage: orig, openErr: storage.ErrNotFound}
	for _, path := range []string{"/p/alice/cover.png", "/p/alice/episodes/ep_cov_err/cover.png"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s on ErrNotFound: got %d, want 200", path, rr.Code)
		}
	}

	// Non-NotFound storage error must return 503 with Cache-Control: no-store.
	application.Storage = &errorOpenStorage{Storage: orig, openErr: errors.New("gcs backend timeout")}
	for _, path := range []string{"/p/alice/cover.png", "/p/alice/episodes/ep_cov_err/cover.png"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s on storage error: got %d, want 503", path, rr.Code)
		}
		if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("%s on storage error: Cache-Control=%q, want no-store", path, cc)
		}
	}
}

type trackingCoverObject struct {
	*bytes.Reader
	meta      storage.ObjectMeta
	bytesRead int64
}

func (o *trackingCoverObject) Read(p []byte) (int, error) {
	n, err := o.Reader.Read(p)
	o.bytesRead += int64(n)
	return n, err
}
func (o *trackingCoverObject) Close() error             { return nil }
func (o *trackingCoverObject) Stat() storage.ObjectMeta { return o.meta }

type trackingCoverStorage struct {
	storage.Storage
	data []byte
	last *trackingCoverObject
}

func (s *trackingCoverStorage) Open(_ context.Context, key string) (storage.Object, error) {
	o := &trackingCoverObject{
		Reader: bytes.NewReader(s.data),
		meta: storage.ObjectMeta{
			Key:          key,
			Size:         int64(len(s.data)),
			ContentType:  "image/png",
			LastModified: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	s.last = o
	return o, nil
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlineSet bool
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.deadlineSet = !t.IsZero()
	return nil
}
func TestCoverRequestDoesNotBufferObject(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	big := make([]byte, 2<<20) // 2 MiB synthetic PNG body
	copy(big, []byte{137, 80, 78, 71, 13, 10, 26, 10})
	ts := &trackingCoverStorage{Storage: application.Storage, data: big}
	application.Storage = ts

	// HEAD must not read object bytes at all and must set write deadline.
	headRW := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(headRW, httptest.NewRequest(http.MethodHead, "/p/alice/cover.png", nil))
	if headRW.Code != http.StatusOK {
		t.Fatalf("HEAD cover status=%d", headRW.Code)
	}
	if ts.last == nil || ts.last.bytesRead != 0 {
		t.Fatalf("expected HEAD to read 0 bytes, read %d", ts.last.bytesRead)
	}
	if !headRW.deadlineSet {
		t.Fatal("expected write deadline to be set on cover route")
	}

	// Range GET must stream only the requested window, not buffer the full 2 MiB object.
	rangeRW := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/p/alice/cover.png", nil)
	req.Header.Set("Range", "bytes=0-127")
	h.ServeHTTP(rangeRW, req)
	if rangeRW.Code != http.StatusPartialContent || rangeRW.Body.Len() != 128 {
		t.Fatalf("Range cover status=%d len=%d", rangeRW.Code, rangeRW.Body.Len())
	}
	if ts.last.bytesRead > 1024 {
		t.Fatalf("expected streaming range read (<=1024 bytes), got %d bytes", ts.last.bytesRead)
	}
	if !rangeRW.deadlineSet {
		t.Fatal("expected write deadline to be set on Range cover route")
	}
}
func TestClearedCoverAndUnreadyChapters(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	call := func(method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer secret-key")
		h.ServeHTTP(rr, req)
		return rr
	}

	podPNG, podURI := makeInlinePNG(t, color.RGBA{R: 180, G: 30, B: 30, A: 255})
	epPNG, epURI := makeInlinePNG(t, color.RGBA{R: 30, G: 30, B: 180, A: 255})

	createPodRR := call(http.MethodPost, "/v1/podcasts", `{"id":"alice","title":"Alice","image_url":"`+podURI+`"}`)
	if createPodRR.Code != http.StatusCreated {
		t.Fatalf("create alice: %d %s", createPodRR.Code, createPodRR.Body.String())
	}
	var alice map[string]any
	_ = json.Unmarshal(createPodRR.Body.Bytes(), &alice)
	aliceTok, _ := alice["token"].(string)

	ep, err := application.CreateEpisode(ctx, episode.CreateInput{
		Title:     "Alice Ep",
		Content:   "Good morning Alice. Inline cover clear check.",
		PodcastID: "alice",
		ImageURL:  epURI,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify inline covers serve before clearing.
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/p/alice/cover.png", nil))
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), podPNG) {
		t.Fatalf("expected inline podcast cover before clear, status=%d", rr.Code)
	}
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+ep.ID+"/cover.png", nil))
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), epPNG) {
		t.Fatalf("expected inline episode cover before clear, status=%d", rr.Code)
	}

	// Clearing episode cover falls back to show cover; clearing show cover falls back to built-in default cover.
	if patchRR := call(http.MethodPatch, "/v1/episodes/"+ep.ID, `{"image_url":""}`); patchRR.Code != http.StatusOK {
		t.Fatalf("clear episode cover: %d %s", patchRR.Code, patchRR.Body.String())
	}
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+ep.ID+"/cover.png", nil))
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), podPNG) {
		t.Fatalf("expected cleared episode cover to fall back to show cover, status=%d", rr.Code)
	}

	if patchRR := call(http.MethodPatch, "/v1/podcasts/alice", `{"image_url":""}`); patchRR.Code != http.StatusOK {
		t.Fatalf("clear podcast cover: %d %s", patchRR.Code, patchRR.Body.String())
	}
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/p/alice/cover.png", nil))
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), sharedTestCover()) {
		t.Fatalf("expected cleared podcast cover to fall back to default cover, status=%d", rr.Code)
	}

	// chapters.json must 404 until episode is READY.
	now := time.Now().UTC()
	for _, st := range []episode.Status{episode.StatusPending, episode.StatusProcessing, episode.StatusFailed} {
		id := "ep_chap_" + strings.ToLower(string(st))
		seed := &episode.Episode{
			ID:         id,
			PodcastID:  "alice",
			Title:      "Unready",
			ScriptText: "x",
			Status:     st,
			Chapters:   []episode.Chapter{{StartSeconds: 0, Title: "Intro"}},
			CreatedAt:  now,
		}
		if err := application.Store.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}
		crr := httptest.NewRecorder()
		h.ServeHTTP(crr, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+id+"/chapters.json?token="+aliceTok, nil))
		if crr.Code != http.StatusNotFound {
			t.Fatalf("chapters.json for %s episode: got %d, want 404", st, crr.Code)
		}
	}
	readyEp := &episode.Episode{
		ID:         "ep_chap_ready",
		PodcastID:  "alice",
		Title:      "Ready",
		ScriptText: "x",
		Status:     episode.StatusReady,
		Chapters:   []episode.Chapter{{StartSeconds: 0, Title: "Intro"}},
		CreatedAt:  now,
	}
	if err := application.Store.Create(ctx, readyEp); err != nil {
		t.Fatal(err)
	}
	crr := httptest.NewRecorder()
	h.ServeHTTP(crr, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/ep_chap_ready/chapters.json?token="+aliceTok, nil))
	if crr.Code != http.StatusOK {
		t.Fatalf("chapters.json for READY episode: got %d, want 200", crr.Code)
	}
}
