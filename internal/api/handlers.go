package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/rss"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
)

const (
	maxBody           = 8 << 20 // 8 MiB JSON body (allows up to 5 MiB base64 inline image)
	feedPageSize      = 100
	coverWriteTimeout = 15 * time.Second
)

type Handler struct {
	App   *app.App
	Cfg   *config.Config
	Cover []byte
	Log   *slog.Logger
	MCP   http.Handler
}

func (h *Handler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) feed() auth.FeedCreds {
	return auth.FeedCreds{
		Username: h.Cfg.FeedUsername,
		Password: h.Cfg.FeedPassword,
		Token:    h.Cfg.FeedToken,
	}
}

func (h *Handler) Router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /readyz", h.readyz)
	mux.HandleFunc("POST /v1/episodes", h.requireAgent(h.createEpisode))
	mux.HandleFunc("GET /v1/episodes", h.requireAgent(h.listEpisodes))
	mux.HandleFunc("GET /v1/episodes/{id}", h.requireAgent(h.getEpisode))
	mux.HandleFunc("PATCH /v1/episodes/{id}", h.requireAgent(h.updateEpisode))
	mux.HandleFunc("PUT /v1/episodes/{id}", h.requireAgent(h.updateEpisode))
	mux.HandleFunc("POST /v1/podcasts", h.requireAgent(h.createPodcast))
	mux.HandleFunc("GET /v1/podcasts", h.requireAgent(h.listPodcasts))
	mux.HandleFunc("GET /v1/podcasts/{id}", h.requireAgent(h.getPodcast))
	mux.HandleFunc("PATCH /v1/podcasts/{id}", h.requireAgent(h.updatePodcast))
	mux.HandleFunc("PUT /v1/podcasts/{id}", h.requireAgent(h.updatePodcast))
	mux.HandleFunc("POST /v1/podcasts/{id}/rotate", h.requireAgent(h.rotatePodcast))
	mux.HandleFunc("POST /v1/podcasts/{id}/episodes", h.requireAgent(h.createPodcastEpisode))
	mux.HandleFunc("GET /podcast.xml", h.requireFeed(h.podcastXML))
	mux.HandleFunc("HEAD /podcast.xml", h.requireFeed(h.podcastXML))
	mux.HandleFunc("GET /feed.xml", h.requireFeed(h.podcastXML))
	mux.HandleFunc("HEAD /feed.xml", h.requireFeed(h.podcastXML))
	mux.HandleFunc("GET /episodes/{id}/chapters.json", h.requireFeed(h.chaptersJSON))
	mux.HandleFunc("HEAD /episodes/{id}/chapters.json", h.requireFeed(h.chaptersJSON))
	mux.HandleFunc("GET /episodes/{id}/cover.png", h.episodeCover)
	mux.HandleFunc("HEAD /episodes/{id}/cover.png", h.episodeCover)
	mux.HandleFunc("GET /audio/{file}", h.requireFeed(h.audio))
	mux.HandleFunc("HEAD /audio/{file}", h.requireFeed(h.audio))
	mux.HandleFunc("GET /cover.png", h.cover)
	mux.HandleFunc("HEAD /cover.png", h.cover)
	mux.HandleFunc("GET /p/{id}/podcast.xml", h.requirePodcastFeed(h.podcastXML))
	mux.HandleFunc("HEAD /p/{id}/podcast.xml", h.requirePodcastFeed(h.podcastXML))
	mux.HandleFunc("GET /p/{id}/feed.xml", h.requirePodcastFeed(h.podcastXML))
	mux.HandleFunc("HEAD /p/{id}/feed.xml", h.requirePodcastFeed(h.podcastXML))
	mux.HandleFunc("GET /p/{id}/episodes/{ep}/chapters.json", h.requirePodcastFeed(h.chaptersJSON))
	mux.HandleFunc("HEAD /p/{id}/episodes/{ep}/chapters.json", h.requirePodcastFeed(h.chaptersJSON))
	mux.HandleFunc("GET /p/{id}/episodes/{ep}/cover.png", h.episodeCover)
	mux.HandleFunc("HEAD /p/{id}/episodes/{ep}/cover.png", h.episodeCover)
	mux.HandleFunc("GET /p/{id}/audio/{file}", h.requirePodcastFeed(h.audio))
	mux.HandleFunc("HEAD /p/{id}/audio/{file}", h.requirePodcastFeed(h.audio))
	mux.HandleFunc("GET /p/{id}/cover.png", h.cover)
	mux.HandleFunc("HEAD /p/{id}/cover.png", h.cover)
	if h.MCP != nil {
		mcp := h.requireAgentHandler(h.MCP)
		mux.Handle("GET /mcp", mcp)
		mux.Handle("POST /mcp", mcp)
		mux.Handle("DELETE /mcp", mcp)
	}
	return logging(h.logger(), mux)
}

