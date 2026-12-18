package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/store"
	"github.com/tvaroska/podcaster/internal/tts"
)

func postMCPJSON(t *testing.T, url string, headers map[string]string, payload map[string]any) (*http.Response, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method, ok := payload["method"].(string); ok && method != "" {
		req.Header.Set("Mcp-Method", method)
	}
	if params, ok := payload["params"].(map[string]any); ok {
		if name, ok := params["name"].(string); ok && name != "" {
			req.Header.Set("Mcp-Name", name)
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode JSON-RPC response (status %d): %v", resp.StatusCode, err)
	}
	return resp, body
}

func TestMCP20260728StatelessHTTPDiscoveryAndCaching(t *testing.T) {
	application, _ := testSession(t)
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	baseHandler := HTTPHandler(srv)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := auth.WithPrincipal(r.Context(), auth.Principal{Role: auth.RoleAdmin})
		baseHandler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)

	hdrs := map[string]string{"MCP-Protocol-Version": ProtocolVersion20260728}
	statelessMeta := map[string]any{
		mcpsdk.MetaKeyProtocolVersion:    ProtocolVersion20260728,
		mcpsdk.MetaKeyClientCapabilities: map[string]any{},
	}

	// Stateless server/discover without Mcp-Session-Id pinning.
	resp, body := postMCPJSON(t, ts.URL, hdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "server/discover",
		"params": map[string]any{
			"_meta": statelessMeta,
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("discover status=%d body=%v", resp.StatusCode, body)
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.Fatalf("expected stateless handler to omit Mcp-Session-Id, got %q", sid)
	}
	result, ok := body["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result object, got %v", body)
	}
	if result["cacheScope"] != "public" || result["ttlMs"] != float64(300_000) {
		t.Fatalf("unexpected discover cache fields: scope=%v ttlMs=%v", result["cacheScope"], result["ttlMs"])
	}
	if resMeta, _ := result["_meta"].(map[string]any); resMeta[mcpsdk.MetaKeyServerInfo] == nil {
		t.Fatalf("expected %s in discover _meta, got %v", mcpsdk.MetaKeyServerInfo, resMeta)
	}
	caps, _ := result["capabilities"].(map[string]any)
	exts, _ := caps["extensions"].(map[string]any)
	if _, hasTasks := exts[TasksExtensionURI]; !hasTasks {
		t.Fatalf("expected %s in capabilities.extensions, got %v", TasksExtensionURI, caps)
	}

	// Stateless tools/list directly (no prior initialize handshake).
	resp, toolsBody := postMCPJSON(t, ts.URL, hdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params": map[string]any{
			"_meta": statelessMeta,
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list status=%d body=%v", resp.StatusCode, toolsBody)
	}
	toolsRes, _ := toolsBody["result"].(map[string]any)
	if toolsRes["cacheScope"] != "public" || toolsRes["ttlMs"] != float64(300_000) {
		t.Fatalf("unexpected tools/list cache fields: %v", toolsRes)
	}
	if toolsList, _ := toolsRes["tools"].([]any); len(toolsList) != 9 {
		t.Fatalf("expected 9 tools, got %d", len(toolsList))
	}

	// Stateless resources/templates/list returns all 3 episode URI templates.
	resp, tmplBody := postMCPJSON(t, ts.URL, hdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "resources/templates/list",
		"params": map[string]any{
			"_meta": statelessMeta,
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resources/templates/list status=%d body=%v", resp.StatusCode, tmplBody)
	}
	tmplRes, _ := tmplBody["result"].(map[string]any)
	if tmpls, _ := tmplRes["resourceTemplates"].([]any); len(tmpls) != 3 {
		t.Fatalf("expected 3 resource templates, got %d: %v", len(tmpls), tmplRes)
	}

	// Stateless mode rejects GET with 405 Method Not Allowed (SEP-2567).
	getResp, err := http.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET in stateless mode, got %d", getResp.StatusCode)
	}

	// Stateless publish_agent_update returns task handle and _meta related-task reference.
	resp, callBody := postMCPJSON(t, ts.URL, hdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"_meta": statelessMeta,
			"name":  "publish_agent_update",
			"arguments": map[string]any{
				"title":   "Stateless Briefing",
				"content": "Good morning. This episode was submitted via stateless MCP 2026-07-28.",
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call status=%d body=%v", resp.StatusCode, callBody)
	}
	callRes, _ := callBody["result"].(map[string]any)
	meta, _ := callRes["_meta"].(map[string]any)
	relTask, _ := meta[RelatedTaskMetaKey].(map[string]any)
	taskID, _ := relTask["taskId"].(string)
	if !strings.HasPrefix(taskID, "ep_") {
		t.Fatalf("expected related-task taskId in _meta, got %v", callRes)
	}

	// Stateless tasks/get over HTTP works with no session state.
	resp, taskBody := postMCPJSON(t, ts.URL, hdrs, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tasks/get",
		"params": map[string]any{
			"_meta":  statelessMeta,
			"taskId": taskID,
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tasks/get status=%d body=%v", resp.StatusCode, taskBody)
	}
	taskRes, _ := taskBody["result"].(map[string]any)
	if taskRes["taskId"] != taskID {
		t.Fatalf("expected taskId=%q, got %v", taskID, taskRes)
	}
}

func connectTaskClient(t *testing.T, srv *mcpsdk.Server, serverCtx context.Context) *mcpsdk.ClientSession {
	t.Helper()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "task-client", Version: "v0.4.0"}, nil)
	for _, fn := range []func() error{
		func() error { return mcpsdk.AddSendingCustomMethod[*TaskGetParams, *TaskResult](client, "tasks/get") },
		func() error {
			return mcpsdk.AddSendingCustomMethod[*TaskUpdateParams, *TaskResult](client, "tasks/update")
		},
		func() error {
			return mcpsdk.AddSendingCustomMethod[*TaskCancelParams, *TaskResult](client, "tasks/cancel")
		},
		func() error {
			return mcpsdk.AddSendingCustomMethod[*TaskListParams, *TaskListResult](client, "tasks/list")
		},
	} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	t1, t2 := mcpsdk.NewInMemoryTransports()
	if _, err := srv.Connect(serverCtx, t1, nil); err != nil {
		t.Fatal(err)
	}
	session, err := client.Connect(t.Context(), t2, &mcpsdk.ClientSessionOptions{
		ProtocolVersion: ProtocolVersion20260728,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestMCPSEP2663TasksLifecycleAndIsolation(t *testing.T) {
	ctx := t.Context()
	application, _ := testSession(t)
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice Show"}); err != nil {
		t.Fatal(err)
	}
	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "bob", Title: "Bob Show"}); err != nil {
		t.Fatal(err)
	}

	// Seed a PENDING episode directly in the store so cancel tests stay deterministic.
	pendingEp := &episode.Episode{
		ID:         "ep_task_pending_alice",
		PodcastID:  "alice",
		Title:      "Pending Alice Episode",
		ScriptText: "Long episode script awaiting Kokoro synthesis.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := application.Store.Create(ctx, pendingEp); err != nil {
		t.Fatal(err)
	}
	readyBob := &episode.Episode{
		ID:         "ep_task_ready_bob",
		PodcastID:  "bob",
		Title:      "Ready Bob Episode",
		ScriptText: "Completed Bob script.",
		Status:     episode.StatusReady,
		CreatedAt:  time.Now().UTC(),
	}
	pendingBob := &episode.Episode{
		ID:         "ep_task_pending_bob",
		PodcastID:  "bob",
		Title:      "Pending Bob Episode",
		ScriptText: "Queued Bob script.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	pendingDef := &episode.Episode{
		ID:         "ep_task_pending_default",
		PodcastID:  "",
		Title:      "Pending Default Episode",
		ScriptText: "Queued default script.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	for _, ep := range []*episode.Episode{readyBob, pendingBob, pendingDef} {
		if err := application.Store.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	aliceCtx := auth.WithPrincipal(ctx, auth.Principal{Role: auth.RolePodcastSubmitter, PodcastID: "alice"})
	aliceSession := connectTaskClient(t, srv, aliceCtx)

	// tasks/get on Alice's pending task.
	got, err := mcpsdk.CallCustomMethod[*TaskGetParams, *TaskResult](ctx, aliceSession, "tasks/get", &TaskGetParams{TaskID: pendingEp.ID})
	if err != nil {
		t.Fatalf("tasks/get alice: %v", err)
	}
	if got.Status != TaskStatusWorking || got.ResourceURI != "podcast://shows/alice/episodes/"+pendingEp.ID {
		t.Fatalf("unexpected task state: %+v", got)
	}

	// tasks/update updates title + chapters on Alice's task.
	newTitle := "Updated Alice Episode"
	chapters := []episode.Chapter{{StartSeconds: 0, Title: "Intro"}, {StartSeconds: 30, Title: "Main"}}
	updated, err := mcpsdk.CallCustomMethod[*TaskUpdateParams, *TaskResult](ctx, aliceSession, "tasks/update", &TaskUpdateParams{
		TaskID:   pendingEp.ID,
		Title:    &newTitle,
		Chapters: &chapters,
	})
	if err != nil {
		t.Fatalf("tasks/update alice: %v", err)
	}
	if updated.Episode.Title != newTitle || len(updated.Episode.Chapters) != 2 {
		t.Fatalf("unexpected updated task: %+v", updated)
	}

	// tasks/cancel cancels Alice's pending task and is idempotent.
	cancelled, err := mcpsdk.CallCustomMethod[*TaskCancelParams, *TaskResult](ctx, aliceSession, "tasks/cancel", &TaskCancelParams{
		TaskID: pendingEp.ID,
		Reason: "superseded draft",
	})
	if err != nil {
		t.Fatalf("tasks/cancel alice: %v", err)
	}
	if cancelled.Status != TaskStatusCancelled || !strings.Contains(cancelled.StatusMessage, "superseded draft") {
		t.Fatalf("expected cancelled task, got %+v", cancelled)
	}

	// tasks/list without podcast_id is auto-scoped for both per-show and default submitters (SG-7).
	aliceWorking, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, aliceSession, "tasks/list", &TaskListParams{Status: "cancelled"})
	if err != nil {
		t.Fatalf("tasks/list alice cancelled: %v", err)
	}
	if len(aliceWorking.Tasks) != 1 || aliceWorking.Tasks[0].TaskID != pendingEp.ID {
		t.Fatalf("unexpected alice cancelled task list: %+v", aliceWorking.Tasks)
	}
	aliceAll, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, aliceSession, "tasks/list", &TaskListParams{})
	if err != nil {
		t.Fatalf("tasks/list alice all: %v", err)
	}
	if len(aliceAll.Tasks) != 1 || aliceAll.Tasks[0].TaskID != pendingEp.ID {
		t.Fatalf("alice unfiltered tasks/list leaked foreign tasks: %+v", aliceAll.Tasks)
	}
	defSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleDefaultSubmitter}))
	defAll, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, defSession, "tasks/list", &TaskListParams{})
	if err != nil {
		t.Fatalf("tasks/list default: %v", err)
	}
	if len(defAll.Tasks) != 1 || defAll.Tasks[0].TaskID != pendingDef.ID {
		t.Fatalf("default submitter tasks/list leaked per-show tasks: %+v", defAll.Tasks)
	}

	// Per-show isolation: Alice cannot get/update/cancel/list Bob's PENDING or READY task (SG-7, PS-3).
	if _, err := mcpsdk.CallCustomMethod[*TaskGetParams, *TaskResult](ctx, aliceSession, "tasks/get", &TaskGetParams{TaskID: readyBob.ID}); err == nil {
		t.Fatal("expected error when alice reads bob task")
	}
	hijackTitle := "Hijacked Title"
	if _, err := mcpsdk.CallCustomMethod[*TaskUpdateParams, *TaskResult](ctx, aliceSession, "tasks/update", &TaskUpdateParams{TaskID: pendingBob.ID, Title: &hijackTitle}); err == nil {
		t.Fatal("expected error when alice updates bob task")
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskUpdateParams, *TaskResult](ctx, defSession, "tasks/update", &TaskUpdateParams{TaskID: pendingBob.ID, Title: &hijackTitle}); err == nil {
		t.Fatal("expected error when default submitter updates bob task")
	}
	if bobAfterUpdate, err := application.Store.Get(ctx, pendingBob.ID); err != nil || bobAfterUpdate.Title != "Pending Bob Episode" {
		t.Fatalf("bob task title mutated by unauthorized tasks/update: %+v err=%v", bobAfterUpdate, err)
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskCancelParams, *TaskResult](ctx, aliceSession, "tasks/cancel", &TaskCancelParams{TaskID: pendingBob.ID}); err == nil {
		t.Fatal("expected error when alice cancels bob pending task")
	}
	if bobAfter, err := application.Store.Get(ctx, pendingBob.ID); err != nil || bobAfter.Status != episode.StatusPending {
		t.Fatalf("bob pending task must remain PENDING after refused foreign cancel, got %+v err=%v", bobAfter, err)
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskCancelParams, *TaskResult](ctx, defSession, "tasks/cancel", &TaskCancelParams{TaskID: pendingBob.ID}); err == nil {
		t.Fatal("expected error when default submitter cancels bob pending task")
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, aliceSession, "tasks/list", &TaskListParams{PodcastID: "bob"}); err == nil {
		t.Fatal("expected error when alice lists bob tasks")
	}

	// Admin cannot cancel an already READY episode.
	adminSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleAdmin}))
	if _, err := mcpsdk.CallCustomMethod[*TaskCancelParams, *TaskResult](ctx, adminSession, "tasks/cancel", &TaskCancelParams{TaskID: readyBob.ID}); err == nil {
		t.Fatal("expected error cancelling already-READY episode")
	}
}

