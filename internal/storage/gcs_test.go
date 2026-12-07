package storage

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func newTestGCS(t *testing.T, handler http.HandlerFunc) *GCS {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client, err := gcs.NewClient(t.Context(),
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
	)
	if err != nil {
		t.Fatalf("gcs.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return &GCS{client: client, bucket: "test-bucket"}
}

func TestGCSNotFound(t *testing.T) {
	ctx := t.Context()
	store := newTestGCS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"No such object: test-bucket/missing.png"}}`))
	})

	if _, err := store.Open(ctx, "missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing: got %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing: got %v, want ErrNotFound", err)
	}
}

func TestPutDoesNotOverwriteAudioGCS(t *testing.T) {
	ctx := t.Context()
	var (
		mu            sync.Mutex
		ifGenMatches  []string
		audioPutCount int
		coverPutCount int
		coverGenMatch string
	)
	store := newTestGCS(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		ifGen := r.URL.Query().Get("ifGenerationMatch")
		mu.Lock()
		defer mu.Unlock()
		if ifGen != "" {
			ifGenMatches = append(ifGenMatches, ifGen)
			audioPutCount++
			if audioPutCount > 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = w.Write([]byte(`{"error":{"code":412,"message":"Precondition Failed"}}`))
				return
			}
		} else {
			coverPutCount++
			coverGenMatch = ifGen
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"obj","bucket":"test-bucket","generation":"1"}`))
	})

	if err := store.Put(ctx, "audio/ep_1.mp3", bytes.NewReader([]byte("first")), 5, "audio/mpeg"); err != nil {
		t.Fatalf("first audio Put: %v", err)
	}
	if err := store.Put(ctx, "audio/ep_1.mp3", bytes.NewReader([]byte("second")), 6, "audio/mpeg"); err != nil {
		t.Fatalf("second audio Put on 412 should succeed idempotently, got: %v", err)
	}
	if err := store.Put(ctx, "covers/episodes/ep_1", bytes.NewReader([]byte("cover")), 5, "image/png"); err != nil {
		t.Fatalf("cover Put: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if audioPutCount != 2 || len(ifGenMatches) != 2 || ifGenMatches[0] != "0" || ifGenMatches[1] != "0" {
		t.Fatalf("expected two audio puts with ifGenerationMatch=0, got count=%d params=%v", audioPutCount, ifGenMatches)
	}
	if coverPutCount != 1 || coverGenMatch != "" {
		t.Fatalf("expected cover put without ifGenerationMatch, got count=%d param=%q", coverPutCount, coverGenMatch)
	}
}

type failingAfterChunkReader struct {
	chunk []byte
	sent  bool
	err   error
}

func (f *failingAfterChunkReader) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		n := copy(p, f.chunk)
		return n, nil
	}
	return 0, f.err
}

func TestGCSPutCancelsUploadOnReadError(t *testing.T) {
	ctx := t.Context()
	var committed atomic.Bool
	store := newTestGCS(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		if err != nil || r.Context().Err() != nil {
			return
		}
		committed.Store(true)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"audio/ep_bad.mp3","bucket":"test-bucket","generation":"1"}`))
	})

	readErr := errors.New("disk read error mid-stream")
	r := &failingAfterChunkReader{chunk: []byte("partial-bytes"), err: readErr}
	err := store.Put(ctx, "audio/ep_bad.mp3", r, 1024, "audio/mpeg")
	if !errors.Is(err, readErr) {
		t.Fatalf("expected %v, got %v", readErr, err)
	}
	if committed.Load() {
		t.Fatal("GCS upload committed truncated bytes after reader error")
	}
}
