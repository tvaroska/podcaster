package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/storage"
	"github.com/tvaroska/podcaster/internal/store"
)

func TestCoverAndChapterSlugValidationAndHeadJPEGSniffing(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	ctx := t.Context()

	// Create a valid JPEG inline cover for alice so Local storage holds a JPEG without extension.
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 180, G: 40, B: 20, A: 255})
		}
	}
	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, img, nil); err != nil {
		t.Fatal(err)
	}
	jpgURI := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpgBuf.Bytes())

	show, err := application.CreatePodcast(ctx, podcast.CreateInput{
		ID:       "alice",
		Title:    "Alice Show",
		ImageURL: jpgURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Seed an episode whose ID matches "alice" to catch /p/alice/episodes/%20/... fallback bugs.
	collidingEp := &episode.Episode{
		ID:         "alice",
		PodcastID:  "alice",
		Title:      "Colliding ID",
		ScriptText: "Should never be returned when {ep} is blank.",
		Status:     episode.StatusReady,
		CreatedAt:  time.Now().UTC(),
	}
	if err := application.Store.Create(ctx, collidingEp); err != nil {
		t.Fatal(err)
	}

	// HEAD on stored Local JPEG cover must sniff image/jpeg (not default image/png).
	headRR := httptest.NewRecorder()
	h.ServeHTTP(headRR, httptest.NewRequest(http.MethodHead, "/p/alice/cover.png", nil))
	if headRR.Code != http.StatusOK {
		t.Fatalf("HEAD /p/alice/cover.png status=%d", headRR.Code)
	}
	if ct := headRR.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("HEAD /p/alice/cover.png Content-Type=%q, want image/jpeg", ct)
	}

	// Invalid / reserved / dot slugs on /p/{id}/cover.png and /p/{id}/episodes/{ep}/cover.png return 404.
	for _, path := range []string{
		"/p/v1/cover.png",
		"/p/%2e/cover.png",
		"/p/%2e%2e/cover.png",
		"/p/BAD_SLUG!/cover.png",
		"/p/al--ice/cover.png",
		"/p/v1/episodes/ep_1/cover.png",
		"/p/alice/episodes/%20/cover.png",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
			if rr.Code != http.StatusNotFound {
				t.Fatalf("%s %s = %d, want 404", method, path, rr.Code)
			}
		}
	}

	// Whitespace {ep} on /p/alice/episodes/%20/chapters.json must 404, not fall back to id="alice".
	chReq := httptest.NewRequest(http.MethodGet, "/p/alice/episodes/%20/chapters.json?token="+show.Token, nil)
	chRR := httptest.NewRecorder()
	h.ServeHTTP(chRR, chReq)
	if chRR.Code != http.StatusNotFound {
		t.Fatalf("GET /p/alice/episodes/%%20/chapters.json = %d, want 404", chRR.Code)
	}
}

type failingSignerStorage struct {
	storage.Storage
	signErr error
}

func (s *failingSignerStorage) SignedURL(context.Context, string, storage.SignedURLOptions) (string, error) {
	return "", s.signErr
}

func TestAudioFallsBackWhenSigningFails(t *testing.T) {
	t.Parallel()
	application, cfg, _ := testApp(t)
	ctx := t.Context()

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	application.Storage = &failingSignerStorage{
		Storage: application.Storage,
		signErr: errors.New("iam signBlob permission denied"),
	}
	payload := []byte("ID3fake-mp3-audio-payload")
	if err := application.Storage.Put(ctx, "audio/ep_sign_fb.mp3", bytes.NewReader(payload), int64(len(payload)), "audio/mpeg"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := application.Store.Create(ctx, &episode.Episode{
		ID:              "ep_sign_fb",
		Title:           "Fallback Audio",
		ScriptText:      "Fallback test.",
		Status:          episode.StatusReady,
		AudioURI:        "audio/ep_sign_fb.mp3",
		ContentType:     "audio/mpeg",
		FileSizeBytes:   int64(len(payload)),
		DurationSeconds: 1.5,
		CreatedAt:       now,
		PublishedAt:     &now,
	}); err != nil {
		t.Fatal(err)
	}

	h := (&Handler{App: application, Cfg: cfg, Cover: cover.Generate(), Log: log}).Router()
	req := httptest.NewRequest(http.MethodGet, "/audio/ep_sign_fb.mp3", nil)
	req.SetBasicAuth(cfg.FeedUsername, cfg.FeedPassword)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 proxy fallback when SignedURL fails, got %d", rr.Code)
	}
	if !bytes.Equal(rr.Body.Bytes(), payload) {
		t.Fatalf("proxy audio mismatch: got %q, want %q", rr.Body.Bytes(), payload)
	}
	if !strings.Contains(logBuf.String(), "level=WARN") || !strings.Contains(logBuf.String(), "storage URL signing unavailable") {
		t.Fatalf("expected WARN log for signing fallback at LevelInfo, got: %s", logBuf.String())
	}
}

type failingPingStore struct {
	store.Store
	pingErr error
}

func (f *failingPingStore) Ping(context.Context) error { return f.pingErr }

