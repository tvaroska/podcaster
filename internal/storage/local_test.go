package storage

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestLocalStorage(t *testing.T) {
	ctx := t.Context()
	s, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "audio/ep_1.mp3"
	payload := []byte("not-really-mp3-but-fine")
	if err := s.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "audio/mpeg"); err != nil {
		t.Fatal(err)
	}
	obj, err := s.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	meta := obj.Stat()
	if meta.Size != int64(len(payload)) || meta.ContentType != "audio/mpeg" {
		t.Fatalf("meta %+v", meta)
	}
	got, err := io.ReadAll(obj)
	_ = obj.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q", got)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	if err := s.Put(ctx, "../etc/passwd", bytes.NewReader(payload), int64(len(payload)), ""); err == nil {
		t.Fatal("expected path traversal to fail")
	}
}

func TestPutDoesNotOverwriteAudioLocal(t *testing.T) {
	ctx := t.Context()
	s, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	audioKey := "audio/ep_immutable.mp3"
	first := []byte("first-synthesis-audio")
	second := []byte("second-retry-audio-must-not-overwrite")
	if err := s.Put(ctx, audioKey, bytes.NewReader(first), int64(len(first)), "audio/mpeg"); err != nil {
		t.Fatalf("initial Put: %v", err)
	}
	if err := s.Put(ctx, audioKey, bytes.NewReader(second), int64(len(second)), "audio/mpeg"); err != nil {
		t.Fatalf("duplicate audio Put should succeed idempotently, got: %v", err)
	}
	obj, err := s.Open(ctx, audioKey)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(obj)
	_ = obj.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, first) {
		t.Fatalf("audio object was overwritten: got %q, want %q", got, first)
	}

	// Non-audio objects (covers) remain overwritable.
	coverKey := "covers/episodes/ep_immutable"
	c1 := []byte("cover-v1")
	c2 := []byte("cover-v2")
	if err := s.Put(ctx, coverKey, bytes.NewReader(c1), int64(len(c1)), "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, coverKey, bytes.NewReader(c2), int64(len(c2)), "image/png"); err != nil {
		t.Fatal(err)
	}
	cObj, err := s.Open(ctx, coverKey)
	if err != nil {
		t.Fatal(err)
	}
	gotCover, err := io.ReadAll(cObj)
	_ = cObj.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotCover, c2) {
		t.Fatalf("cover object was not updated: got %q, want %q", gotCover, c2)
	}
}

func TestLocalStorageConcurrentPut(t *testing.T) {
	ctx := t.Context()
	s, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	key := "audio/ep_concurrent.mp3"
	payload := bytes.Repeat([]byte("concurrent-audio-data-"), 512)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "audio/mpeg"); err != nil {
				t.Errorf("concurrent Put failed: %v", err)
			}
		}()
	}
	wg.Wait()

	obj, err := s.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.Close()
	got, err := io.ReadAll(obj)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stored payload mismatch: got %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestLocalStorageOpenDirectoryReturnsNotFound(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "covers", "episodes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(t.Context(), "covers/episodes"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open directory: got %v, want ErrNotFound", err)
	}
}
