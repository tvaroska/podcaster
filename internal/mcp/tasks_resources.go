package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/store"
)

const (
	// ProtocolVersion20260728 is the stateless MCP specification version supported on /mcp.
	ProtocolVersion20260728 = "2026-07-28"
	// ProtocolVersionMetaKey is the SEP-2575 per-request _meta key carrying the negotiated protocol version.
	ProtocolVersionMetaKey = "io.modelcontextprotocol/protocolVersion"
	// TasksExtensionURI identifies the SEP-2663 async Tasks extension advertised via capabilities.extensions.
	TasksExtensionURI = "io.modelcontextprotocol/tasks"
	// RelatedTaskMetaKey links tool call responses to their asynchronous synthesis task handle.
	RelatedTaskMetaKey = "io.modelcontextprotocol/related-task"
	// DefaultShowResourceSlug represents default-feed episodes (PodcastID == "") in podcast:// URIs.
	DefaultShowResourceSlug = "default"
	defaultTaskPollMs       = 5000
)

// TaskStatus is the SEP-2663 task lifecycle state mapped from durable Episode storage.
type TaskStatus string

const (
	TaskStatusWorking   TaskStatus = "working"
	TaskStatusCompleted TaskStatus = "completed"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCancelled TaskStatus = "cancelled"
)

// TaskHandle is the lightweight task reference returned when an async episode synthesis job is queued.
type TaskHandle struct {
	TaskID        string     `json:"taskId"`
	Status        TaskStatus `json:"status"`
	StatusMessage string     `json:"statusMessage,omitempty"`
	CreatedAt     string     `json:"createdAt"`
	LastUpdatedAt string     `json:"lastUpdatedAt"`
	PollInterval  int        `json:"pollInterval,omitempty"`
	ResourceURI   string     `json:"resourceUri"`
	ChaptersURI   string     `json:"chaptersUri"`
	TranscriptURI string     `json:"transcriptUri"`
}

// TaskState is the full SEP-2663 task representation returned by tasks/get, tasks/update, and tasks/cancel.
type TaskState struct {
	TaskHandle
	Episode GetStatusOutput `json:"episode"`
}

type TaskGetParams struct {
	mcpsdk.ParamsBase
	TaskID string `json:"taskId"`
}

type TaskUpdateParams struct {
	mcpsdk.ParamsBase
	TaskID      string             `json:"taskId"`
	Title       *string            `json:"title,omitempty"`
	Description *string            `json:"description,omitempty"`
	Category    *string            `json:"category,omitempty"`
	ImageURL    *string            `json:"image_url,omitempty"`
	Chapters    *[]episode.Chapter `json:"chapters,omitempty"`
}

type TaskCancelParams struct {
	mcpsdk.ParamsBase
	TaskID string `json:"taskId"`
	Reason string `json:"reason,omitempty"`
}

type TaskListParams struct {
	mcpsdk.ParamsBase
	Status    string `json:"status,omitempty"`
	PodcastID string `json:"podcast_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Offset    int    `json:"offset,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

type TaskResult struct {
	mcpsdk.ResultBase
	TaskState
}

type TaskListResult struct {
	mcpsdk.ResultBase
	Tasks      []TaskState `json:"tasks"`
	NextCursor string      `json:"nextCursor,omitempty"`
}

func encodeTaskCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodeTaskCursor(cursor string) (int, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(cursor))
	if err != nil {
		return 0, fmt.Errorf("invalid cursor")
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid cursor")
	}
	return n, nil
}

func showSlugForEpisode(podcastID string) string {
	if podcastID == "" {
		return DefaultShowResourceSlug
	}
	return podcastID
}

func episodeResourceURI(podcastID, episodeID string) string {
	return "podcast://shows/" + showSlugForEpisode(podcastID) + "/episodes/" + episodeID
}

func episodeTranscriptURI(podcastID, episodeID string) string {
	return episodeResourceURI(podcastID, episodeID) + "/transcript"
}

