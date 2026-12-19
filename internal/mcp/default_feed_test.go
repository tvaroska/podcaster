package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/podcast"
)

func TestDefaultFeedCanBeDisabled(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	application, adminClient := testSession(t)
	application.Cfg.DisableDefaultFeed = true
	application.Cfg.AdminAPIKey = "admin-key"

	show, err := application.CreatePodcast(ctx, podcast.CreateInput{
		ID:    "alice",
		Title: "Alice Show",
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	defClient := connectTaskClient(t, srv, auth.WithPrincipal(ctx, auth.Principal{Role: auth.RoleDefaultSubmitter}))

	// 1. Admin publish_agent_update without podcast_id is refused.
	pubRes, err := adminClient.CallTool(ctx, &mcpsdk.CallToolParams{
		Name: "publish_agent_update",
		Arguments: map[string]any{
			"title":   "Default Blocked",
			"content": "Good morning. Default feed is turned off here.",
		},
	})
	if err != nil {
		t.Fatalf("CallTool publish_agent_update: %v", err)
	}
	if !pubRes.IsError {
		t.Fatalf("expected IsError=true when publishing to disabled default feed, got %+v", pubRes)
	}

	// 2. Default submit key publish_agent_update and list_episodes are refused.
	defPub, err := defClient.CallTool(ctx, &mcpsdk.CallToolParams{
		Name: "publish_agent_update",
		Arguments: map[string]any{
			"title":   "Default Key Blocked",
			"content": "Good morning. Default key must be blocked when disabled.",
		},
	})
	if err != nil || !defPub.IsError {
		t.Fatalf("expected default-key publish error, got res=%+v err=%v", defPub, err)
	}
	defList, err := defClient.CallTool(ctx, &mcpsdk.CallToolParams{
		Name: "list_episodes",
	})
	if err != nil || !defList.IsError {
		t.Fatalf("expected default-key list_episodes error, got res=%+v err=%v", defList, err)
	}

	// 3. podcast://shows omits "default" and keeps named shows.
	showsRes, err := adminClient.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "podcast://shows"})
	if err != nil {
		t.Fatalf("ReadResource podcast://shows: %v", err)
	}
	if len(showsRes.Contents) != 1 {
		t.Fatalf("expected 1 resource content, got %d", len(showsRes.Contents))
	}
	var payload struct {
		Shows []struct {
			ID      string `json:"id"`
			FeedURL string `json:"feed_url"`
		} `json:"shows"`
	}
	if err := json.Unmarshal([]byte(showsRes.Contents[0].Text), &payload); err != nil {
		t.Fatalf("unmarshal shows: %v", err)
	}
	if len(payload.Shows) != 1 || payload.Shows[0].ID != show.ID {
		t.Fatalf("expected only named show [%s] in podcast://shows, got %+v", show.ID, payload.Shows)
	}
	if strings.Contains(showsRes.Contents[0].Text, `"/podcast.xml"`) {
		t.Fatalf("disabled default feed URL leaked into podcast://shows: %s", showsRes.Contents[0].Text)
	}

	// 4. Reading a default-show episode resource fails cleanly when default feed is disabled.
	if _, err := adminClient.ReadResource(ctx, &mcpsdk.ReadResourceParams{
		URI: "podcast://shows/default/episodes/ep_any",
	}); err == nil {
		t.Fatal("expected error reading default show episode resource when default feed is disabled")
	}

	// 4b. Disabled default submitter is blocked on tasks/get, tasks/update, tasks/cancel before Store.Get
	// so nonexistent episode IDs return forbidden rather than leaking existence via "task not found".
	if _, err := mcpsdk.CallCustomMethod[*TaskGetParams, *TaskResult](ctx, defClient, "tasks/get", &TaskGetParams{TaskID: "ep_does_not_exist"}); err == nil || !strings.Contains(err.Error(), "default feed is disabled") {
		t.Fatalf("tasks/get as disabled default submitter on missing ID = %v, want forbidden default-feed-disabled error", err)
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskUpdateParams, *TaskResult](ctx, defClient, "tasks/update", &TaskUpdateParams{TaskID: "ep_does_not_exist"}); err == nil || !strings.Contains(err.Error(), "default feed is disabled") {
		t.Fatalf("tasks/update as disabled default submitter on missing ID = %v, want forbidden default-feed-disabled error", err)
	}
	if _, err := mcpsdk.CallCustomMethod[*TaskCancelParams, *TaskResult](ctx, defClient, "tasks/cancel", &TaskCancelParams{TaskID: "ep_does_not_exist"}); err == nil || !strings.Contains(err.Error(), "default feed is disabled") {
		t.Fatalf("tasks/cancel as disabled default submitter on missing ID = %v, want forbidden default-feed-disabled error", err)
	}

	// 5. Named-show publish_agent_update still succeeds.
	okRes, err := adminClient.CallTool(ctx, &mcpsdk.CallToolParams{
		Name: "publish_agent_update",
		Arguments: map[string]any{
			"podcast_id": "alice",
			"title":      "Alice Allowed",
			"content":    "Good morning Alice. Named show publishing remains active.",
		},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("named-show publish_agent_update failed: res=%+v err=%v", okRes, err)
	}
}
