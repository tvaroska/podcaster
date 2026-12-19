package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/episode"
	mcpserver "github.com/tvaroska/podcaster/internal/mcp"
	"github.com/tvaroska/podcaster/internal/podcast"
)

func TestMCPPublishTool(t *testing.T) {
	application, _, _ := testApp(t)
	server, err := mcpserver.NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "v0.0.1"}, nil)
	t1, t2 := mcpsdk.NewInMemoryTransports()
	adminCtx := auth.WithPrincipal(t.Context(), auth.Principal{Role: auth.RoleAdmin})
	if _, err := server.Connect(adminCtx, t1, nil); err != nil {
		t.Fatal(err)
	}
	session, err := client.Connect(t.Context(), t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	res, err := session.CallTool(t.Context(), &mcpsdk.CallToolParams{
		Name: "publish_agent_update",
		Arguments: map[string]any{
			"title":    "MCP Briefing",
			"content":  "Good morning. This update was posted by an MCP client.",
			"category": "Daily Briefing",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatal("no content")
	}
	text := res.Content[0].(*mcpsdk.TextContent).Text
	if !strings.Contains(text, `"status":"QUEUED"`) {
		t.Fatalf("unexpected result %s", text)
	}
}
func TestMCPOverHTTPHonoursKeyTier(t *testing.T) {
	t.Parallel()
	application, cfg, h := testApp(t)
	cfg.AdminAPIKey = "super-admin-key"
	cfg.AgentAPIKey = "default-submit-key"

	ctx := t.Context()
	alice, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "alice", Title: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := application.CreatePodcast(ctx, podcast.CreateInput{ID: "bob", Title: "Bob"}); err != nil {
		t.Fatal(err)
	}

	callMCP := func(handler http.Handler, bearer string, toolName string, args map[string]any) (int, map[string]any) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"_meta": map[string]any{
					mcpsdk.MetaKeyProtocolVersion:    mcpserver.ProtocolVersion20260728,
					mcpsdk.MetaKeyClientCapabilities: map[string]any{},
				},
				"name":      toolName,
				"arguments": args,
			},
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcpserver.ProtocolVersion20260728)
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", toolName)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		var body map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &body)
		return rr.Code, body
	}

	isToolError := func(body map[string]any) bool {
		if body["error"] != nil {
			return true
		}
		res, _ := body["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		return isErr
	}

	// Missing bearer -> 401.
	if code, _ := callMCP(h, "", "list_podcasts", map[string]any{}); code != http.StatusUnauthorized {
		t.Fatalf("missing bearer on /mcp: got %d, want 401", code)
	}
	// Admin key can list_podcasts.
	if code, body := callMCP(h, "super-admin-key", "list_podcasts", map[string]any{}); code != http.StatusOK || isToolError(body) {
		t.Fatalf("admin list_podcasts failed: code=%d body=%v", code, body)
	}
	// Default submitter cannot list_podcasts or publish to alice.
	if code, body := callMCP(h, "default-submit-key", "list_podcasts", map[string]any{}); code != http.StatusOK || !isToolError(body) {
		t.Fatalf("default submitter list_podcasts must be denied: code=%d body=%v", code, body)
	}
	if code, body := callMCP(h, "default-submit-key", "publish_agent_update", map[string]any{
		"title": "No", "content": "Good morning Alice, blocked.", "podcast_id": "alice",
	}); code != http.StatusOK || !isToolError(body) {
		t.Fatalf("default submitter publish to alice must be denied: code=%d body=%v", code, body)
	}
	// Per-show key (alice) cannot list_podcasts or publish to bob, CAN publish to alice.
	if code, body := callMCP(h, alice.SubmitKey, "list_podcasts", map[string]any{}); code != http.StatusOK || !isToolError(body) {
		t.Fatalf("alice list_podcasts must be denied: code=%d body=%v", code, body)
	}
	if code, body := callMCP(h, alice.SubmitKey, "publish_agent_update", map[string]any{
		"title": "No", "content": "Good morning Bob, blocked.", "podcast_id": "bob",
	}); code != http.StatusOK || !isToolError(body) {
		t.Fatalf("alice publish to bob must be denied: code=%d body=%v", code, body)
	}
	if code, body := callMCP(h, alice.SubmitKey, "publish_agent_update", map[string]any{
		"title": "Alice OK", "content": "Good morning Alice, allowed via HTTP MCP.",
	}); code != http.StatusOK || isToolError(body) {
		t.Fatalf("alice publish via HTTP MCP failed: code=%d body=%v", code, body)
	}
	// Bare MCP HTTPHandler without principal middleware must fail closed (never act as admin).
	bareSrv, err := mcpserver.NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	bare := mcpserver.HTTPHandler(bareSrv)
	if code, body := callMCP(bare, "", "list_podcasts", map[string]any{}); code != http.StatusOK || !isToolError(body) {
		t.Fatalf("bare MCP handler without principal must fail closed: code=%d body=%v", code, body)
	}
}
func TestRESTAndMCPShareLimitsAndErrors(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	postMCP := func(payload map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcpserver.ProtocolVersion20260728)
		if method, ok := payload["method"].(string); ok && method != "" {
			req.Header.Set("Mcp-Method", method)
		}
		if params, ok := payload["params"].(map[string]any); ok {
			if name, ok := params["name"].(string); ok && name != "" {
				req.Header.Set("Mcp-Name", name)
			}
		}
		req.Header.Set("Authorization", "Bearer secret-key")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	statelessMeta := map[string]any{
		mcpsdk.MetaKeyProtocolVersion:    mcpserver.ProtocolVersion20260728,
		mcpsdk.MetaKeyClientCapabilities: map[string]any{},
	}

	// A 4 MiB binary inline PNG (~5.33 MiB base64 JSON) succeeds on both REST and MCP.
	bigPNG := make([]byte, 4<<20)
	copy(bigPNG, []byte{137, 80, 78, 71, 13, 10, 26, 10})
	bigURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(bigPNG)

	restCreateBody, err := json.Marshal(map[string]any{
		"id":        "alice",
		"title":     "Alice 4 MiB Cover",
		"image_url": bigURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	restReq := httptest.NewRequest(http.MethodPost, "/v1/podcasts", bytes.NewReader(restCreateBody))
	restReq.Header.Set("Content-Type", "application/json")
	restReq.Header.Set("Authorization", "Bearer secret-key")
	restRR := httptest.NewRecorder()
	h.ServeHTTP(restRR, restReq)
	if restRR.Code != http.StatusCreated {
		t.Fatalf("REST 4 MiB inline cover: got %d %s", restRR.Code, restRR.Body.String())
	}

	mcpBigRR := postMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"_meta": statelessMeta,
			"name":  "update_podcast",
			"arguments": map[string]any{
				"podcast_id": "alice",
				"image_url":  bigURI,
			},
		},
	})
	if mcpBigRR.Code != http.StatusOK {
		t.Fatalf("MCP 4 MiB inline cover: got HTTP %d %s", mcpBigRR.Code, mcpBigRR.Body.String())
	}
	var mcpBigResp map[string]any
	if err := json.Unmarshal(mcpBigRR.Body.Bytes(), &mcpBigResp); err != nil {
		t.Fatal(err)
	}
	if res, _ := mcpBigResp["result"].(map[string]any); res["isError"] == true || mcpBigResp["error"] != nil {
		t.Fatalf("MCP 4 MiB inline cover returned error: %v", mcpBigResp)
	}

	// Oversized (> 8 MiB) body returns 413 on both REST and MCP.
	oversized := `{"title":"Too Big","content":"` + strings.Repeat("a", int(app.MaxRequestBodyBytes)+1024) + `"}`
	restOverReq := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(oversized))
	restOverReq.Header.Set("Content-Type", "application/json")
	restOverReq.Header.Set("Authorization", "Bearer secret-key")
	restOverRR := httptest.NewRecorder()
	h.ServeHTTP(restOverRR, restOverReq)
	if restOverRR.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("REST oversized body: got %d, want 413", restOverRR.Code)
	}

	mcpOverRR := postMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"_meta": statelessMeta,
			"name":  "publish_agent_update",
			"arguments": map[string]any{
				"title":   "Too Big",
				"content": strings.Repeat("a", int(app.MaxRequestBodyBytes)+1024),
			},
		},
	})
	if mcpOverRR.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("MCP oversized body: got %d, want 413", mcpOverRR.Code)
	}

	// Oversized 200,000-character cancel reason is rejected via MCP tasks/cancel and not persisted.
	pendEp := &episode.Episode{
		ID:         "ep_cancel_limit",
		Title:      "Cancel Limit Test",
		ScriptText: "Hello world.",
		Status:     episode.StatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if err := application.Store.Create(ctx, pendEp); err != nil {
		t.Fatal(err)
	}
	cancelRR := postMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tasks/cancel",
		"params": map[string]any{
			"_meta":  statelessMeta,
			"taskId": pendEp.ID,
			"reason": strings.Repeat("r", 200_000),
		},
	})
	var cancelResp map[string]any
	if err := json.Unmarshal(cancelRR.Body.Bytes(), &cancelResp); err != nil {
		t.Fatalf("decode cancel response (status %d): %v", cancelRR.Code, err)
	}
	if cancelResp["error"] == nil {
		t.Fatalf("expected error on 200k cancel reason, got %v", cancelResp)
	}
	afterCancel, err := application.Store.Get(ctx, pendEp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterCancel.Status != episode.StatusPending || afterCancel.ErrorMessage != "" {
		t.Fatalf("oversized cancel reason mutated episode: %+v", afterCancel)
	}

	// Internal store errors are sanitized on both REST and MCP (no raw store error leaked).
	origStore := application.Store
	secretErr := "sqlite internal secret path /var/lib/podcaster.db"
	application.Store = &failingEpisodeStore{Store: origStore, getErr: errors.New(secretErr)}
	defer func() { application.Store = origStore }()

	restErrReq := httptest.NewRequest(http.MethodGet, "/v1/episodes/"+pendEp.ID, nil)
	restErrReq.Header.Set("Authorization", "Bearer secret-key")
	restErrRR := httptest.NewRecorder()
	h.ServeHTTP(restErrRR, restErrReq)
	if restErrRR.Code != http.StatusInternalServerError {
		t.Fatalf("REST store error: got %d, want 500", restErrRR.Code)
	}
	if strings.Contains(restErrRR.Body.String(), secretErr) {
		t.Fatalf("REST leaked internal store error: %s", restErrRR.Body.String())
	}

	mcpToolErrRR := postMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"_meta": statelessMeta,
			"name":  "get_episode_status",
			"arguments": map[string]any{
				"episode_id": pendEp.ID,
			},
		},
	})
	var mcpToolResp map[string]any
	if err := json.Unmarshal(mcpToolErrRR.Body.Bytes(), &mcpToolResp); err != nil {
		t.Fatalf("decode MCP tool error response: %v (body=%s)", err, mcpToolErrRR.Body.String())
	}
	toolResult, _ := mcpToolResp["result"].(map[string]any)
	toolIsErr, _ := toolResult["isError"].(bool)
	if mcpToolResp["error"] == nil && !toolIsErr {
		t.Fatalf("expected MCP tool error or result.isError=true, got %+v", mcpToolResp)
	}
	if strings.Contains(mcpToolErrRR.Body.String(), secretErr) {
		t.Fatalf("MCP tool leaked internal store error: %s", mcpToolErrRR.Body.String())
	}

	mcpTaskErrRR := postMCP(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tasks/get",
		"params": map[string]any{
			"_meta":  statelessMeta,
			"taskId": pendEp.ID,
		},
	})
	var mcpTaskResp map[string]any
	if err := json.Unmarshal(mcpTaskErrRR.Body.Bytes(), &mcpTaskResp); err != nil {
		t.Fatalf("decode MCP tasks/get error response: %v (body=%s)", err, mcpTaskErrRR.Body.String())
	}
	if mcpTaskResp["error"] == nil {
		t.Fatalf("expected JSON-RPC error on MCP tasks/get store failure, got %+v", mcpTaskResp)
	}
	if strings.Contains(mcpTaskErrRR.Body.String(), secretErr) {
		t.Fatalf("MCP tasks/get leaked internal store error: %s", mcpTaskErrRR.Body.String())
	}
}