func (h *Handler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) readyz(w http.ResponseWriter, r *http.Request) {
	if err := h.App.Store.Ping(r.Context()); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unready", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func requirePrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok || (p.Role != auth.RoleAdmin && p.Role != auth.RoleDefaultSubmitter && p.Role != auth.RolePodcastSubmitter) {
		writeJSON(w, http.StatusUnauthorized, errorBody("missing authenticated principal"))
		return auth.Principal{}, false
	}
	return p, true
}

func (h *Handler) createEpisode(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	var in episode.CreateInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
		return
	}
	podcastID := strings.ToLower(strings.TrimSpace(in.PodcastID))
	switch p.Role {
	case auth.RoleDefaultSubmitter:
		if podcastID != "" {
			writeError(w, http.StatusForbidden, "forbidden", "default submit key cannot publish to a user podcast", "podcast_id")
			return
		}
	case auth.RolePodcastSubmitter:
		if podcastID == "" {
			in.PodcastID = p.PodcastID
		} else if podcastID != p.PodcastID {
			writeError(w, http.StatusForbidden, "forbidden", "submit key is scoped to podcast "+p.PodcastID, "podcast_id")
			return
		}
	}
	h.enqueueEpisode(w, r, in)
}

func (h *Handler) createPodcastEpisode(w http.ResponseWriter, r *http.Request) {
	pathID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == pathID) {
		writeError(w, http.StatusForbidden, "forbidden", "not authorized to publish to this podcast", "podcast_id")
		return
	}
	var in episode.CreateInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
		return
	}
	if in.PodcastID != "" && strings.ToLower(strings.TrimSpace(in.PodcastID)) != pathID {
		ve := &episode.ValidationError{Field: "podcast_id", Message: "podcast_id in body does not match URL path"}
		writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
		return
	}
	in.PodcastID = pathID
	h.enqueueEpisode(w, r, in)
}

func (h *Handler) enqueueEpisode(w http.ResponseWriter, r *http.Request, in episode.CreateInput) {
	ep, err := h.App.CreateEpisode(r.Context(), in)
	deferred := false
	if err != nil {
		var de *app.DeferredEnqueueError
		if errors.As(err, &de) && ep != nil {
			h.logger().Warn("create episode enqueue deferred", "episode_id", ep.ID, "err", de.Err)
			deferred = true
		} else {
			var ve *episode.ValidationError
			if errors.As(err, &ve) {
				writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
				return
			}
			h.logger().Error("create episode", "err", err)
			writeJSON(w, http.StatusInternalServerError, errorBody("failed to enqueue episode"))
			return
		}
	}
	body := map[string]any{
		"episode_id": ep.ID,
		"status":     ep.PublicStatus(),
		"created_at": ep.CreatedAt.UTC().Format(time.RFC3339),
	}
	if ep.PodcastID != "" {
		body["podcast_id"] = ep.PodcastID
	}
	if deferred {
		body["deferred"] = true
	}
	writeJSON(w, http.StatusAccepted, body)
}

func (h *Handler) createPodcast(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "admin key required to create podcasts", "")
		return
	}
	var in podcast.CreateInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
		return
	}
	show, err := h.App.CreatePodcast(r.Context(), in)
	if err != nil {
		var ve *episode.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
			return
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			writeJSON(w, http.StatusConflict, errorBody("podcast already exists"))
			return
		}
		h.logger().Error("create podcast", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to create podcast"))
		return
	}
	writeJSON(w, http.StatusCreated, h.podcastJSON(show))
}

