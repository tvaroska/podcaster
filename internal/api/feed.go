package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/rss"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
)

const (
	feedPageSize      = 100
	feedMaxItems      = 1000
	coverWriteTimeout = 15 * time.Second
)

var coverModTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func (h *Handler) podcastXML(w http.ResponseWriter, r *http.Request) {
	base := h.Cfg.PublicBaseURL
	if h.App != nil && h.App.Cfg != nil && h.App.Cfg.PublicBaseURL != "" {
		base = h.App.Cfg.PublicBaseURL
	}
	filter := episode.ListFilter{Status: episode.StatusReady, Limit: feedPageSize}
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
	if r.Method == http.MethodHead {
		// Auth and show lookup already ran in middleware; skip loading/rendering episodes (omits Content-Length).
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "private, max-age=60")
		w.WriteHeader(http.StatusOK)
		return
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
			cp := *ep
			if strings.TrimSpace(cp.Description) != "" {
				cp.ScriptText = ""
			} else {
				cp.ScriptText = rss.FallbackExcerpt(cp.ScriptText)
			}
			list = append(list, &cp)
			if len(list) >= feedMaxItems {
				break
			}
		}
		if len(page) < feedPageSize || len(list) >= feedMaxItems {
			break
		}
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.WriteHeader(http.StatusOK)
	if err := rss.Write(w, ch, list, opt); err != nil {
		h.logger().Error("feed render", "err", err)
	}
}

func (h *Handler) chaptersJSON(w http.ResponseWriter, r *http.Request) {
	var podcastID, epID string
	if strings.HasPrefix(r.URL.Path, "/p/") {
		show := podcastFrom(r)
		if show == nil {
			http.NotFound(w, r)
			return
		}
		podcastID = show.ID
		epID = strings.TrimSpace(r.PathValue("ep"))
	} else {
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
	if ep.PodcastID != podcastID || ep.Status != episode.StatusReady {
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
			h.logger().Warn("storage URL signing unavailable, falling back to proxy stream", "err", err)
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

func (h *Handler) cover(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/p/") {
		id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		if !podcast.ValidSlug(id) {
			http.NotFound(w, r)
			return
		}
		if h.App != nil && h.App.Storage != nil {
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
	var podID, epID string
	if strings.HasPrefix(r.URL.Path, "/p/") {
		podID = strings.ToLower(strings.TrimSpace(r.PathValue("id")))
		if !podcast.ValidSlug(podID) {
			http.NotFound(w, r)
			return
		}
		epID = strings.TrimSpace(r.PathValue("ep"))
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
