package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/auth"
	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/store"
)

const (
	defaultLargeWriteThresholdBytes int64 = 256 << 10
	defaultMaxConcurrentLargeWrites       = 2
)

type Handler struct {
	App                      *app.App
	Cfg                      *config.Config
	Cover                    []byte
	Log                      *slog.Logger
	MCP                      http.Handler
	LargeWriteThresholdBytes int64
	MaxConcurrentLargeWrites int
}

func (h *Handler) logger() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Handler) defaultFeedDisabled() bool {
	return h.Cfg != nil && h.Cfg.DisableDefaultFeed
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
	maxConc := h.MaxConcurrentLargeWrites
	if maxConc <= 0 {
		maxConc = defaultMaxConcurrentLargeWrites
	}
	largeWriteSem := make(chan struct{}, maxConc)
	writeRoute := func(fn http.HandlerFunc) http.HandlerFunc {
		return h.requireAgent(h.limitLargeWrites(largeWriteSem, fn))
	}

	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /readyz", h.readyz)
	mux.HandleFunc("POST /v1/episodes", writeRoute(h.createEpisode))
	mux.HandleFunc("GET /v1/episodes", h.requireAgent(h.listEpisodes))
	mux.HandleFunc("GET /v1/episodes/{id}", h.requireAgent(h.getEpisode))
	mux.HandleFunc("PATCH /v1/episodes/{id}", writeRoute(h.updateEpisode))
	mux.HandleFunc("PUT /v1/episodes/{id}", writeRoute(h.updateEpisode))
	mux.HandleFunc("POST /v1/podcasts", writeRoute(h.createPodcast))
	mux.HandleFunc("GET /v1/podcasts", h.requireAgent(h.listPodcasts))
	mux.HandleFunc("GET /v1/podcasts/{id}", h.requireAgent(h.getPodcast))
	mux.HandleFunc("PATCH /v1/podcasts/{id}", writeRoute(h.updatePodcast))
	mux.HandleFunc("PUT /v1/podcasts/{id}", writeRoute(h.updatePodcast))
	mux.HandleFunc("POST /v1/podcasts/{id}/rotate", writeRoute(h.rotatePodcast))
	mux.HandleFunc("POST /v1/podcasts/{id}/episodes", writeRoute(h.createPodcastEpisode))
	if !h.defaultFeedDisabled() {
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
	}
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
		mux.Handle("POST /mcp", h.requireAgentHandler(h.limitLargeWritesHandler(largeWriteSem, h.MCP)))
		mux.Handle("DELETE /mcp", mcp)
	}
	return logging(h.logger(), mux)
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

func (h *Handler) largeWriteThreshold() int64 {
	if h.LargeWriteThresholdBytes > 0 {
		return h.LargeWriteThresholdBytes
	}
	return defaultLargeWriteThresholdBytes
}

func (h *Handler) limitLargeWrites(sem chan struct{}, next http.HandlerFunc) http.HandlerFunc {
	wrapped := h.limitLargeWritesHandler(sem, next)
	return wrapped.ServeHTTP
}

func (h *Handler) limitLargeWritesHandler(sem chan struct{}, next http.Handler) http.Handler {
	threshold := h.largeWriteThreshold()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > threshold {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			default:
				w.Header().Set("Retry-After", "1")
				writeJSON(w, http.StatusTooManyRequests, errorBody("too many concurrent large uploads; retry shortly"))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength < 0 && r.Body != nil {
			buf, err := io.ReadAll(io.LimitReader(r.Body, threshold+1))
			if err != nil {
				writeJSON(w, http.StatusBadRequest, errorBody("failed to read request body"))
				return
			}
			origBody := r.Body
			if int64(len(buf)) > threshold {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				default:
					_ = origBody.Close()
					w.Header().Set("Retry-After", "1")
					writeJSON(w, http.StatusTooManyRequests, errorBody("too many concurrent large uploads; retry shortly"))
					return
				}
			}
			r.Body = &multiReadCloser{
				Reader: io.MultiReader(bytes.NewReader(buf), origBody),
				Closer: origBody,
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) readyz(w http.ResponseWriter, r *http.Request) {
	if err := h.App.Store.Ping(r.Context()); err != nil {
		h.logger().Error("readyz ping", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unready", "error": "store unavailable"})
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

func (h *Handler) authenticateAgent(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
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
		return auth.Principal{}, false
	}
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody("invalid or missing bearer token"))
		return auth.Principal{}, false
	}
	return principal, true
}

func (h *Handler) requireAgent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := h.authenticateAgent(w, r)
		if !ok {
			return
		}
		next(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	}
}

func (h *Handler) requireAgentHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := h.authenticateAgent(w, r)
		if !ok {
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

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	defer r.Body.Close()
	body := http.MaxBytesReader(w, r.Body, app.MaxRequestBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return err
		}
		return errors.New("unexpected trailing data after JSON body")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody("request body too large"))
		return
	}
	writeJSON(w, http.StatusBadRequest, errorBody("invalid json: "+err.Error()))
}

func (h *Handler) writeAppError(w http.ResponseWriter, op string, err error, notFoundMsg, conflictMsg, fallbackMsg string) {
	kind, msg := app.ClassifyError(err, fallbackMsg)
	switch kind {
	case app.ErrKindForbidden:
		writeJSON(w, http.StatusForbidden, errorBody(msg))
	case app.ErrKindValidation:
		writeJSON(w, http.StatusUnprocessableEntity, errorBody(msg))
	case app.ErrKindNotFound:
		if notFoundMsg != "" {
			msg = notFoundMsg
		}
		writeJSON(w, http.StatusNotFound, errorBody(msg))
	case app.ErrKindAlreadyExists, app.ErrKindConflict:
		if conflictMsg != "" {
			msg = conflictMsg
		}
		writeJSON(w, http.StatusConflict, errorBody(msg))
	default:
		h.logger().Error(op, "err", err)
		writeJSON(w, http.StatusInternalServerError, errorBody(msg))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func errorBody(msg string) map[string]string {
	return map[string]string{"error": msg}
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
