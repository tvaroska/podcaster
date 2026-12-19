package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/episode"
)

func (h *Handler) createEpisode(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	var in episode.CreateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}
	podcastID := strings.ToLower(strings.TrimSpace(in.PodcastID))
	switch p.Role {
	case auth.RoleDefaultSubmitter:
		if h.defaultFeedDisabled() {
			writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled"))
			return
		}
		if podcastID != "" {
			writeJSON(w, http.StatusForbidden, errorBody("default submit key cannot publish to a user podcast"))
			return
		}
	case auth.RoleAdmin:
		if h.defaultFeedDisabled() && podcastID == "" {
			writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled; specify podcast_id"))
			return
		}
	case auth.RolePodcastSubmitter:
		if podcastID == "" {
			in.PodcastID = p.PodcastID
		} else if podcastID != p.PodcastID {
			writeJSON(w, http.StatusForbidden, errorBody("submit key is scoped to podcast "+p.PodcastID))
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
		writeJSON(w, http.StatusForbidden, errorBody("not authorized to publish to this podcast"))
		return
	}
	var in episode.CreateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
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
			h.writeAppError(w, "create episode", err, "", "", "failed to enqueue episode")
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
		if h.defaultFeedDisabled() {
			writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled"))
			return
		}
		if filter.PodcastID != "" {
			writeJSON(w, http.StatusForbidden, errorBody("default submit key cannot list episodes for a user podcast"))
			return
		}
		filter.OnlyDefault = true
	case auth.RoleAdmin:
		if h.defaultFeedDisabled() && filter.OnlyDefault {
			writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled"))
			return
		}
	case auth.RolePodcastSubmitter:
		if filter.OnlyDefault || (filter.PodcastID != "" && filter.PodcastID != p.PodcastID) {
			writeJSON(w, http.StatusForbidden, errorBody("submit key is scoped to podcast "+p.PodcastID))
			return
		}
		filter.PodcastID = p.PodcastID
	}
	list, err := h.App.Store.List(r.Context(), filter)
	if err != nil {
		h.writeAppError(w, "list episodes", err, "", "", "failed to list episodes")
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
	if p.Role == auth.RoleDefaultSubmitter && h.defaultFeedDisabled() {
		writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled"))
		return
	}
	id := r.PathValue("id")
	ep, err := h.App.Store.Get(r.Context(), id)
	if err != nil {
		h.writeAppError(w, "get episode", err, "episode not found", "", "failed to load episode")
		return
	}
	if p.Role == auth.RoleDefaultSubmitter && ep.PodcastID != "" {
		writeJSON(w, http.StatusForbidden, errorBody("default submit key cannot access user podcast episode"))
		return
	}
	if p.Role == auth.RolePodcastSubmitter && ep.PodcastID != p.PodcastID {
		writeJSON(w, http.StatusForbidden, errorBody("submit key is scoped to podcast "+p.PodcastID))
		return
	}
	writeJSON(w, http.StatusOK, episodeStatusJSON(ep))
}

func (h *Handler) updateEpisode(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role == auth.RoleDefaultSubmitter && h.defaultFeedDisabled() {
		writeJSON(w, http.StatusForbidden, errorBody("default feed is disabled"))
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	ep, err := h.App.Store.Get(r.Context(), id)
	if err != nil {
		h.writeAppError(w, "get episode for update", err, "episode not found", "", "failed to load episode")
		return
	}
	if p.Role == auth.RoleDefaultSubmitter && ep.PodcastID != "" {
		writeJSON(w, http.StatusForbidden, errorBody("default submit key cannot update user podcast episode"))
		return
	}
	if p.Role == auth.RolePodcastSubmitter && ep.PodcastID != p.PodcastID {
		writeJSON(w, http.StatusForbidden, errorBody("submit key is scoped to podcast "+p.PodcastID))
		return
	}
	var in episode.UpdateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}
	updated, err := h.App.UpdateEpisode(r.Context(), id, in)
	if err != nil {
		h.writeAppError(w, "update episode", err, "episode not found", "", "failed to update episode")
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
