package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tvaroska/podcaster/internal/app"
	"github.com/tvaroska/podcaster/internal/config"
	"github.com/tvaroska/podcaster/internal/cover"
	"github.com/tvaroska/podcaster/internal/episode"
	mcpserver "github.com/tvaroska/podcaster/internal/mcp"
	"github.com/tvaroska/podcaster/internal/podcast"
	"github.com/tvaroska/podcaster/internal/store"
)

var (
	testCoverOnce  sync.Once
	testCoverBytes []byte
)

func sharedTestCover() []byte {
	testCoverOnce.Do(func() {
		testCoverBytes = cover.Generate()
	})
	return testCoverBytes
}
func testApp(t *testing.T) (*app.App, *config.Config, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		ListenAddr:         ":0",
		PublicBaseURL:      "http://podcast.example.com",
		AgentAPIKey:        "secret-key",
		FeedUsername:       "podcast",
		FeedPassword:       "s3cret",
		FeedToken:          "feed-token",
		StoreBackend:       config.BackendSQLite,
		SQLitePath:         filepath.Join(dir, "podcaster.db"),
		StorageBackend:     config.BackendLocal,
		LocalDataDir:       filepath.Join(dir, "data"),
		JobBackend:         config.BackendLocal,
		TTSEngine:          config.EngineMock,
		FFmpegBin:          "ffmpeg",
		DefaultVoice:       config.DefaultVoice,
		PodcastTitle:       "Private Agent Briefing",
		PodcastDescription: "Automated private briefings.",
		PodcastAuthor:      "Podcaster",
		PodcastLanguage:    "en-us",
		PodcastCategory:    "Technology",
		MinContentLength:   episode.DefaultMinContentLength,
		MaxContentLength:   episode.DefaultMaxContentLength,
		MaxTitleLength:     episode.DefaultMaxTitleLength,
		WorkerTimeout:      time.Minute,
	}
	application, err := app.Open(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = application.Close() })
	mcpSrv, err := mcpserver.NewServer(application)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		App:   application,
		Cfg:   cfg,
		Cover: sharedTestCover(),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCP:   mcpserver.HTTPHandler(mcpSrv),
	}
	return application, cfg, h.Router()
}

type failingPodcastStore struct {
	store.Store
	getPodcastErr error
}

func (f *failingPodcastStore) GetPodcast(ctx context.Context, id string) (*podcast.Podcast, error) {
	if f.getPodcastErr != nil {
		return nil, f.getPodcastErr
	}
	return f.Store.GetPodcast(ctx, id)
}
func makeInlinePNG(t *testing.T, c color.RGBA) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	return raw, "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
}

type errDispatcher struct{ err error }

func (d errDispatcher) Enqueue(context.Context, string) error { return d.err }

type failingEpisodeStore struct {
	store.Store
	getErr error
}

func (s *failingEpisodeStore) Get(ctx context.Context, id string) (*episode.Episode, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.Store.Get(ctx, id)
}