type failingTTSEngine struct{}

func (failingTTSEngine) Synthesize(context.Context, string, string) (*tts.Result, error) {
	return nil, errors.New("synthetic synthesis failure")
}

func TestFailedTaskStaysTerminal(t *testing.T) {
	ctx := t.Context()
	application, _ := testSession(t)
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	adminSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleAdmin}))

	ep := &episode.Episode{
		ID:         "ep_fail_terminal_mcp",
		Title:      "Fail Terminal",
		ScriptText: "Will fail once and stay failed.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := application.Store.Create(ctx, ep); err != nil {
		t.Fatal(err)
	}

	origEngine := application.Worker.Engine
	application.Worker.Engine = failingTTSEngine{}
	application.Worker.MaxRetries = 0
	if err := application.Worker.Process(ctx, ep.ID); err == nil {
		t.Fatal("expected initial worker failure")
	}

	gotFailed, err := mcpsdk.CallCustomMethod[*TaskGetParams, *TaskResult](ctx, adminSession, "tasks/get", &TaskGetParams{TaskID: ep.ID})
	if err != nil {
		t.Fatalf("tasks/get after failure: %v", err)
	}
	if gotFailed.Status != TaskStatusFailed || gotFailed.PollInterval != 0 {
		t.Fatalf("expected terminal failed with pollInterval=0, got %+v", gotFailed)
	}

	// Even with a healthy engine on a second Worker.Process, terminal FAILED must never publish.
	application.Worker.Engine = origEngine
	if err := application.Worker.Process(ctx, ep.ID); err != nil {
		t.Fatalf("second Worker.Process returned err: %v", err)
	}
	gotAfter, err := mcpsdk.CallCustomMethod[*TaskGetParams, *TaskResult](ctx, adminSession, "tasks/get", &TaskGetParams{TaskID: ep.ID})
	if err != nil {
		t.Fatalf("tasks/get after retry attempt: %v", err)
	}
	if gotAfter.Status != TaskStatusFailed {
		t.Fatalf("terminal failed task transitioned to %s", gotAfter.Status)
	}
}