func (h *Handler) listPodcasts(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "admin key required to list podcasts", "")
		return
	}
	list, err := h.App.Store.ListPodcasts(r.Context())
	if err != nil {
		h.logger().Error("list podcasts", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to list podcasts"))
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, show := range list {
		out = append(out, h.podcastJSON(show))
	}
	writeJSON(w, http.StatusOK, map[string]any{"podcasts": out})
}

func (h *Handler) getPodcast(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == id) {
		writeError(w, http.StatusForbidden, "forbidden", "not authorized to view this podcast", "")
		return
	}
	show, err := h.App.Store.GetPodcast(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("podcast not found"))
			return
		}
		h.logger().Error("get podcast", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to load podcast"))
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show))
}

func (h *Handler) updatePodcast(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == id) {
		writeError(w, http.StatusForbidden, "forbidden", "not authorized to update this podcast", "")
		return
	}
	var in podcast.UpdateInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
		return
	}
	show, err := h.App.UpdatePodcast(r.Context(), id, in)
	if err != nil {
		var ve *episode.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("podcast not found"))
			return
		}
		h.logger().Error("update podcast", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to update podcast"))
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show))
}

func (h *Handler) rotatePodcast(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == id) {
		writeError(w, http.StatusForbidden, "forbidden", "not authorized to rotate credentials for this podcast", "")
		return
	}
	var opts podcast.RotateOptions
	if r.Body != nil {
		if err := decodeJSON(r, &opts); err != nil {
			if !errors.Is(err, io.EOF) {
				writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
				return
			}
			opts = podcast.RotateOptions{RotateListener: true}
		}
	} else {
		opts = podcast.RotateOptions{RotateListener: true}
	}
	show, err := h.App.RotatePodcastCredentials(r.Context(), id, opts)
	if err != nil {
		var ve *episode.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("podcast not found"))
			return
		}
		h.logger().Error("rotate podcast credentials", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to rotate podcast credentials"))
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show))
}

func (h *Handler) podcastJSON(p *podcast.Podcast) map[string]any {
	base := h.Cfg.PublicBaseURL
	if h.App != nil && h.App.Cfg != nil && h.App.Cfg.PublicBaseURL != "" {
		base = h.App.Cfg.PublicBaseURL
	}
	feed := base + p.FeedPath()
	subscribe := feed
	if u, err := url.Parse(feed); err == nil {
		u.User = url.UserPassword(p.Username, p.Password)
		subscribe = u.String()
	}
	return map[string]any{
		"id":            p.ID,
		"title":         p.Title,
		"description":   p.Description,
		"author":        p.Author,
		"image_url":     p.ImageURL,
		"username":      p.Username,
		"password":      p.Password,
		"token":         p.Token,
		"submit_key":    p.SubmitKey,
		"feed_url":      feed,
		"subscribe_url": subscribe,
		"created_at":    p.CreatedAt.UTC().Format(time.RFC3339),
	}
}