func episodeChaptersURI(podcastID, episodeID string) string {
	return episodeResourceURI(podcastID, episodeID) + "/chapters.json"
}

func mapEpisodeToTaskStatus(ep *episode.Episode) (TaskStatus, string) {
	switch ep.Status {
	case episode.StatusPending:
		return TaskStatusWorking, "Queued for Kokoro-82M synthesis"
	case episode.StatusProcessing:
		return TaskStatusWorking, "Synthesizing audio and mastering MP3"
	case episode.StatusReady:
		return TaskStatusCompleted, "Episode ready in RSS feed"
	case episode.StatusFailed:
		if episode.IsCancelledMessage(ep.ErrorMessage) {
			return TaskStatusCancelled, ep.ErrorMessage
		}
		if ep.ErrorMessage != "" {
			return TaskStatusFailed, ep.ErrorMessage
		}
		return TaskStatusFailed, "Synthesis failed"
	default:
		return TaskStatusWorking, string(ep.PublicStatus())
	}
}

func toTaskHandle(ep *episode.Episode) TaskHandle {
	status, msg := mapEpisodeToTaskStatus(ep)
	created := ep.CreatedAt.UTC().Format(time.RFC3339)
	updated := created
	if ep.PublishedAt != nil {
		updated = ep.PublishedAt.UTC().Format(time.RFC3339)
	}
	poll := 0
	if status == TaskStatusWorking {
		poll = defaultTaskPollMs
	}
	return TaskHandle{
		TaskID:        ep.ID,
		Status:        status,
		StatusMessage: msg,
		CreatedAt:     created,
		LastUpdatedAt: updated,
		PollInterval:  poll,
		ResourceURI:   episodeResourceURI(ep.PodcastID, ep.ID),
		ChaptersURI:   episodeChaptersURI(ep.PodcastID, ep.ID),
		TranscriptURI: episodeTranscriptURI(ep.PodcastID, ep.ID),
	}
}

func toTaskState(ep *episode.Episode) TaskState {
	return TaskState{
		TaskHandle: toTaskHandle(ep),
		Episode:    toStatusOutput(ep),
	}
}

func authorizeEpisodeAccess(ctx context.Context, a *app.App, ep *episode.Episode) error {
	p, err := principalFromContext(ctx)
	if err != nil {
		return err
	}
	if p.Role == auth.RoleDefaultSubmitter && defaultFeedDisabled(a) {
		return errors.New("forbidden: default feed is disabled")
	}
	if p.Role == auth.RoleDefaultSubmitter && ep.PodcastID != "" {
		return errors.New("forbidden: default submit key cannot access user podcast episode")
	}
	if p.Role == auth.RolePodcastSubmitter && ep.PodcastID != p.PodcastID {
		return errors.New("forbidden: submit key is scoped to podcast " + p.PodcastID)
	}
	return nil
}