func TestTasksListStatusFilterBeforeLimit(t *testing.T) {
	ctx := t.Context()
	application, _ := testSession(t)
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	adminSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleAdmin}))

	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	seed := []*episode.Episode{
		{ID: "ep_pend_old", Title: "Pend Old", ScriptText: "x", Status: episode.StatusPending, CreatedAt: base},
		{ID: "ep_proc_old", Title: "Proc Old", ScriptText: "x", Status: episode.StatusProcessing, CreatedAt: base.Add(1 * time.Second)},
		{ID: "ep_canc_old", Title: "Canc Old", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: episode.CancelledErrorPrefix + " old", CreatedAt: base.Add(2 * time.Second)},
		{ID: "ep_fail_1", Title: "Fail 1", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: "err 1", CreatedAt: base.Add(3 * time.Second)},
		{ID: "ep_fail_2", Title: "Fail 2", ScriptText: "x", Status: episode.StatusFailed, ErrorMessage: "err 2", CreatedAt: base.Add(4 * time.Second)},
		{ID: "ep_ready_1", Title: "Ready 1", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(5 * time.Second)},
		{ID: "ep_ready_2", Title: "Ready 2", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(6 * time.Second)},
		{ID: "ep_ready_3", Title: "Ready 3", ScriptText: "x", Status: episode.StatusReady, CreatedAt: base.Add(7 * time.Second)},
	}
	for _, ep := range seed {
		if err := application.Store.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	// status=working with limit=1 must find ep_proc_old behind 6 newer episodes and return nextCursor.
	w1, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, adminSession, "tasks/list", &TaskListParams{Status: "working", Limit: 1})
	if err != nil {
		t.Fatalf("tasks/list working p1: %v", err)
	}
	if len(w1.Tasks) != 1 || w1.Tasks[0].TaskID != "ep_proc_old" || w1.NextCursor == "" {
		t.Fatalf("unexpected working page 1: tasks=%+v nextCursor=%q", w1.Tasks, w1.NextCursor)
	}
	w2, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, adminSession, "tasks/list", &TaskListParams{Status: "working", Limit: 1, Cursor: w1.NextCursor})
	if err != nil {
		t.Fatalf("tasks/list working p2: %v", err)
	}
	if len(w2.Tasks) != 1 || w2.Tasks[0].TaskID != "ep_pend_old" || w2.NextCursor != "" {
		t.Fatalf("unexpected working page 2: tasks=%+v nextCursor=%q", w2.Tasks, w2.NextCursor)
	}

	// status=cancelled with limit=1 finds ep_canc_old behind newer FAILED and READY episodes.
	canc, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, adminSession, "tasks/list", &TaskListParams{Status: "cancelled", Limit: 1})
	if err != nil {
		t.Fatalf("tasks/list cancelled: %v", err)
	}
	if len(canc.Tasks) != 1 || canc.Tasks[0].TaskID != "ep_canc_old" || canc.NextCursor != "" {
		t.Fatalf("unexpected cancelled list: %+v cursor=%q", canc.Tasks, canc.NextCursor)
	}

	// status=failed excludes cancelled episodes.
	failed, err := mcpsdk.CallCustomMethod[*TaskListParams, *TaskListResult](ctx, adminSession, "tasks/list", &TaskListParams{Status: "failed", Limit: 10})
	if err != nil {
		t.Fatalf("tasks/list failed: %v", err)
	}
	if len(failed.Tasks) != 2 || failed.Tasks[0].TaskID != "ep_fail_2" || failed.Tasks[1].TaskID != "ep_fail_1" {
		t.Fatalf("unexpected failed list: %+v", failed.Tasks)
	}
}