func (h *Handler) listEpisodes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit > 100 {
		limit = 100
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	onlyDefaultVal := strings.ToLower(strings.TrimSpace(q.Get("only_default")))
	onlyDefault := onlyDefaultVal == "true" || onlyDefaultVal == "1"
	filter := episode.ListFilter{
		Status:      episode.Status(strings.ToUpper(strings.TrimSpace(q.Get("status")))),
		PodcastID:   strings.ToLower(strings.TrimSpace(q.Get("podcast_id"))),
		OnlyDefault: onlyDefault,
		Limit:       limit,
		Offset:      offset,
	}
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	switch p.Role {
	case auth.RoleDefaultSubmitter:
		if filter.PodcastID != "" {
			writeError(w, http.StatusForbidden, "forbidden", "default submit key cannot list episodes for a user podcast", "podcast_id")
			return
		}
		filter.OnlyDefault = true
	case auth.RolePodcastSubmitter:
		if filter.OnlyDefault || (filter.PodcastID != "" && filter.PodcastID != p.PodcastID) {
			writeError(w, http.StatusForbidden, "forbidden", "submit key is scoped to podcast "+p.PodcastID, "podcast_id")
			return
		}
		filter.PodcastID = p.PodcastID
	}
	list, err := h.App.Store.List(r.Context(), filter)
	if err != nil {
		h.logger().Error("list episodes", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to list episodes"))
		return
	}
	type item struct {
		EpisodeID       string            `json:"episode_id"`
		PodcastID       string            `json:"podcast_id,omitempty"`
		Title           string            `json:"title"`
		Description     string            `json:"description,omitempty"`
		Status          string            `json:"status"`
		Category        string            `json:"category,omitempty"`
		ImageURL        string            `json:"image_url,omitempty"`
		Chapters        []episode.Chapter `json:"chapters,omitempty"`
		DurationSeconds float64           `json:"duration_seconds,omitempty"`
		CreatedAt       string            `json:"created_at"`
	}
	out := make([]item, 0, len(list))
	for _, ep := range list {
		out = append(out, item{
			EpisodeID:       ep.ID,
			PodcastID:       ep.PodcastID,
			Title:           ep.Title,
			Description:     ep.Description,
			Status:          string(ep.PublicStatus()),
			Category:        ep.Category,
			ImageURL:        ep.ImageURL,
			Chapters:        ep.Chapters,
			DurationSeconds: ep.DurationSeconds,
			CreatedAt:       ep.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"episodes": out})
}

func (h *Handler) getEpisode(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	ep, err := h.App.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("episode not found"))
			return
		}
		h.logger().Error("get episode", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to load episode"))
		return
	}
	if p.Role == auth.RoleDefaultSubmitter && ep.PodcastID != "" {
		writeError(w, http.StatusForbidden, "forbidden", "default submit key cannot access user podcast episode", "")
		return
	}
	if p.Role == auth.RolePodcastSubmitter && ep.PodcastID != p.PodcastID {
		writeError(w, http.StatusForbidden, "forbidden", "submit key is scoped to podcast "+p.PodcastID, "")
		return
	}
	writeJSON(w, http.StatusOK, episodeStatusJSON(ep))
}

func (h *Handler) updateEpisode(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	ep, err := h.App.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("episode not found"))
			return
		}
		h.logger().Error("get episode for update", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to load episode"))
		return
	}
	if p.Role == auth.RoleDefaultSubmitter && ep.PodcastID != "" {
		writeError(w, http.StatusForbidden, "forbidden", "default submit key cannot update user podcast episode", "")
		return
	}
	if p.Role == auth.RolePodcastSubmitter && ep.PodcastID != p.PodcastID {
		writeError(w, http.StatusForbidden, "forbidden", "submit key is scoped to podcast "+p.PodcastID, "")
		return
	}
	var in episode.UpdateInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
		return
	}
	updated, err := h.App.UpdateEpisode(r.Context(), id, in)
	if err != nil {
		var ve *episode.ValidationError
		if errors.As(err, &ve) {
			writeJSON(w, http.StatusUnprocessableEntity, errorBody(ve.Error()))
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorBody("episode not found"))
			return
		}
		h.logger().Error("update episode", "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody("failed to update episode"))
		return
	}
	writeJSON(w, http.StatusOK, episodeStatusJSON(updated))
}

func episodeStatusJSON(ep *episode.Episode) map[string]any {
	out := map[string]any{
		"episode_id":       ep.ID,
		"podcast_id":       ep.PodcastID,
		"title":            ep.Title,
		"description":      ep.Description,
		"status":           ep.PublicStatus(),
		"category":         ep.Category,
		"voice_id":         ep.VoiceID,
		"image_url":        ep.ImageURL,
		"duration_seconds": ep.DurationSeconds,
		"file_size_bytes":  ep.FileSizeBytes,
		"error_message":    ep.ErrorMessage,
		"created_at":       ep.CreatedAt.UTC().Format(time.RFC3339),
		"published_at":     formatTime(ep.PublishedAt),
	}
	if len(ep.Chapters) > 0 {
		out["chapters"] = ep.Chapters
	}
	return out
}