func registerTaskMethods(s *mcpsdk.Server, a *app.App) error {
	if err := mcpsdk.AddReceivingCustomMethod(s, "tasks/get",
		func(ctx context.Context, _ *mcpsdk.ServerSession, params *TaskGetParams) (*TaskResult, error) {
			p, err := principalFromContext(ctx)
			if err != nil {
				return nil, err
			}
			if p.Role == auth.RoleDefaultSubmitter && defaultFeedDisabled(a) {
				return nil, errors.New("forbidden: default feed is disabled")
			}
			if params == nil || strings.TrimSpace(params.TaskID) == "" {
				return nil, fmt.Errorf("taskId is required")
			}
			id := strings.TrimSpace(params.TaskID)
			ep, err := a.Store.Get(ctx, id)
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/get", err, "task not found: "+id, "", "failed to load task")
			}
			if err := authorizeEpisodeAccess(ctx, a, ep); err != nil {
				return nil, err
			}
			return &TaskResult{TaskState: toTaskState(ep)}, nil
		}); err != nil {
		return fmt.Errorf("register tasks/get: %w", err)
	}

	if err := mcpsdk.AddReceivingCustomMethod(s, "tasks/update",
		func(ctx context.Context, _ *mcpsdk.ServerSession, params *TaskUpdateParams) (*TaskResult, error) {
			p, err := principalFromContext(ctx)
			if err != nil {
				return nil, err
			}
			if p.Role == auth.RoleDefaultSubmitter && defaultFeedDisabled(a) {
				return nil, errors.New("forbidden: default feed is disabled")
			}
			if params == nil || strings.TrimSpace(params.TaskID) == "" {
				return nil, fmt.Errorf("taskId is required")
			}
			id := strings.TrimSpace(params.TaskID)
			ep, err := a.Store.Get(ctx, id)
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/update load", err, "task not found: "+id, "", "failed to load task")
			}
			if err := authorizeEpisodeAccess(ctx, a, ep); err != nil {
				return nil, err
			}
			updated, err := a.UpdateEpisode(ctx, id, episode.UpdateInput{
				Title:       params.Title,
				Description: params.Description,
				Category:    params.Category,
				ImageURL:    params.ImageURL,
				Chapters:    params.Chapters,
			})
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/update", err, "task not found: "+id, "", "failed to update task")
			}
			return &TaskResult{TaskState: toTaskState(updated)}, nil
		}); err != nil {
		return fmt.Errorf("register tasks/update: %w", err)
	}

	if err := mcpsdk.AddReceivingCustomMethod(s, "tasks/cancel",
		func(ctx context.Context, _ *mcpsdk.ServerSession, params *TaskCancelParams) (*TaskResult, error) {
			p, err := principalFromContext(ctx)
			if err != nil {
				return nil, err
			}
			if p.Role == auth.RoleDefaultSubmitter && defaultFeedDisabled(a) {
				return nil, errors.New("forbidden: default feed is disabled")
			}
			if params == nil || strings.TrimSpace(params.TaskID) == "" {
				return nil, fmt.Errorf("taskId is required")
			}
			id := strings.TrimSpace(params.TaskID)
			ep, err := a.Store.Get(ctx, id)
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/cancel load", err, "task not found: "+id, "", "failed to load task")
			}
			if err := authorizeEpisodeAccess(ctx, a, ep); err != nil {
				return nil, err
			}
			cancelled, err := a.CancelEpisode(ctx, id, params.Reason)
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/cancel", err, "task not found: "+id, fmt.Sprintf("task %s cannot be cancelled in its current state", id), "failed to cancel task")
			}
			return &TaskResult{TaskState: toTaskState(cancelled)}, nil
		}); err != nil {
		return fmt.Errorf("register tasks/cancel: %w", err)
	}

	if err := mcpsdk.AddReceivingCustomMethod(s, "tasks/list",
		func(ctx context.Context, _ *mcpsdk.ServerSession, params *TaskListParams) (*TaskListResult, error) {
			if params == nil {
				params = &TaskListParams{}
			}
			p, err := principalFromContext(ctx)
			if err != nil {
				return nil, err
			}
			limit := params.Limit
			if limit <= 0 {
				limit = 50
			} else if limit > 100 {
				limit = 100
			}
			offset := params.Offset
			if offset < 0 {
				offset = 0
			}
			if strings.TrimSpace(params.Cursor) != "" {
				decoded, derr := decodeTaskCursor(params.Cursor)
				if derr != nil {
					return nil, derr
				}
				offset = decoded
			}
			filter := episode.ListFilter{
				PodcastID: strings.ToLower(strings.TrimSpace(params.PodcastID)),
				Offset:    offset,
			}
			if st := strings.ToLower(strings.TrimSpace(params.Status)); st != "" {
				switch TaskStatus(st) {
				case TaskStatusWorking:
					filter.Statuses = []episode.Status{episode.StatusPending, episode.StatusProcessing}
				case TaskStatusCompleted:
					filter.Status = episode.StatusReady
				case TaskStatusFailed:
					filter.Status = episode.StatusFailed
					cancelled := false
					filter.Cancelled = &cancelled
				case TaskStatusCancelled:
					filter.Status = episode.StatusFailed
					cancelled := true
					filter.Cancelled = &cancelled
				default:
					return &TaskListResult{Tasks: []TaskState{}}, nil
				}
			}
			switch p.Role {
			case auth.RoleDefaultSubmitter:
				if defaultFeedDisabled(a) {
					return nil, errors.New("forbidden: default feed is disabled")
				}
				if filter.PodcastID != "" {
					return nil, errors.New("forbidden: default submit key cannot list user podcast tasks")
				}
				filter.OnlyDefault = true
			case auth.RolePodcastSubmitter:
				if filter.PodcastID != "" && filter.PodcastID != p.PodcastID {
					return nil, errors.New("forbidden: submit key is scoped to podcast " + p.PodcastID)
				}
				filter.PodcastID = p.PodcastID
			}
			hasMore := false
			if limit < 100 {
				filter.Limit = limit + 1
			} else {
				filter.Limit = 100
			}
			eps, err := a.Store.List(ctx, filter)
			if err != nil {
				return nil, mapMethodError(a, "mcp tasks/list", err, "", "", "failed to list tasks")
			}
			if limit < 100 {
				if len(eps) > limit {
					hasMore = true
					eps = eps[:limit]
				}
			} else if len(eps) == 100 {
				peekFilter := filter
				peekFilter.Limit = 1
				peekFilter.Offset = offset + 100
				peek, perr := a.Store.List(ctx, peekFilter)
				if perr != nil {
					return nil, mapMethodError(a, "mcp tasks/list peek", perr, "", "", "failed to list tasks")
				}
				hasMore = len(peek) > 0
			}
			tasks := make([]TaskState, 0, len(eps))
			for _, ep := range eps {
				tasks = append(tasks, toTaskState(ep))
			}
			res := &TaskListResult{Tasks: tasks}
			if hasMore {
				res.NextCursor = encodeTaskCursor(offset + len(eps))
			}
			return res, nil
		}); err != nil {
		return fmt.Errorf("register tasks/list: %w", err)
	}
	return nil
}