func TestMCPEpisodeAndChapterResourcesAndIsolation(t *testing.T) {
	ctx := t.Context()
	application, _ := testSession(t)
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice Show"}); err != nil {
		t.Fatal(err)
	}
	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "bob", Title: "Bob Show"}); err != nil {
		t.Fatal(err)
	}

	aliceEp := &episode.Episode{
		ID:          "ep_res_alice",
		PodcastID:   "alice",
		Title:       "Alice Resource Episode",
		Description: "Show notes for Alice",
		ScriptText:  "Full transcript text for Alice's episode.",
		Chapters: []episode.Chapter{
			{StartSeconds: 0, Title: "Intro", URL: "https://example.com/intro"},
			{StartSeconds: 18.5, Title: "Highlights"},
		},
		Status:    episode.StatusReady,
		CreatedAt: time.Now().UTC(),
	}
	defEp := &episode.Episode{
		ID:         "ep_res_default",
		Title:      "Default Resource Episode",
		ScriptText: "Transcript on default feed.",
		Status:     episode.StatusReady,
		CreatedAt:  time.Now().UTC(),
	}
	for _, ep := range []*episode.Episode{aliceEp, defEp} {
		if err := application.Store.Create(ctx, ep); err != nil {
			t.Fatal(err)
		}
	}

	aliceCtx := auth.WithPrincipal(ctx, auth.Principal{Role: auth.RolePodcastSubmitter, PodcastID: "alice"})
	aliceSession := connectTaskClient(t, srv, aliceCtx)

	// podcast://shows returns only Alice's show for Alice's submit_key.
	showsRes, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "podcast://shows"})
	if err != nil {
		t.Fatalf("read podcast://shows: %v", err)
	}
	if showsRes.CacheScope != "private" {
		t.Fatalf("expected private cacheScope on shows resource, got %q", showsRes.CacheScope)
	}
	if !strings.Contains(showsRes.Contents[0].Text, `"id":"alice"`) || strings.Contains(showsRes.Contents[0].Text, `"id":"bob"`) {
		t.Fatalf("unexpected alice shows resource: %s", showsRes.Contents[0].Text)
	}

	// Episode metadata resource.
	metaRes, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/alice/episodes/" + aliceEp.ID,
	})
	if err != nil {
		t.Fatalf("read episode metadata: %v", err)
	}
	if !strings.Contains(metaRes.Contents[0].Text, `"Alice Resource Episode"`) ||
		!strings.Contains(metaRes.Contents[0].Text, `"transcript_uri":"podcast://shows/alice/episodes/ep_res_alice/transcript"`) {
		t.Fatalf("unexpected episode metadata resource: %s", metaRes.Contents[0].Text)
	}

	// Transcript resource.
	txRes, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/alice/episodes/" + aliceEp.ID + "/transcript",
	})
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if txRes.Contents[0].Text != aliceEp.ScriptText {
		t.Fatalf("transcript mismatch: %q", txRes.Contents[0].Text)
	}

	// Chapters JSON resource (Podcasting 2.0 v1.2.0).
	chRes, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/alice/episodes/" + aliceEp.ID + "/chapters.json",
	})
	if err != nil {
		t.Fatalf("read chapters.json: %v", err)
	}
	var chapDoc struct {
		Version  string `json:"version"`
		Chapters []struct {
			StartTime float64 `json:"startTime"`
			Title     string  `json:"title"`
			URL       string  `json:"url"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal([]byte(chRes.Contents[0].Text), &chapDoc); err != nil {
		t.Fatalf("unmarshal chapters.json: %v", err)
	}
	if chapDoc.Version != "1.2.0" || len(chapDoc.Chapters) != 2 || chapDoc.Chapters[1].StartTime != 18.5 {
		t.Fatalf("unexpected chapters.json: %+v", chapDoc)
	}

	// Isolation: Alice cannot read default feed or spoof bob show URI.
	if _, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/default/episodes/" + defEp.ID,
	}); err == nil {
		t.Fatal("expected error when alice reads default episode resource")
	}
	if _, err := aliceSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/bob/episodes/" + aliceEp.ID,
	}); err == nil {
		t.Fatal("expected error on mismatched show_id URI spoofing")
	}

	// Default submitter can read default feed episode, not Alice's.
	defCtx := auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleDefaultSubmitter})
	defSession := connectTaskClient(t, srv, defCtx)
	if res, err := defSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/default/episodes/" + defEp.ID + "/transcript",
	}); err != nil || res.Contents[0].Text != defEp.ScriptText {
		t.Fatalf("default submitter transcript read failed: err=%v res=%+v", err, res)
	}
	if _, err := defSession.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/alice/episodes/" + aliceEp.ID,
	}); err == nil {
		t.Fatal("expected error when default submitter reads alice episode resource")
	}
}

type spyGetStore struct {
	store.Store
	getCalls int
}

func (s *spyGetStore) Get(ctx context.Context, id string) (*episode.Episode, error) {
	s.getCalls++
	return s.Store.Get(ctx, id)
}

func TestMCPResourceAuthorizesShowBeforeStoreLookup(t *testing.T) {
	ctx := t.Context()
	application, _ := testSession(t)
	spy := &spyGetStore{Store: application.Store}
	application.Store = spy
	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}

	aliceSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RolePodcastSubmitter, PodcastID: "alice"}))
	defSession := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleDefaultSubmitter}))

	// Cross-tenant URI probes must fail authorization BEFORE calling Store.Get.
	for _, tc := range []struct {
		sess *mcpsdk.ClientSession
		uri  string
	}{
		{aliceSession, "podcast://shows/bob/episodes/ep_probe_1"},
		{aliceSession, "podcast://shows/default/episodes/ep_probe_2/transcript"},
		{defSession, "podcast://shows/alice/episodes/ep_probe_3/chapters.json"},
	} {
		if _, err := tc.sess.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: tc.uri}); err == nil || !strings.Contains(err.Error(), "forbidden") {
			t.Fatalf("ReadResource(%s): got err=%v, want forbidden", tc.uri, err)
		}
	}
	if spy.getCalls != 0 {
		t.Fatalf("cross-tenant resource probes hit Store.Get %d times, want 0", spy.getCalls)
	}
}