func (h *Handler) podcastXML(w http.ResponseWriter, r *http.Request) {
	base := h.Cfg.PublicBaseURL
	if h.App != nil && h.App.Cfg != nil && h.App.Cfg.PublicBaseURL != "" {
		base = h.App.Cfg.PublicBaseURL
	}
	filter := episode.ListFilter{Status: episode.StatusReady, Limit: 100}
	ch := rss.Channel{
		Title:       h.Cfg.PodcastTitle,
		Link:        base,
		Description: h.Cfg.PodcastDescription,
		Language:    h.Cfg.PodcastLanguage,
		Author:      h.Cfg.PodcastAuthor,
		OwnerEmail:  h.Cfg.PodcastOwnerEmail,
		Category:    h.Cfg.PodcastCategory,
		Explicit:    h.Cfg.PodcastExplicit,
		ImageURL:    h.Cfg.CoverURL(),
		FeedURL:     base + "/podcast.xml",
	}
	opt := rss.Options{
		BaseURL:      base,
		Token:        h.feed().ExpectedToken(),
		ChaptersPath: "/episodes",
		CoverURL:     ch.ImageURL,
	}
	if show := podcastFrom(r); show != nil {
		filter.PodcastID = show.ID
		ch.Title = show.Title
		ch.Description = show.Description
		if show.Author != "" {
			ch.Author = show.Author
		}
		ch.Link = base + "/p/" + show.ID
		ch.FeedURL = base + show.FeedPath()
		coverURL := base + show.CoverPath()
		if show.ImageURL != "" {
			coverURL = show.ImageURL
		}
		ch.ImageURL = coverURL
		opt.CoverURL = coverURL
		opt.Token = show.Token
		opt.AudioPath = show.AudioPath()
		opt.ChaptersPath = "/p/" + show.ID + "/episodes"
	} else {
		filter.OnlyDefault = true
	}
	var list []*episode.Episode
	seen := make(map[string]struct{})
	for offset := 0; ; offset += feedPageSize {
		filter.Limit = feedPageSize
		filter.Offset = offset
		page, err := h.App.Store.List(r.Context(), filter)
		if err != nil {
			h.logger().Error("feed list", "err", err)
			http.Error(w, "feed unavailable", http.StatusInternalServerError)
			return
		}
		for _, ep := range page {
			if _, dup := seen[ep.ID]; dup {
				continue
			}
			seen[ep.ID] = struct{}{}
			list = append(list, ep)
		}
		if len(page) < feedPageSize {
			break
		}
	}
	body, err := rss.Build(ch, list, opt)
	if err != nil {
		http.Error(w, "feed render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (h *Handler) chaptersJSON(w http.ResponseWriter, r *http.Request) {
	var podcastID string
	if show := podcastFrom(r); show != nil {
		podcastID = show.ID
	}
	epID := strings.TrimSpace(r.PathValue("ep"))
	if epID == "" {
		epID = strings.TrimSpace(r.PathValue("id"))
	}
	if epID == "" {
		http.NotFound(w, r)
		return
	}
	ep, err := h.App.Store.Get(r.Context(), epID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger().Error("load episode for chapters", "err", err, "episode_id", epID)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if ep.PodcastID != podcastID {
		http.NotFound(w, r)
		return
	}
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
	w.Header().Set("Content-Type", "application/json+chapters; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":  "1.2.0",
		"chapters": chapters,
	})
}

func (h *Handler) audio(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	id, ok := parseAudioFile(file)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ep, err := h.App.Store.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if ep.Status != episode.StatusReady || ep.AudioURI == "" {
		http.NotFound(w, r)
		return
	}
	if show := podcastFrom(r); show != nil {
		if ep.PodcastID != show.ID {
			http.NotFound(w, r)
			return
		}
	} else if ep.PodcastID != "" {
		http.NotFound(w, r)
		return
	}

	// If storage backend supports signed URLs, redirect client directly to object storage (e.g. GCS).
	if signer, ok := h.App.Storage.(storage.URLSigner); ok {
		signedURL, err := signer.SignedURL(r.Context(), ep.AudioURI, storage.SignedURLOptions{
			Expiry: 30 * time.Minute,
			Method: r.Method,
		})
		if err == nil && signedURL != "" {
			http.Redirect(w, r, signedURL, http.StatusTemporaryRedirect)
			return
		}
		if err != nil {
			h.logger().Debug("storage URL signing unavailable, falling back to proxy stream", "err", err)
		}
	}

	obj, err := h.App.Storage.Open(r.Context(), ep.AudioURI)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger().Error("open audio", "err", err, "key", ep.AudioURI)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	defer obj.Close()
	meta := obj.Stat()
	ct := ep.ContentType
	if ct == "" {
		ct = meta.ContentType
	}
	if ct == "" {
		ct = "audio/mpeg"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
	mod := meta.LastModified
	if mod.IsZero() && ep.PublishedAt != nil {
		mod = *ep.PublishedAt
	}
	http.ServeContent(w, r, file, mod, obj)
}

var coverModTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (h *Handler) cover(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/p/") {
		if id := strings.ToLower(strings.TrimSpace(r.PathValue("id"))); id != "" && h.App != nil && h.App.Storage != nil {
			obj, err := h.App.Storage.Open(r.Context(), cover.PodcastCoverKey(id))
			if err == nil {
				defer obj.Close()
				if obj.Stat().Size > 0 {
					h.serveCoverObject(w, r, obj)
					return
				}
			} else if !errors.Is(err, storage.ErrNotFound) {
				h.logger().Error("open podcast cover", "podcast_id", id, "err", err)
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "cover unavailable", http.StatusServiceUnavailable)
				return
			}
		}
	}
	h.serveCoverBytes(w, r, h.Cover, coverModTime)
}

func (h *Handler) episodeCover(w http.ResponseWriter, r *http.Request) {
	epID := strings.TrimSpace(r.PathValue("ep"))
	var podID string
	if epID != "" {
		podID = strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	} else {
		epID = strings.TrimSpace(r.PathValue("id"))
	}
	if epID == "" || h.App == nil || h.App.Store == nil {
		http.NotFound(w, r)
		return
	}
	ep, err := h.App.Store.Get(r.Context(), epID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger().Error("load episode for cover", "err", err, "episode_id", epID)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if ep.PodcastID != podID {
		http.NotFound(w, r)
		return
	}
	if h.App.Storage != nil {
		obj, err := h.App.Storage.Open(r.Context(), cover.EpisodeCoverKey(ep.ID))
		if err == nil {
			defer obj.Close()
			if obj.Stat().Size > 0 {
				h.serveCoverObject(w, r, obj)
				return
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			h.logger().Error("open episode cover", "episode_id", ep.ID, "err", err)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "cover unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	h.cover(w, r)
}

func setCoverWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(coverWriteTimeout))
}

func (h *Handler) serveCoverObject(w http.ResponseWriter, r *http.Request, obj storage.Object) {
	meta := obj.Stat()
	ct := meta.ContentType
	if ct == "" || ct == "application/octet-stream" {
		ct = "image/png"
		if r.Method != http.MethodHead {
			var sniff [512]byte
			n, err := obj.Read(sniff[:])
			if err != nil && !errors.Is(err, io.EOF) {
				h.logger().Error("sniff cover", "key", meta.Key, "err", err)
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "cover unavailable", http.StatusServiceUnavailable)
				return
			}
			if n > 0 {
				if detected := http.DetectContentType(sniff[:n]); detected != "" && detected != "application/octet-stream" {
					ct = detected
				}
			}
			if _, err := obj.Seek(0, io.SeekStart); err != nil {
				h.logger().Error("rewind cover", "key", meta.Key, "err", err)
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "cover unavailable", http.StatusServiceUnavailable)
				return
			}
		}
	}
	mod := meta.LastModified
	if mod.IsZero() {
		mod = coverModTime
	}
	setCoverWriteDeadline(w)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, "cover.png", mod, obj)
}