func registerResources(s *mcpsdk.Server, a *app.App) {
	s.AddResource(&mcpsdk.Resource{
		URI:         "podcast://shows",
		Name:        "shows",
		Title:       "Authorized Podcast Shows",
		Description: "JSON catalog of private podcast shows visible to the authenticated principal.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
		p, err := principalFromContext(ctx)
		if err != nil {
			return nil, err
		}
		type showSummary struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description,omitempty"`
			Author      string `json:"author,omitempty"`
			FeedURL     string `json:"feed_url"`
		}
		shows := make([]showSummary, 0)
		if !defaultFeedDisabled(a) && (p.Role == auth.RoleAdmin || p.Role == auth.RoleDefaultSubmitter) {
			shows = append(shows, showSummary{
				ID:          DefaultShowResourceSlug,
				Title:       a.Cfg.PodcastTitle,
				Description: a.Cfg.PodcastDescription,
				Author:      a.Cfg.PodcastAuthor,
				FeedURL:     a.Cfg.PublicBaseURL + "/podcast.xml",
			})
		}
		switch p.Role {
		case auth.RoleAdmin:
			list, err := a.Store.ListPodcasts(ctx)
			if err != nil {
				return nil, mapMethodError(a, "mcp resource shows", err, "", "", "failed to list shows")
			}
			for _, sh := range list {
				shows = append(shows, showSummary{
					ID:          sh.ID,
					Title:       sh.Title,
					Description: sh.Description,
					Author:      sh.Author,
					FeedURL:     a.Cfg.PublicBaseURL + sh.FeedPath(),
				})
			}
		case auth.RolePodcastSubmitter:
			sh, err := a.Store.GetPodcast(ctx, p.PodcastID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil, mcpsdk.ResourceNotFoundError(req.Params.URI)
				}
				return nil, mapMethodError(a, "mcp resource show", err, "", "", "failed to load show")
			}
			shows = append(shows, showSummary{
				ID:          sh.ID,
				Title:       sh.Title,
				Description: sh.Description,
				Author:      sh.Author,
				FeedURL:     a.Cfg.PublicBaseURL + sh.FeedPath(),
			})
		}
		raw, err := json.Marshal(map[string]any{"shows": shows})
		if err != nil {
			return nil, err
		}
		return &mcpsdk.ReadResourceResult{
			Cacheable: mcpsdk.Cacheable{TTLMs: 30_000, CacheScope: "private"},
			Contents: []*mcpsdk.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "application/json",
				Text:     string(raw),
			}},
		}, nil
	})

	readEpisodeResource := func(ctx context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
		p, err := principalFromContext(ctx)
		if err != nil {
			return nil, err
		}
		uri := req.Params.URI
		showID, epID, sub, ok := parseEpisodeResourceURI(uri)
		if !ok {
			return nil, mcpsdk.ResourceNotFoundError(uri)
		}
		// Authorize show scope before hitting the store so cross-tenant probes cannot
		// enumerate episode IDs or trigger unauthorized store reads.
		switch p.Role {
		case auth.RoleDefaultSubmitter:
			if defaultFeedDisabled(a) {
				return nil, errors.New("forbidden: default feed is disabled")
			}
			if showID != DefaultShowResourceSlug {
				return nil, errors.New("forbidden: default submit key cannot access user podcast episode")
			}
		case auth.RolePodcastSubmitter:
			if showID != p.PodcastID {
				return nil, errors.New("forbidden: submit key is scoped to podcast " + p.PodcastID)
			}
		}
		if defaultFeedDisabled(a) && showID == DefaultShowResourceSlug {
			return nil, mcpsdk.ResourceNotFoundError(uri)
		}
		ep, err := a.Store.Get(ctx, epID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, mcpsdk.ResourceNotFoundError(uri)
			}
			return nil, mapMethodError(a, "mcp resource episode", err, "", "", "failed to load episode")
		}
		if showSlugForEpisode(ep.PodcastID) != showID {
			return nil, mcpsdk.ResourceNotFoundError(uri)
		}
		if err := authorizeEpisodeAccess(ctx, a, ep); err != nil {
			return nil, err
		}

		ttl := 15_000
		if ep.Status == episode.StatusReady {
			ttl = 300_000
		}

		switch sub {
		case "":
			type episodeResourceDoc struct {
				GetStatusOutput
				TranscriptURI string `json:"transcript_uri"`
				ChaptersURI   string `json:"chapters_uri"`
				TaskID        string `json:"task_id"`
			}
			doc := episodeResourceDoc{
				GetStatusOutput: toStatusOutput(ep),
				TranscriptURI:   episodeTranscriptURI(ep.PodcastID, ep.ID),
				ChaptersURI:     episodeChaptersURI(ep.PodcastID, ep.ID),
				TaskID:          ep.ID,
			}
			raw, err := json.Marshal(doc)
			if err != nil {
				return nil, err
			}
			return &mcpsdk.ReadResourceResult{
				Cacheable: mcpsdk.Cacheable{TTLMs: ttl, CacheScope: "private"},
				Contents: []*mcpsdk.ResourceContents{{
					URI:      uri,
					MIMEType: "application/json",
					Text:     string(raw),
				}},
			}, nil

		case "transcript":
			return &mcpsdk.ReadResourceResult{
				Cacheable: mcpsdk.Cacheable{TTLMs: ttl, CacheScope: "private"},
				Contents: []*mcpsdk.ResourceContents{{
					URI:      uri,
					MIMEType: "text/plain; charset=utf-8",
					Text:     ep.ScriptText,
				}},
			}, nil

		case "chapters.json":
			type jsonChapter struct {
				StartTime float64 `json:"startTime"`
				Title     string  `json:"title"`
				URL       string  `json:"url,omitempty"`
				Img       string  `json:"img,omitempty"`
			}
			chapters := make([]jsonChapter, 0, len(ep.Chapters))
			for _, ch := range ep.Chapters {
				chapters = append(chapters, jsonChapter{
					StartTime: ch.StartSeconds,
					Title:     ch.Title,
					URL:       ch.URL,
					Img:       ch.ImageURL,
				})
			}
			raw, err := json.Marshal(map[string]any{
				"version":  "1.2.0",
				"chapters": chapters,
			})
			if err != nil {
				return nil, err
			}
			return &mcpsdk.ReadResourceResult{
				Cacheable: mcpsdk.Cacheable{TTLMs: ttl, CacheScope: "private"},
				Contents: []*mcpsdk.ResourceContents{{
					URI:      uri,
					MIMEType: "application/json+chapters",
					Text:     string(raw),
				}},
			}, nil
		default:
			return nil, mcpsdk.ResourceNotFoundError(uri)
		}
	}

	s.AddResourceTemplate(&mcpsdk.ResourceTemplate{
		URITemplate: "podcast://shows/{show_id}/episodes/{episode_id}",
		Name:        "episode_metadata",
		Title:       "Episode Metadata",
		Description: "Episode metadata, synthesis status, chapters, and linked transcript/chapter resource URIs. Use show_id='default' for the default feed.",
		MIMEType:    "application/json",
	}, readEpisodeResource)

	s.AddResourceTemplate(&mcpsdk.ResourceTemplate{
		URITemplate: "podcast://shows/{show_id}/episodes/{episode_id}/transcript",
		Name:        "episode_transcript",
		Title:       "Episode Transcript",
		Description: "Full script/transcript text for a podcast episode.",
		MIMEType:    "text/plain",
	}, readEpisodeResource)

	s.AddResourceTemplate(&mcpsdk.ResourceTemplate{
		URITemplate: "podcast://shows/{show_id}/episodes/{episode_id}/chapters.json",
		Name:        "episode_chapters",
		Title:       "Episode Chapters (Podcasting 2.0 JSON)",
		Description: "Podcasting 2.0 JSON Chapters document (version 1.2.0) for a podcast episode.",
		MIMEType:    "application/json+chapters",
	}, readEpisodeResource)
}