func TestReadyzReportsStoreFailure(t *testing.T) {
	t.Parallel()
	application, _, h := testApp(t)
	application.Store = &failingPingStore{
		Store:   application.Store,
		pingErr: errors.New("sqlite database locked: internal path /var/data/secret.db"),
	}

	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"status":"unready"`) || !strings.Contains(body, `"store unavailable"`) {
		t.Fatalf("unexpected /readyz body: %s", body)
	}
	if strings.Contains(body, "/var/data/secret.db") {
		t.Fatalf("/readyz leaked raw store error: %s", body)
	}
}

type blockingStore struct {
	store.Store
	entered chan struct{}
	release chan struct{}
}

func (b *blockingStore) Create(ctx context.Context, ep *episode.Episode) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return b.Store.Create(ctx, ep)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestLargeWritesAreLimited(t *testing.T) {
	t.Parallel()
	application, cfg, _ := testApp(t)
	bs := &blockingStore{
		Store:   application.Store,
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	application.Store = bs

	mcpEntered := make(chan struct{}, 2)
	mcpRelease := make(chan struct{})
	mcpStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case mcpEntered <- struct{}{}:
		default:
		}
		select {
		case <-mcpRelease:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
			w.WriteHeader(http.StatusRequestTimeout)
		}
	})

	h := (&Handler{
		App:                      application,
		Cfg:                      cfg,
		Cover:                    cover.Generate(),
		Log:                      slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCP:                      mcpStub,
		LargeWriteThresholdBytes: 1024,
		MaxConcurrentLargeWrites: 2,
	}).Router()

	largeBody := `{"title":"Large","content":"` + strings.Repeat("a", 2048) + `"}`

	// Occupy slot 1 via REST POST /v1/episodes (Content-Length > threshold)
	// and slot 2 via POST /mcp (chunked Content-Length = -1 exceeding threshold).
	var wg sync.WaitGroup
	wg.Add(2)
	var rest1Code, mcp1Code int
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(largeBody))
		req.Header.Set("Authorization", "Bearer secret-key")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		rest1Code = rr.Code
	}()
	go func() {
		defer wg.Done()
		// io.NopCloser hides length so httptest sets ContentLength = -1 (chunked path).
		req := httptest.NewRequest(http.MethodPost, "/mcp", io.NopCloser(strings.NewReader(largeBody)))
		req.ContentLength = -1
		req.Header.Set("Authorization", "Bearer secret-key")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		mcp1Code = rr.Code
	}()

	<-bs.entered
	<-mcpEntered

	// 3rd concurrent large REST write must get 429 + Retry-After immediately.
	overRESTCtx, cancelREST := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancelREST()
	reqOverREST := httptest.NewRequest(http.MethodPost, "/v1/episodes", strings.NewReader(largeBody)).WithContext(overRESTCtx)
	reqOverREST.Header.Set("Authorization", "Bearer secret-key")
	reqOverREST.Header.Set("Content-Type", "application/json")
	rrOverREST := httptest.NewRecorder()
	h.ServeHTTP(rrOverREST, reqOverREST)
	if rrOverREST.Code != http.StatusTooManyRequests || rrOverREST.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd large REST write: status=%d retry-after=%q body=%s", rrOverREST.Code, rrOverREST.Header().Get("Retry-After"), rrOverREST.Body.String())
	}

	// 3rd concurrent large POST /mcp write must also get 429 + Retry-After immediately.
	overMCPCtx, cancelMCP := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancelMCP()
	reqOverMCP := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(largeBody)).WithContext(overMCPCtx)
	reqOverMCP.Header.Set("Authorization", "Bearer secret-key")
	reqOverMCP.Header.Set("Content-Type", "application/json")
	rrOverMCP := httptest.NewRecorder()
	h.ServeHTTP(rrOverMCP, reqOverMCP)
	if rrOverMCP.Code != http.StatusTooManyRequests || rrOverMCP.Header().Get("Retry-After") == "" {
		t.Fatalf("3rd large MCP write: status=%d retry-after=%q body=%s", rrOverMCP.Code, rrOverMCP.Header().Get("Retry-After"), rrOverMCP.Body.String())
	}

	// Small write below threshold still passes without blocking on the large-write semaphore.
	reqSmall := httptest.NewRequest(http.MethodPost, "/v1/podcasts", strings.NewReader(`{"id":"small-show","title":"Small"}`))
	reqSmall.Header.Set("Authorization", "Bearer secret-key")
	reqSmall.Header.Set("Content-Type", "application/json")
	rrSmall := httptest.NewRecorder()
	h.ServeHTTP(rrSmall, reqSmall)
	if rrSmall.Code != http.StatusCreated {
		t.Fatalf("small write blocked by large-write gate: status=%d body=%s", rrSmall.Code, rrSmall.Body.String())
	}

	close(bs.release)
	close(mcpRelease)
	wg.Wait()
	if rest1Code != http.StatusAccepted || mcp1Code != http.StatusOK {
		t.Fatalf("in-flight large writes failed: rest=%d mcp=%d", rest1Code, mcp1Code)
	}
}