func (h *Handler) serveCoverBytes(w http.ResponseWriter, r *http.Request, data []byte, mod time.Time) {
	ct := "image/png"
	if len(data) > 0 {
		if detected := http.DetectContentType(data); detected != "" && detected != "application/octet-stream" {
			ct = detected
		}
	}
	if mod.IsZero() {
		mod = coverModTime
	}
	setCoverWriteDeadline(w)
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, "cover.png", mod, bytes.NewReader(data))
}

func parseAudioFile(file string) (id string, ok bool) {
	file = strings.TrimSpace(file)
	if file == "" || strings.Contains(file, "/") || strings.Contains(file, "..") {
		return "", false
	}
	switch {
	case strings.HasSuffix(file, ".mp3"):
		return strings.TrimSuffix(file, ".mp3"), true
	case strings.HasSuffix(file, ".wav"):
		return strings.TrimSuffix(file, ".wav"), true
	case strings.HasSuffix(file, ".aac"):
		return strings.TrimSuffix(file, ".aac"), true
	default:
		return "", false
	}
}

func (h *Handler) requireAgent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := auth.Bearer(r)
		var (
			principal auth.Principal
			ok        bool
			err       error
		)
		if h.App != nil {
			principal, ok, err = h.App.AuthenticateBearer(r.Context(), token)
		} else if h.Cfg != nil && auth.APIKeyMatch(token, h.Cfg.AgentAPIKey) {
			principal = auth.Principal{Role: auth.RoleAdmin}
			ok = true
		}
		if err != nil {
			h.logger().Error("authenticate bearer", "err", err)
			writeJSON(w, http.StatusInternalServerError, errorBody("authentication error"))
			return
		}
		if !ok {
			writeJSON(w, http.StatusUnauthorized, errorBody("invalid or missing bearer token"))
			return
		}
		next(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	}
}

