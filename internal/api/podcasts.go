package api

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/podcast"
)

func (h *Handler) createPodcast(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin {
		writeJSON(w, http.StatusForbidden, errorBody("admin key required to create podcasts"))
		return
	}
	var in podcast.CreateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}
	show, err := h.App.CreatePodcast(r.Context(), in)
	if err != nil {
		h.writeAppError(w, "create podcast", err, "", "podcast already exists", "failed to create podcast")
		return
	}
	writeJSON(w, http.StatusCreated, h.podcastJSON(show, true))
}

func (h *Handler) listPodcasts(w http.ResponseWriter, r *http.Request) {
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin {
		writeJSON(w, http.StatusForbidden, errorBody("admin key required to list podcasts"))
		return
	}
	list, err := h.App.Store.ListPodcasts(r.Context())
	if err != nil {
		h.writeAppError(w, "list podcasts", err, "", "", "failed to list podcasts")
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, show := range list {
		out = append(out, h.podcastJSON(show, true))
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
		writeJSON(w, http.StatusForbidden, errorBody("not authorized to view this podcast"))
		return
	}
	show, err := h.App.Store.GetPodcast(r.Context(), id)
	if err != nil {
		h.writeAppError(w, "get podcast", err, "podcast not found", "", "failed to load podcast")
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show, p.Role == auth.RoleAdmin))
}

func (h *Handler) updatePodcast(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == id) {
		writeJSON(w, http.StatusForbidden, errorBody("not authorized to update this podcast"))
		return
	}
	var in podcast.UpdateInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}
	show, err := h.App.UpdatePodcast(r.Context(), id, in)
	if err != nil {
		h.writeAppError(w, "update podcast", err, "podcast not found", "", "failed to update podcast")
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show, p.Role == auth.RoleAdmin))
}

func (h *Handler) rotatePodcast(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	p, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if p.Role != auth.RoleAdmin && !(p.Role == auth.RolePodcastSubmitter && p.PodcastID == id) {
		writeJSON(w, http.StatusForbidden, errorBody("not authorized to rotate credentials for this podcast"))
		return
	}
	var opts podcast.RotateOptions
	if r.Body != nil {
		if err := decodeJSON(w, r, &opts); err != nil {
			if !errors.Is(err, io.EOF) {
				writeDecodeError(w, err)
				return
			}
			opts = podcast.RotateOptions{}
		}
	}
	if p.Role != auth.RoleAdmin && (opts.RotateSubmitKey || strings.TrimSpace(opts.Password) != "" || strings.TrimSpace(opts.Token) != "") {
		writeJSON(w, http.StatusForbidden, errorBody("admin key required to rotate submit_key or set custom listener credentials"))
		return
	}
	show, err := h.App.RotatePodcastCredentials(r.Context(), id, opts)
	if err != nil {
		h.writeAppError(w, "rotate podcast credentials", err, "podcast not found", "", "failed to rotate podcast credentials")
		return
	}
	writeJSON(w, http.StatusOK, h.podcastJSON(show, p.Role == auth.RoleAdmin))
}

func (h *Handler) podcastJSON(p *podcast.Podcast, includeSecrets bool) map[string]any {
	base := h.Cfg.PublicBaseURL
	if h.App != nil && h.App.Cfg != nil && h.App.Cfg.PublicBaseURL != "" {
		base = h.App.Cfg.PublicBaseURL
	}
	feed := base + p.FeedPath()
	out := map[string]any{
		"id":          p.ID,
		"title":       p.Title,
		"description": p.Description,
		"author":      p.Author,
		"image_url":   p.ImageURL,
		"username":    p.Username,
		"feed_url":    feed,
		"created_at":  p.CreatedAt.UTC().Format(time.RFC3339),
	}
	if includeSecrets {
		subscribe := feed
		if u, err := url.Parse(feed); err == nil {
			u.User = url.UserPassword(p.Username, p.Password)
			subscribe = u.String()
		}
		out["password"] = p.Password
		out["token"] = p.Token
		out["submit_key"] = p.SubmitKey
		out["subscribe_url"] = subscribe
	}
	return out
}
