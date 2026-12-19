package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPerUserPodcastIsolation(t *testing.T) {
	_, _, h := testApp(t)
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

	rr := agent(http.MethodPost, "/v1/podcasts", `{"id":"alice","title":"Alice Briefing"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create alice %d %s", rr.Code, rr.Body.String())
	}
	var alice map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &alice); err != nil {
		t.Fatal(err)
	}
	rr = agent(http.MethodPost, "/v1/podcasts", `{"id":"bob","title":"Bob Briefing"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create bob %d %s", rr.Code, rr.Body.String())
	}
	var bob map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &bob)

	payload := `{"title":"Hello Alice","content":"Good morning Alice. This is your private briefing for today."}`
	rr = agent(http.MethodPost, "/v1/podcasts/alice/episodes", payload)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("ep alice %d %s", rr.Code, rr.Body.String())
	}
	var created struct {
		EpisodeID string `json:"episode_id"`
		PodcastID string `json:"podcast_id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	if created.PodcastID != "alice" {
		t.Fatalf("podcast_id %q", created.PodcastID)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		gr := agent(http.MethodGet, "/v1/episodes/"+created.EpisodeID, "")
		var got map[string]any
		_ = json.Unmarshal(gr.Body.Bytes(), &got)
		if got["status"] == "READY" {
			break
		}
		if got["status"] == "FAILED" {
			t.Fatalf("failed %v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}

	aliceUser, _ := alice["username"].(string)
	alicePass, _ := alice["password"].(string)
	aliceTok, _ := alice["token"].(string)
	bobUser, _ := bob["username"].(string)
	bobPass, _ := bob["password"].(string)

	feedReq := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	feedReq.SetBasicAuth(aliceUser, alicePass)
	feedRR := httptest.NewRecorder()
	h.ServeHTTP(feedRR, feedReq)
	if feedRR.Code != 200 {
		t.Fatalf("alice feed %d %s", feedRR.Code, feedRR.Body.String())
	}
	xml := feedRR.Body.String()
	if !strings.Contains(xml, created.EpisodeID) || !strings.Contains(xml, "Alice Briefing") {
		t.Fatalf("alice feed missing episode:\n%s", xml)
	}
	if !strings.Contains(xml, "/p/alice/audio/"+created.EpisodeID+".mp3?token="+aliceTok) {
		t.Fatalf("enclosure path:\n%s", xml)
	}

	// Bob cannot read Alice's feed
	bad := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	bad.SetBasicAuth(bobUser, bobPass)
	badRR := httptest.NewRecorder()
	h.ServeHTTP(badRR, bad)
	if badRR.Code != http.StatusUnauthorized {
		t.Fatalf("bob reading alice feed: %d", badRR.Code)
	}

	// Default feed must not include Alice's episode
	defReq := httptest.NewRequest(http.MethodGet, "/podcast.xml", nil)
	defReq.SetBasicAuth("podcast", "s3cret")
	defRR := httptest.NewRecorder()
	h.ServeHTTP(defRR, defReq)
	if defRR.Code != 200 {
		t.Fatalf("default feed %d", defRR.Code)
	}
	if strings.Contains(defRR.Body.String(), created.EpisodeID) {
		t.Fatalf("default feed leaked alice episode")
	}

	// Bob cannot fetch Alice audio
	audio := httptest.NewRequest(http.MethodGet, "/p/alice/audio/"+created.EpisodeID+".mp3?token="+aliceTok, nil)
	audioRR := httptest.NewRecorder()
	h.ServeHTTP(audioRR, audio)
	if audioRR.Code != 200 {
		t.Fatalf("alice audio %d %s", audioRR.Code, audioRR.Body.String())
	}
	bobAudio := httptest.NewRequest(http.MethodGet, "/p/bob/audio/"+created.EpisodeID+".mp3", nil)
	bobAudio.SetBasicAuth(bobUser, bobPass)
	bobRR := httptest.NewRecorder()
	h.ServeHTTP(bobRR, bobAudio)
	if bobRR.Code != http.StatusNotFound && bobRR.Code != http.StatusUnauthorized {
		t.Fatalf("bob audio of alice ep: %d", bobRR.Code)
	}

	// Global audio path must not serve per-user episodes
	glob := httptest.NewRequest(http.MethodGet, "/audio/"+created.EpisodeID+".mp3?token=feed-token", nil)
	globRR := httptest.NewRecorder()
	h.ServeHTTP(globRR, glob)
	if globRR.Code != http.StatusNotFound {
		t.Fatalf("global audio leaked: %d", globRR.Code)
	}
}
func TestThreeTierKeysAndRotation(t *testing.T) {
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

	// Default-feed submit key (AGENT_API_KEY when ADMIN_API_KEY is set) cannot create or list podcasts
	if rr := callWithKey("default-submit-key", http.MethodPost, "/v1/podcasts", `{"id":"alice","title":"Alice Briefing"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key creates podcast, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := callWithKey("default-submit-key", http.MethodGet, "/v1/podcasts", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key lists podcasts, got %d", rr.Code)
	}

	// Super key (ADMIN_API_KEY) creates alice and bob, returning per-user submit_key
	aliceRR := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts", `{"id":"alice","title":"Alice Briefing"}`)
	if aliceRR.Code != http.StatusCreated {
		t.Fatalf("admin create alice: %d %s", aliceRR.Code, aliceRR.Body.String())
	}
	var alice map[string]any
	if err := json.Unmarshal(aliceRR.Body.Bytes(), &alice); err != nil {
		t.Fatal(err)
	}
	aliceSubmitKey, _ := alice["submit_key"].(string)
	alicePass, _ := alice["password"].(string)
	aliceTok, _ := alice["token"].(string)
	if aliceSubmitKey == "" || alicePass == "" || aliceTok == "" {
		t.Fatalf("missing credentials on created podcast: %+v", alice)
	}

	bobRR := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts", `{"id":"bob","title":"Bob Briefing"}`)
	if bobRR.Code != http.StatusCreated {
		t.Fatalf("admin create bob: %d %s", bobRR.Code, bobRR.Body.String())
	}

	// Default-feed submit key can publish to default feed, but 403 on alice's podcast
	defEpRR := callWithKey("default-submit-key", http.MethodPost, "/v1/episodes", `{"title":"Default Briefing","content":"Good morning. This is a default feed update."}`)
	if defEpRR.Code != http.StatusAccepted {
		t.Fatalf("default submitter default episode: %d %s", defEpRR.Code, defEpRR.Body.String())
	}
	var defEp struct {
		EpisodeID string `json:"episode_id"`
	}
	_ = json.Unmarshal(defEpRR.Body.Bytes(), &defEp)

	if rr := callWithKey("default-submit-key", http.MethodPost, "/v1/podcasts/alice/episodes", `{"title":"Alice Briefing","content":"Good morning Alice. Should be forbidden."}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key posts to /v1/podcasts/alice/episodes, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodPost, "/v1/episodes", `{"title":"Alice Briefing","content":"Good morning Alice. Should be forbidden.","podcast_id":"alice"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key posts to /v1/episodes with podcast_id=alice, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodGet, "/v1/podcasts/alice", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key views alice podcast, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodPost, "/v1/podcasts/alice/rotate", "{}"); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key rotates alice podcast, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodGet, "/v1/episodes?podcast_id=alice", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key lists alice episodes, got %d", rr.Code)
	}

	// Per-user submit_key (aliceSubmitKey) permissions
	// Can publish via /v1/podcasts/alice/episodes
	aliceEp1RR := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/alice/episodes", `{"title":"Alice Ep 1","content":"Good morning Alice. First private update."}`)
	if aliceEp1RR.Code != http.StatusAccepted {
		t.Fatalf("alice submit_key post /v1/podcasts/alice/episodes: %d %s", aliceEp1RR.Code, aliceEp1RR.Body.String())
	}
	// Can publish via /v1/episodes without podcast_id (auto-scoped to alice)
	aliceEp2RR := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/episodes", `{"title":"Alice Ep 2","content":"Good morning Alice. Auto-scoped private update."}`)
	if aliceEp2RR.Code != http.StatusAccepted {
		t.Fatalf("alice submit_key post /v1/episodes: %d %s", aliceEp2RR.Code, aliceEp2RR.Body.String())
	}
	var aliceEp2 struct {
		EpisodeID string `json:"episode_id"`
		PodcastID string `json:"podcast_id"`
	}
	_ = json.Unmarshal(aliceEp2RR.Body.Bytes(), &aliceEp2)
	if aliceEp2.PodcastID != "alice" {
		t.Fatalf("expected auto-scoped podcast_id=alice, got %q", aliceEp2.PodcastID)
	}

	// Can GET /v1/podcasts/alice (with secrets redacted for submit_key), GET /v1/episodes, and GET /v1/episodes/{aliceEp}
	aliceGetRR := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/podcasts/alice", "")
	if aliceGetRR.Code != http.StatusOK {
		t.Fatalf("alice submit_key get /v1/podcasts/alice: %d %s", aliceGetRR.Code, aliceGetRR.Body.String())
	}
	var aliceGetBody map[string]any
	if err := json.Unmarshal(aliceGetRR.Body.Bytes(), &aliceGetBody); err != nil {
		t.Fatal(err)
	}
	for _, secretField := range []string{"password", "token", "submit_key", "subscribe_url"} {
		if _, leaked := aliceGetBody[secretField]; leaked {
			t.Fatalf("GET /v1/podcasts/alice leaked %q to RolePodcastSubmitter: %+v", secretField, aliceGetBody)
		}
	}
	// PATCH /v1/podcasts/alice with submit_key also redacts secrets.
	alicePatchRR := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/podcasts/alice", `{"title":"Alice Updated"}`)
	if alicePatchRR.Code != http.StatusOK {
		t.Fatalf("alice submit_key patch /v1/podcasts/alice: %d %s", alicePatchRR.Code, alicePatchRR.Body.String())
	}
	var alicePatchBody map[string]any
	if err := json.Unmarshal(alicePatchRR.Body.Bytes(), &alicePatchBody); err != nil {
		t.Fatal(err)
	}
	for _, secretField := range []string{"password", "token", "submit_key", "subscribe_url"} {
		if _, leaked := alicePatchBody[secretField]; leaked {
			t.Fatalf("PATCH /v1/podcasts/alice leaked %q to RolePodcastSubmitter: %+v", secretField, alicePatchBody)
		}
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes/"+aliceEp2.EpisodeID, ""); rr.Code != http.StatusOK {
		t.Fatalf("alice submit_key get alice episode: %d %s", rr.Code, rr.Body.String())
	}
	aliceListRR := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes", "")
	if aliceListRR.Code != http.StatusOK {
		t.Fatalf("alice submit_key list episodes: %d %s", aliceListRR.Code, aliceListRR.Body.String())
	}
	var aliceListed struct {
		Episodes []map[string]any `json:"episodes"`
	}
	_ = json.Unmarshal(aliceListRR.Body.Bytes(), &aliceListed)
	if len(aliceListed.Episodes) != 2 {
		t.Fatalf("expected 2 alice episodes, got %d", len(aliceListed.Episodes))
	}

	// CANNOT create/list podcasts, view/publish/rotate bob, or access default episodes
	if rr := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts", `{"id":"eve","title":"Eve"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key creates podcast, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/podcasts", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key lists podcasts, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/podcasts/bob", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key gets bob, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/bob/episodes", `{"title":"Bob Ep","content":"Good morning Bob. Should be forbidden."}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key publishes to /v1/podcasts/bob/episodes, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/episodes", `{"title":"Bob Ep","content":"Good morning Bob. Should be forbidden.","podcast_id":"bob"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key publishes to /v1/episodes with podcast_id=bob, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/bob/rotate", "{}"); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key rotates bob, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes?only_default=true", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key lists only_default, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes?podcast_id=bob", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key lists bob episodes, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/episodes/"+defEp.EpisodeID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key gets default episode, got %d", rr.Code)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodPatch, "/v1/episodes/"+defEp.EpisodeID, `{"title":"Hijacked"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when alice submit_key patches default episode, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodGet, "/v1/episodes/"+aliceEp2.EpisodeID, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key gets alice episode, got %d", rr.Code)
	}
	if rr := callWithKey("default-submit-key", http.MethodPatch, "/v1/episodes/"+aliceEp2.EpisodeID, `{"title":"Hijacked"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when default-submit-key patches alice episode, got %d", rr.Code)
	}
	// Default submitter listing /v1/episodes must see only default-feed episodes (SG-7).
	defListRR := callWithKey("default-submit-key", http.MethodGet, "/v1/episodes", "")
	if defListRR.Code != http.StatusOK {
		t.Fatalf("default-submit-key list episodes: %d %s", defListRR.Code, defListRR.Body.String())
	}
	var defListed struct {
		Episodes []map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(defListRR.Body.Bytes(), &defListed); err != nil {
		t.Fatal(err)
	}
	if len(defListed.Episodes) != 1 || defListed.Episodes[0]["episode_id"] != defEp.EpisodeID {
		t.Fatalf("default-submit-key list leaked per-show episodes: %+v", defListed.Episodes)
	}

	// Per-user submit_key CANNOT read RSS feed (/p/alice/podcast.xml)
	for _, req := range []*http.Request{
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
			r.Header.Set("Authorization", "Bearer "+aliceSubmitKey)
			return r
		}(),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
			r.SetBasicAuth("alice", aliceSubmitKey)
			return r
		}(),
		httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+aliceSubmitKey, nil),
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("submit_key must not authenticate RSS feed, got %d", rr.Code)
		}
	}

	// RolePodcastSubmitter cannot rotate submit_key or set custom listener password/token (403).
	for _, body := range []string{
		`{"rotate_submit_key":true}`,
		`{"password":"custom-password-1"}`,
		`{"token":"custom-token-1234"}`,
	} {
		if rr := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/alice/rotate", body); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 when submit_key sends %s to rotate, got %d %s", body, rr.Code, rr.Body.String())
		}
	}

	// Explicit rotate_listener=false no-op returns 422 without rotating.
	if rr := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts/alice/rotate", `{"rotate_listener":false}`); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on explicit rotate_listener=false, got %d %s", rr.Code, rr.Body.String())
	}

	// Listener credential rotation via POST /v1/podcasts/alice/rotate by submit_key succeeds
	// (revoking old listener creds) while redacting the new plaintext secrets from the response.
	rotRR := callWithKey(aliceSubmitKey, http.MethodPost, "/v1/podcasts/alice/rotate", "")
	if rotRR.Code != http.StatusOK {
		t.Fatalf("rotate alice: %d %s", rotRR.Code, rotRR.Body.String())
	}
	var rotated map[string]any
	if err := json.Unmarshal(rotRR.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}
	for _, secretField := range []string{"password", "token", "submit_key", "subscribe_url"} {
		if _, leaked := rotated[secretField]; leaked {
			t.Fatalf("POST /v1/podcasts/alice/rotate leaked %q to RolePodcastSubmitter: %+v", secretField, rotated)
		}
	}

	// Admin reads the newly rotated credentials to verify feed auth switched over.
	adminGetRR := callWithKey("super-admin-key", http.MethodGet, "/v1/podcasts/alice", "")
	if adminGetRR.Code != http.StatusOK {
		t.Fatalf("admin get alice: %d %s", adminGetRR.Code, adminGetRR.Body.String())
	}
	var adminAlice map[string]any
	if err := json.Unmarshal(adminGetRR.Body.Bytes(), &adminAlice); err != nil {
		t.Fatal(err)
	}
	newPass, _ := adminAlice["password"].(string)
	newTok, _ := adminAlice["token"].(string)
	newSubmitKey, _ := adminAlice["submit_key"].(string)
	if newPass == "" || newPass == alicePass {
		t.Fatalf("expected rotated password, old=%q new=%q", alicePass, newPass)
	}
	if newTok == "" || newTok == aliceTok {
		t.Fatalf("expected rotated token, old=%q new=%q", aliceTok, newTok)
	}
	if newSubmitKey != aliceSubmitKey {
		t.Fatalf("expected submit_key unchanged when rotate_submit_key=false, got %q", newSubmitKey)
	}

	// Old password and old token now return 401 on /p/alice/podcast.xml
	oldBasicReq := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	oldBasicReq.SetBasicAuth("alice", alicePass)
	oldBasicRR := httptest.NewRecorder()
	h.ServeHTTP(oldBasicRR, oldBasicReq)
	if oldBasicRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with old password after rotation, got %d", oldBasicRR.Code)
	}
	oldTokRR := httptest.NewRecorder()
	h.ServeHTTP(oldTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+aliceTok, nil))
	if oldTokRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with old token after rotation, got %d", oldTokRR.Code)
	}

	// New password and new token return 200 on /p/alice/podcast.xml
	newBasicReq := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	newBasicReq.SetBasicAuth("alice", newPass)
	newBasicRR := httptest.NewRecorder()
	h.ServeHTTP(newBasicRR, newBasicReq)
	if newBasicRR.Code != http.StatusOK {
		t.Fatalf("expected 200 with new password after rotation, got %d", newBasicRR.Code)
	}
	newTokRR := httptest.NewRecorder()
	h.ServeHTTP(newTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+newTok, nil))
	if newTokRR.Code != http.StatusOK {
		t.Fatalf("expected 200 with new token after rotation, got %d", newTokRR.Code)
	}

	// Rotate submit_key via super-admin-key, plus 404 and 400 error cases
	rotSubmitRR := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts/alice/rotate", `{"rotate_listener":false,"rotate_submit_key":true}`)
	if rotSubmitRR.Code != http.StatusOK {
		t.Fatalf("rotate submit_key: %d %s", rotSubmitRR.Code, rotSubmitRR.Body.String())
	}
	var rotatedSubmit map[string]any
	_ = json.Unmarshal(rotSubmitRR.Body.Bytes(), &rotatedSubmit)
	rotatedKey, _ := rotatedSubmit["submit_key"].(string)
	if rotatedKey == "" || rotatedKey == aliceSubmitKey {
		t.Fatalf("expected new submit_key, got %q", rotatedKey)
	}
	if rr := callWithKey(aliceSubmitKey, http.MethodGet, "/v1/podcasts/alice", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with revoked submit_key, got %d", rr.Code)
	}
	if rr := callWithKey(rotatedKey, http.MethodGet, "/v1/podcasts/alice", ""); rr.Code != http.StatusOK {
		t.Fatalf("expected 200 with new submit_key, got %d", rr.Code)
	}
	if rr := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts/unknown/rotate", `{}`); rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 rotating unknown podcast, got %d", rr.Code)
	}
	if rr := callWithKey("super-admin-key", http.MethodPost, "/v1/podcasts/alice/rotate", `{"unknown":true}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown field in rotate body, got %d", rr.Code)
	}
}
func TestDeferredEnqueueAndListenerSecretValidationHTTP(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)

	// AC-2 over REST: enqueue error returns 202 with episode_id and deferred=true.
	application.Jobs = errDispatcher{err: errors.New("quota exceeded")}
	req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(`{"title":"Deferred HTTP","content":"Good morning. Deferred enqueue check."}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret-key")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on deferred enqueue, got %d %s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if id, _ := created["episode_id"].(string); !strings.HasPrefix(id, "ep_") || created["deferred"] != true {
		t.Fatalf("unexpected deferred response: %+v", created)
	}

	// SG-13 over REST: short custom password/token rejected with 422.
	badCreate := httptest.NewRequest(http.MethodPost, "/v1/podcasts", strings.NewReader(`{"id":"weak","title":"Weak","password":"a"}`))
	badCreate.Header.Set("Content-Type", "application/json")
	badCreate.Header.Set("Authorization", "Bearer secret-key")
	badRR := httptest.NewRecorder()
	h.ServeHTTP(badRR, badCreate)
	if badRR.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on weak password, got %d %s", badRR.Code, badRR.Body.String())
	}

	// AC-3 over REST: password rotation rejects old password both via Basic and ?token=.
	okCreate := httptest.NewRequest(http.MethodPost, "/v1/podcasts", strings.NewReader(`{"id":"alice","title":"Alice","password":"old-password-123"}`))
	okCreate.Header.Set("Content-Type", "application/json")
	okCreate.Header.Set("Authorization", "Bearer secret-key")
	okRR := httptest.NewRecorder()
	h.ServeHTTP(okRR, okCreate)
	if okRR.Code != http.StatusCreated {
		t.Fatalf("create alice: %d %s", okRR.Code, okRR.Body.String())
	}
	var createdShow map[string]any
	if err := json.Unmarshal(okRR.Body.Bytes(), &createdShow); err != nil {
		t.Fatal(err)
	}
	origToken, _ := createdShow["token"].(string)
	if origToken == "" {
		t.Fatalf("missing initial token in create response: %+v", createdShow)
	}

	// Before rotation, original Basic password and original ?token= both succeed, while password-as-token is rejected.
	preBasic := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	preBasic.SetBasicAuth("alice", "old-password-123")
	preBasicRR := httptest.NewRecorder()
	h.ServeHTTP(preBasicRR, preBasic)
	if preBasicRR.Code != http.StatusOK {
		t.Fatalf("pre-rotation Basic auth = %d, want 200", preBasicRR.Code)
	}
	preTokRR := httptest.NewRecorder()
	h.ServeHTTP(preTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+origToken, nil))
	if preTokRR.Code != http.StatusOK {
		t.Fatalf("pre-rotation ?token= auth = %d, want 200", preTokRR.Code)
	}
	rotBad := httptest.NewRequest(http.MethodPost, "/v1/podcasts/alice/rotate", strings.NewReader(`{"token":"x"}`))
	rotBad.Header.Set("Content-Type", "application/json")
	rotBad.Header.Set("Authorization", "Bearer secret-key")
	rotBadRR := httptest.NewRecorder()
	h.ServeHTTP(rotBadRR, rotBad)
	if rotBadRR.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on weak rotate token, got %d %s", rotBadRR.Code, rotBadRR.Body.String())
	}
	oldTokRR := httptest.NewRecorder()
	h.ServeHTTP(oldTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token=old-password-123", nil))
	if oldTokRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when using custom password as ?token=, got %d", oldTokRR.Code)
	}

	// Actually rotate credentials and assert old Basic password & old ?token= now return 401 while new ones return 200.
	rotOK := httptest.NewRequest(http.MethodPost, "/v1/podcasts/alice/rotate", strings.NewReader(`{}`))
	rotOK.Header.Set("Content-Type", "application/json")
	rotOK.Header.Set("Authorization", "Bearer secret-key")
	rotOKRR := httptest.NewRecorder()
	h.ServeHTTP(rotOKRR, rotOK)
	if rotOKRR.Code != http.StatusOK {
		t.Fatalf("rotate alice: %d %s", rotOKRR.Code, rotOKRR.Body.String())
	}
	var rotatedShow map[string]any
	if err := json.Unmarshal(rotOKRR.Body.Bytes(), &rotatedShow); err != nil {
		t.Fatal(err)
	}
	newPassword, _ := rotatedShow["password"].(string)
	newToken, _ := rotatedShow["token"].(string)
	if newPassword == "" || newPassword == "old-password-123" || newToken == "" || newToken == origToken {
		t.Fatalf("rotation did not change credentials: %+v", rotatedShow)
	}
	staleBasic := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	staleBasic.SetBasicAuth("alice", "old-password-123")
	staleBasicRR := httptest.NewRecorder()
	h.ServeHTTP(staleBasicRR, staleBasic)
	if staleBasicRR.Code != http.StatusUnauthorized {
		t.Fatalf("old Basic password after rotation = %d, want 401", staleBasicRR.Code)
	}
	staleTokRR := httptest.NewRecorder()
	h.ServeHTTP(staleTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+origToken, nil))
	if staleTokRR.Code != http.StatusUnauthorized {
		t.Fatalf("old ?token= after rotation = %d, want 401", staleTokRR.Code)
	}
	freshBasic := httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml", nil)
	freshBasic.SetBasicAuth("alice", newPassword)
	freshBasicRR := httptest.NewRecorder()
	h.ServeHTTP(freshBasicRR, freshBasic)
	if freshBasicRR.Code != http.StatusOK {
		t.Fatalf("new Basic password after rotation = %d, want 200", freshBasicRR.Code)
	}
	freshTokRR := httptest.NewRecorder()
	h.ServeHTTP(freshTokRR, httptest.NewRequest(http.MethodGet, "/p/alice/podcast.xml?token="+newToken, nil))
	if freshTokRR.Code != http.StatusOK {
		t.Fatalf("new ?token= after rotation = %d, want 200", freshTokRR.Code)
	}
}
