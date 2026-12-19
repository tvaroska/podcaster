package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestGCSSignedURLUsesV4AndHonorsCancelledContext(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	opts := buildSignedURLOptions(SignedURLOptions{Expiry: 5 * time.Minute, Method: "HEAD"}, now)
	if opts.Scheme != gcs.SigningSchemeV4 {
		t.Fatalf("expected SigningSchemeV4, got %v", opts.Scheme)
	}
	if opts.Method != "HEAD" {
		t.Fatalf("expected HEAD, got %q", opts.Method)
	}
	if !opts.Expires.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("expected expiry %v, got %v", now.Add(5*time.Minute), opts.Expires)
	}

	def := buildSignedURLOptions(SignedURLOptions{}, now)
	if def.Scheme != gcs.SigningSchemeV4 || def.Method != "GET" || !def.Expires.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("unexpected default signed URL options: %+v", def)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := &GCS{bucket: "test-bucket"}
	if _, err := s.SignedURL(ctx, "audio/ep_1.mp3", SignedURLOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func isGCSMediaRead(r *http.Request) bool {
	return r.URL.Query().Get("alt") == "media" || !strings.HasPrefix(r.URL.Path, "/storage/v1/")
}

func TestGCSObjectReadAtOrPastEOFSkipsRangeReader(t *testing.T) {
	var rangeReads atomic.Int32
	store := newTestGCS(t, func(w http.ResponseWriter, r *http.Request) {
		if isGCSMediaRead(r) {
			rangeReads.Add(1)
			http.Error(w, "unexpected range read", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"name":"audio/ep_eof.mp3","bucket":"test-bucket","size":"12","contentType":"audio/mpeg"}`))
	})

	obj, err := store.Open(t.Context(), "audio/ep_eof.mp3")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer obj.Close()

	pos, err := obj.Seek(0, io.SeekEnd)
	if err != nil || pos != 12 {
		t.Fatalf("Seek(0, SeekEnd) = (%d, %v), want (12, nil)", pos, err)
	}
	buf := make([]byte, 16)
	n, err := obj.Read(buf)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read at EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	if got := rangeReads.Load(); got != 0 {
		t.Fatalf("expected 0 range reads at EOF, got %d", got)
	}

	// Past EOF should also short-circuit to io.EOF without hitting GCS.
	pos, err = obj.Seek(100, io.SeekStart)
	if err != nil || pos != 100 {
		t.Fatalf("Seek(100, SeekStart) = (%d, %v), want (100, nil)", pos, err)
	}
	n, err = obj.Read(buf)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read past EOF = (%d, %v), want (0, io.EOF)", n, err)
	}
	if got := rangeReads.Load(); got != 0 {
		t.Fatalf("expected 0 range reads past EOF, got %d", got)
	}
}

func TestGCSOpenReadSeek(t *testing.T) {
	payload := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	updated := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)

	var (
		mu      sync.Mutex
		ranges  []string
		altHits int
	)
	store := newTestGCS(t, func(w http.ResponseWriter, r *http.Request) {
		if isGCSMediaRead(r) {
			rng := r.Header.Get("Range")
			mu.Lock()
			altHits++
			ranges = append(ranges, rng)
			mu.Unlock()

			start := 0
			if strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				fromStr, _, _ := strings.Cut(spec, "-")
				if fromStr != "" {
					n, err := strconv.Atoi(fromStr)
					if err != nil || n < 0 || n >= len(payload) {
						http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
						return
					}
					start = n
				}
			}
			slice := payload[start:]
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
			if rng != "" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
				w.WriteHeader(http.StatusPartialContent)
			} else {
				w.WriteHeader(http.StatusOK)
			}
			_, _ = w.Write(slice)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"name":"audio/ep_seek.mp3","bucket":"test-bucket","size":"%d","contentType":"audio/mpeg","updated":"%s"}`,
			len(payload), updated.Format(time.RFC3339))
	})

	obj, err := store.Open(t.Context(), "audio/ep_seek.mp3")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer obj.Close()

	meta := obj.Stat()
	if meta.Key != "audio/ep_seek.mp3" || meta.Size != int64(len(payload)) || meta.ContentType != "audio/mpeg" || !meta.LastModified.Equal(updated) {
		t.Fatalf("Stat mismatch: %+v", meta)
	}

	// Read first 5 bytes from offset 0.
	buf := make([]byte, 5)
	if _, err := io.ReadFull(obj, buf); err != nil {
		t.Fatalf("Read initial 5 bytes: %v", err)
	}
	if string(buf) != "01234" {
		t.Fatalf("initial read = %q, want %q", string(buf), "01234")
	}

	// SeekStart mid-stream must close prior reader and issue a new Range read from offset 10.
	pos, err := obj.Seek(10, io.SeekStart)
	if err != nil || pos != 10 {
		t.Fatalf("Seek(10, SeekStart) = (%d, %v)", pos, err)
	}
	buf6 := make([]byte, 6)
	if _, err := io.ReadFull(obj, buf6); err != nil {
		t.Fatalf("Read after SeekStart: %v", err)
	}
	if string(buf6) != "ABCDEF" {
		t.Fatalf("SeekStart read = %q, want %q", string(buf6), "ABCDEF")
	}

	// SeekCurrent advances from 16 to 20.
	pos, err = obj.Seek(4, io.SeekCurrent)
	if err != nil || pos != 20 {
		t.Fatalf("Seek(4, SeekCurrent) = (%d, %v), want (20, nil)", pos, err)
	}
	buf4 := make([]byte, 4)
	if _, err := io.ReadFull(obj, buf4); err != nil {
		t.Fatalf("Read after SeekCurrent: %v", err)
	}
	if string(buf4) != "KLMN" {
		t.Fatalf("SeekCurrent read = %q, want %q", string(buf4), "KLMN")
	}

	// SeekEnd(-4) reads the final 4 bytes and then hits io.EOF cleanly.
	pos, err = obj.Seek(-4, io.SeekEnd)
	if err != nil || pos != int64(len(payload)-4) {
		t.Fatalf("Seek(-4, SeekEnd) = (%d, %v)", pos, err)
	}
	tail, err := io.ReadAll(obj)
	if err != nil {
		t.Fatalf("ReadAll tail: %v", err)
	}
	if string(tail) != "WXYZ" {
		t.Fatalf("SeekEnd tail = %q, want %q", string(tail), "WXYZ")
	}

	if _, err := obj.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("expected error for negative seek")
	}
	if _, err := obj.Seek(0, 99); err == nil {
		t.Fatal("expected error for invalid whence")
	}

	mu.Lock()
	defer mu.Unlock()
	if altHits != 4 {
		t.Fatalf("expected 4 media range fetches across Open/Seek/Read sequence, got %d (%v)", altHits, ranges)
	}
	if ranges[1] != "bytes=10-" || ranges[2] != "bytes=20-" || ranges[3] != "bytes=32-" {
		t.Fatalf("unexpected Range headers: %v", ranges)
	}
}