func parseEpisodeResourceURI(uri string) (showID, episodeID, subresource string, ok bool) {
	const prefix = "podcast://shows/"
	if !strings.HasPrefix(uri, prefix) {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(uri, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) != 3 && len(parts) != 4 {
		return "", "", "", false
	}
	if parts[1] != "episodes" {
		return "", "", "", false
	}
	showID = strings.ToLower(strings.TrimSpace(parts[0]))
	episodeID = strings.TrimSpace(parts[2])
	if showID == "" || episodeID == "" || strings.Contains(showID, "..") || strings.Contains(episodeID, "..") {
		return "", "", "", false
	}
	if len(parts) == 4 {
		subresource = parts[3]
		if subresource != "transcript" && subresource != "chapters.json" {
			return "", "", "", false
		}
	}
	return showID, episodeID, subresource, true
}

func setCacheablePolicy(_ context.Context, req mcpsdk.Request, c *mcpsdk.Cacheable) {
	if c.CacheScope != "" {
		return
	}
	switch req.(type) {
	case *mcpsdk.ListResourcesRequest, *mcpsdk.ReadResourceRequest:
		c.TTLMs = 30_000
		c.CacheScope = "private"
	default:
		c.TTLMs = 300_000
		c.CacheScope = "public"
	}
}
