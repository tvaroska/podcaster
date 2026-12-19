package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/episode"
)

func TestHealthz(t *testing.T) {
	_, _, h := testApp(t)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != 200 {
		t.Fatalf("status %d", rr.Code)
	}
}
func TestCreateRequiresAuth(t *testing.T) {
	_, _, h := testApp(t)
	body := `{"title":"Morning Briefing","content":"Good morning. Here are your top updates for today."}`
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", rr.Code)
	}
}
func TestCreateValidates(t *testing.T) {
	_, _, h := testApp(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(`{"title":"x","content":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-key")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
}
func TestUnknownJSONField(t *testing.T) {
	_, _, h := testApp(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(`{"title":"Morning Briefing","content":"Good morning. Here are your top updates for today.","nope":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-key")
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
}
func TestReadyzAndEndpoints(t *testing.T) {
	application, cfg, h := testApp(t)
	cfg.PublicBaseURL = "http://podcast.example.com/subpath"

	agent := func(method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer secret-key")
		h.ServeHTTP(rr, req)
		return rr
	}

	// /readyz
	readyRR := httptest.NewRecorder()
	h.ServeHTTP(readyRR, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if readyRR.Code != http.StatusOK || !strings.Contains(readyRR.Body.String(), `"status":"ready"`) {
		t.Fatalf("readyz %d %s", readyRR.Code, readyRR.Body.String())
	}

	// Cover Last-Modified and If-Modified-Since caching
	coverRR := httptest.NewRecorder()
	h.ServeHTTP(coverRR, httptest.NewRequest(http.MethodGet, "/cover.png", nil))
	lastMod := coverRR.Header().Get("Last-Modified")
	if lastMod == "" {
		t.Fatal("expected Last-Modified header on /cover.png")
	}
	imsReq := httptest.NewRequest(http.MethodGet, "/cover.png", nil)
	imsReq.Header.Set("If-Modified-Since", lastMod)
	imsRR := httptest.NewRecorder()
	h.ServeHTTP(imsRR, imsReq)
	if imsRR.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", imsRR.Code)
	}

	// Create podcast, duplicate 409, GET /v1/podcasts, GET /v1/podcasts/{id}
	rr := agent(http.MethodPost, "/v1/podcasts", `{"id":"carol","title":"Carol Show"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create carol %d %s", rr.Code, rr.Body.String())
	}
	var carol map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &carol); err != nil {
		t.Fatal(err)
	}
	subURL, _ := carol["subscribe_url"].(string)
	if !strings.HasSuffix(subURL, "@podcast.example.com/subpath/p/carol/podcast.xml") {
		t.Fatalf("subscribe_url missing base path prefix: %s", subURL)
	}

	dupRR := agent(http.MethodPost, "/v1/podcasts", `{"id":"carol","title":"Carol Show"}`)
	if dupRR.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate podcast, got %d %s", dupRR.Code, dupRR.Body.String())
	}

	listPodcastsRR := agent(http.MethodGet, "/v1/podcasts", "")
	if listPodcastsRR.Code != http.StatusOK {
		t.Fatalf("list podcasts %d %s", listPodcastsRR.Code, listPodcastsRR.Body.String())
	}
	var listedShows struct {
		Podcasts []map[string]any `json:"podcasts"`
	}
	if err := json.Unmarshal(listPodcastsRR.Body.Bytes(), &listedShows); err != nil {
		t.Fatal(err)
	}
	if len(listedShows.Podcasts) != 1 || listedShows.Podcasts[0]["id"] != "carol" {
		t.Fatalf("unexpected podcasts list: %+v", listedShows)
	}

	getPodcastRR := agent(http.MethodGet, "/v1/podcasts/carol", "")
	if getPodcastRR.Code != http.StatusOK {
		t.Fatalf("get podcast %d %s", getPodcastRR.Code, getPodcastRR.Body.String())
	}
	notFoundPodcastRR := agent(http.MethodGet, "/v1/podcasts/unknown", "")
	if notFoundPodcastRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown podcast, got %d", notFoundPodcastRR.Code)
	}

	// POST /v1/podcasts/{id}/episodes with mismatched body podcast_id -> 422
	mismatchRR := agent(http.MethodPost, "/v1/podcasts/carol/episodes", `{"title":"Valid Title","content":"Good morning Carol, this is a valid script body.","podcast_id":"bob"}`)
	if mismatchRR.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on mismatched podcast_id, got %d %s", mismatchRR.Code, mismatchRR.Body.String())
	}

	// GET /v1/episodes with only_default=true and real limit > 100 clamping (101 total episodes -> 100 returned).
	defEpRR := agent(http.MethodPost, "/v1/episodes", `{"title":"Default Ep","content":"Good morning. This episode belongs to the default feed."}`)
	if defEpRR.Code != http.StatusAccepted {
		t.Fatalf("create default ep %d %s", defEpRR.Code, defEpRR.Body.String())
	}
	carolEpRR := agent(http.MethodPost, "/v1/podcasts/carol/episodes", `{"title":"Carol Ep","content":"Good morning Carol. This episode belongs to Carol."}`)
	if carolEpRR.Code != http.StatusAccepted {
		t.Fatalf("create carol ep %d %s", carolEpRR.Code, carolEpRR.Body.String())
	}
	seedBase := time.Now().UTC().Add(-2 * time.Hour)
	for i := 0; i < 99; i++ {
		if err := application.Store.Create(t.Context(), &episode.Episode{
			ID:         fmt.Sprintf("ep_clamp_%03d", i),
			PodcastID:  "carol",
			Title:      fmt.Sprintf("Carol Bulk %03d", i),
			ScriptText: "Bulk episode to exercise limit clamping past 100.",
			Status:     episode.StatusPending,
			CreatedAt:  seedBase.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("seed clamp episode %d: %v", i, err)
		}
	}

	allEpsRR := agent(http.MethodGet, "/v1/episodes?limit=500", "")
	if allEpsRR.Code != http.StatusOK {
		t.Fatalf("list all episodes %d %s", allEpsRR.Code, allEpsRR.Body.String())
	}
	var allEps struct {
		Episodes []map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(allEpsRR.Body.Bytes(), &allEps); err != nil {
		t.Fatal(err)
	}
	if len(allEps.Episodes) != 100 {
		t.Fatalf("expected limit=500 to clamp 101 episodes to 100, got %d", len(allEps.Episodes))
	}

	defOnlyRR := agent(http.MethodGet, "/v1/episodes?only_default=true", "")
	if defOnlyRR.Code != http.StatusOK {
		t.Fatalf("list only_default episodes %d %s", defOnlyRR.Code, defOnlyRR.Body.String())
	}
	var defEps struct {
		Episodes []map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(defOnlyRR.Body.Bytes(), &defEps); err != nil {
		t.Fatal(err)
	}
	if len(defEps.Episodes) != 1 || defEps.Episodes[0]["title"] != "Default Ep" {
		t.Fatalf("expected only Default Ep, got %+v", defEps.Episodes)
	}

	// requirePodcastFeed returns 500 without WWW-Authenticate on transient store errors
	origStore := application.Store
	application.Store = &failingPodcastStore{Store: origStore, getPodcastErr: io.ErrUnexpectedEOF}
	defer func() { application.Store = origStore }()

	errFeedReq := httptest.NewRequest(http.MethodGet, "/p/carol/podcast.xml", nil)
	errFeedRR := httptest.NewRecorder()
	h.ServeHTTP(errFeedRR, errFeedReq)
	if errFeedRR.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on transient DB error, got %d", errFeedRR.Code)
	}
	if errFeedRR.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("unexpected WWW-Authenticate header on 500: %q", errFeedRR.Header().Get("WWW-Authenticate"))
	}
}
func TestPodcastAndEpisodeMetadataUpdatesAndChapters(t *testing.T) {
	_, cfg, h := testApp(t)
	cfg.AdminAPIKey = "super-admin-key"
	cfg.AgentAPIKey = "default-submit-key"

	callWithKey := func(key, method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		h.ServeHTTP(rr, req)
		return rr
	}

	// Create podcast with custom image_url
	createRR := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts", `{
		"id":"alice",
		"title":"Alice Briefing",
		"description":"Initial description",
		"author":"Initial Author",
		"image_url":"https://example.com/alice-v1.png"
	}`)
	if createRR.Code != http.StatusCreated {
		t.Fatalf("create alice: %d %s", createRR.Code, createRR.Body.String())
	}
	var alice map[string]any
	if err := json.Unmarshal(createRR.Body.Bytes(), &alice); err != nil {
		t.Fatal(err)
	}
	if alice["image_url"] != "https://example.com/alice-v1.png" {
		t.Fatalf("expected image_url on create, got %+v", alice)
	}
	aliceSubmitKey, _ := alice["submit_key"].(string)
	aliceTok, _ := alice["token"].(string)

	// Create bob for cross-show tests
	bobRR := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts", `{"id":"bob","title":"Bob Show"}`)
	if bobRR.Code != http.StatusCreated {
		t.Fatalf("create bob: %d %s", bobRR.Code, bobRR.Body.String())
	}
	var bob map[string]any
	_ = json.Unmarshal(bobRR.Body.Bytes(), &bob)
	bobTok, _ := bob["token"].(string)

	// PATCH /v1/podcasts/alice using alice's submit_key
	patchShowRR := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/podcasts/alice", `{
		"title":"Alice Executive Briefing",
		"description":"Updated description for Alice",
		"author":"Alice AI",
		"image_url":"https://example.com/alice-v2.png"
	}`)
	if patchShowRR.Code != http.StatusOK {
		t.Fatalf("patch alice: %d %s", patchShowRR.Code, patchShowRR.Body.String())
	}
	var updatedAlice map[string]any
	if err := json.Unmarshal(patchShowRR.Body.Bytes(), &updatedAlice); err != nil {
		t.Fatal(err)
	}
	if updatedAlice["title"] != "Alice Executive Briefing" ||
		updatedAlice["description"] != "Updated description for Alice" ||
		updatedAlice["author"] != "Alice AI" ||
		updatedAlice["image_url"] != "https://example.com/alice-v2.png" {
		t.Fatalf("unexpected updated podcast: %+v", updatedAlice)
	}

	// Authorization and error checks on PATCH /v1/podcasts/{id}
	if rr := callWithKey("default-submit-key", http.MethodPatch, "/v1/podcasts/alice", `{"title":"No"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key updates alice, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/podcasts/bob", `{"title":"No"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice updates bob, got %d", rr.Code)
	}
	if rr := callWithKey("super-admin-key", http.MethodPatch, "/v1/podcasts/unknown", `{"title":"No"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown podcast update, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/podcasts/alice", `{"image_url":"ftp://bad"}`); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on bad image_url, got %d %s", rr.Code, rr.Body.String())
	}

	// Publish episode with description, image_url, and chapters
	epRR := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/alice/episodes", `{
		"title":"Morning Episode",
		"content":"Good morning Alice. Here is the full spoken transcript for today.",
		"description":"Initial show notes.",
		"category":"Tech",
		"image_url":"https://example.com/ep-v1.png",
		"chapters":[
			{"start_seconds":0,"title":"Intro","url":"https://example.com/intro","image_url":"https://example.com/intro.png"},
			{"start_seconds":30,"title":"Deep Dive"}
		]
	}`)
	if epRR.Code != http.StatusAccepted {
		t.Fatalf("create episode: %d %s", epRR.Code, epRR.Body.String())
	}
	var createdEp struct {
		EpisodeID string `json:"episode_id"`
	}
	_ = json.Unmarshal(epRR.Body.Bytes(), &createdEp)

	// Wait for READY
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes/"+createdEp.EpisodeID, "")
		var got map[string]any
		_ = json.Unmarshal(gr.Body.Bytes(), &got)
		if got["status"] == "READY" {
			break
		}
		if got["status"] == "FAILED" {
			t.Fatalf("episode failed: %v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// PATCH /v1/episodes/{id}
	patchEpRR := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/episodes/"+createdEp.EpisodeID, `{
		"title":"Morning Episode (Updated)",
		"description":"Updated episode show notes.",
		"category":"AI News",
		"image_url":"https://example.com/ep-v2.png",
		"chapters":[
			{"start_seconds":0,"title":"Welcome","url":"https://example.com/welcome","image_url":"https://example.com/welcome.png"},
			{"start_seconds":75,"title":"Main Story"}
		]
	}`)
	if patchEpRR.Code != http.StatusOK {
		t.Fatalf("patch episode: %d %s", patchEpRR.Code, patchEpRR.Body.String())
	}
	var updatedEp map[string]any
	if err := json.Unmarshal(patchEpRR.Body.Bytes(), &updatedEp); err != nil {
		t.Fatal(err)
	}
	if updatedEp["title"] != "Morning Episode (Updated)" ||
		updatedEp["description"] != "Updated episode show notes." ||
		updatedEp["category"] != "AI News" ||
		updatedEp["image_url"] != "https://example.com/ep-v2.png" {
		t.Fatalf("unexpected updated episode: %+v", updatedEp)
	}
	chaps, _ := updatedEp["chapters"].([]any)
	if len(chaps) != 2 {
		t.Fatalf("expected 2 chapters in response, got %+v", updatedEp["chapters"])
	}

	// Authorization and error checks on PATCH /v1/episodes/{id}
	if rr := callWithKey("default-submit-key", http.MethodPatch, "/v1/episodes/"+createdEp.EpisodeID, `{"title":"No"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key updates alice episode, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/episodes/ep_unknown", `{"title":"No"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown episode update, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/episodes/"+createdEp.EpisodeID, `{"title":""}`); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on empty title update, got %d", rr.Code)
	}

	// Verify RSS feed /p/alice/podcast.xml includes updated show & episode metadata and chapters
	feedRR := httptest.NewRecorder()
	h.ServeHTTP(feedRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+aliceTok, nil))
	if feedRR.Code != http.StatusOK {
		t.Fatalf("alice feed: %d %s", feedRR.Code, feedRR.Body.String())
	}
	feedXML := feedRR.Body.String()
	for _, want := range []string{
		`<title>Alice Executive Briefing</title>`,
		`<itunes:image href="https://example.com/alice-v2.png"></itunes:image>`,
		`<title>Morning Episode (Updated)</title>`,
		`Updated episode show notes.`,
		`<itunes:image href="https://example.com/ep-v2.png"></itunes:image>`,
		`<psc:chapters version="1.2">`,
		`<psc:chapter start="00:00:00" title="Welcome" href="https://example.com/welcome" image="https://example.com/welcome.png"></psc:chapter>`,
		`<psc:chapter start="00:01:15" title="Main Story"></psc:chapter>`,
		`<podcast:chapters url="http://podcast.example.com/p/alice/episodes/` + createdEp.EpisodeID + `/chapters.json?token=` + aliceTok + `" type="application/json+chapters"></podcast:chapters>`,
	} {
		if !strings.Contains(feedXML, want) {
			t.Fatalf("feed missing %q:\n%s", want, feedXML)
		}
	}

	// Verify GET /p/alice/episodes/{ep}/chapters.json and cross-show isolation
	chapRR := httptest.NewRecorder()
	h.ServeHTTP(chapRR, httptest.NewRequest(http.MethodGet, "/p/alice/episodes/"+createdEp.EpisodeID+"/chapters.json?token="+aliceTok, nil))
	if chapRR.Code != http.StatusOK {
		t.Fatalf("alice chapters.json: %d %s", chapRR.Code, chapRR.Body.String())
	}
	if ct := chapRR.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json+chapters") {
		t.Fatalf("unexpected chapters content-type: %s", ct)
	}
	var chapDoc struct {
		Version  string `json:"version"`
		Chapters []struct {
			StartTime float64 `json:"startTime"`
			Title     string  `json:"title"`
			URL       string  `json:"url"`
			Img       string  `json:"img"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal(chapRR.Body.Bytes(), &chapDoc); err != nil {
		t.Fatal(err)
	}
	if chapDoc.Version != "1.2.0" || len(chapDoc.Chapters) != 2 || chapDoc.Chapters[0].Title != "Welcome" || chapDoc.Chapters[1].StartTime != 75 {
		t.Fatalf("unexpected chapters.json payload: %+v", chapDoc)
	}

	// Default /episodes/{id}/chapters.json must 404 for alice's episode
	defChapRR := httptest.NewRecorder()
	h.ServeHTTP(defChapRR, httptest.NewRequest(http.MethodGet, "/episodes/"+createdEp.EpisodeID+"/chapters.json?token=feed-token", nil))
	if defChapRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on default chapters endpoint for alice episode, got %d", defChapRR.Code)
	}

	// Bob's /p/bob/episodes/{ep}/chapters.json must 404 for alice's episode
	bobChapRR := httptest.NewRecorder()
	h.ServeHTTP(bobChapRR, httptest.NewRequest(http.MethodGet, "/p/bob/episodes/"+createdEp.EpisodeID+"/chapters.json?token="+bobTok, nil))
	if bobChapRR.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on bob chapters endpoint for alice episode, got %d", bobChapRR.Code)
	}
}