func (h *Handler) requireAgentHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := auth.Bearer(r)
		var (
			principal auth.Principal
			ok        bool
			err       error
		)
		if h.App != nil {
			principal, ok, err = h.App.AuthenticateBearer(r.Context(), token)
		} else if h.Cfg != nil && auth.APIKeyMatch(token, h.Cfg.AgentAPIKey) {
			principal = auth.Principal{Role: auth.RoleAdmin}
			ok = true
		}
		if err != nil {
			h.logger().Error("authenticate bearer", "err", err)
			writeJSON(w, http.StatusInternalServerError, errorBody("authentication error"))
			return
		}
		if !ok {
			writeJSON(w, http.StatusUnauthorized, errorBody("invalid or missing bearer token"))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func (h *Handler) requireFeed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.feed().CheckFeed(r) {
			auth.UnauthorizedFeed(w)
			return
		}
		next(w, r)
	}
}

type ctxKey int

const podcastCtxKey ctxKey = 1

func withPodcast(r *http.Request, p *podcast.Podcast) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), podcastCtxKey, p))
}

func podcastFrom(r *http.Request) *podcast.Podcast {
	p, _ := r.Context().Value(podcastCtxKey).(*podcast.Podcast)
	return p
}

func (h *Handler) requirePodcastFeed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		p, err := h.App.Store.GetPodcast(r.Context(), id)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				if h.App != nil && h.App.Log != nil {
					h.App.Log.Error("load podcast for feed", "err", err, "podcast_id", id)
				} else {
					h.logger().Error("load podcast for feed", "err", err, "podcast_id", id)
				}
				writeJSON(w, http.StatusInternalServerError, errorBody("failed to load podcast"))
				return
			}
			auth.UnauthorizedFeed(w)
			return
		}
		creds := auth.FeedCreds{Username: p.Username, Password: p.Password, Token: p.Token}
		if !creds.CheckFeed(r) {
			auth.UnauthorizedFeed(w)
			return
		}
		next(w, withPodcast(r, p))
	}
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errorBody(msg string) map[string]string {
	return map[string]string{"error": msg}
}

func writeError(w http.ResponseWriter, status int, _, msg, _ string) {
	writeJSON(w, status, errorBody(msg))
}

func formatTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

func logging(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(rw, r)
		log.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"bytes", rw.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote", r.RemoteAddr,
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
