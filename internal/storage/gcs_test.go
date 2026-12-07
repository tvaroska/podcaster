package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func TestGCSNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"No such object: test-bucket/missing.png"}}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	client, err := gcs.NewClient(ctx,
		option.WithHTTPClient(srv.Client()),
		option.WithoutAuthentication(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
	)
	if err != nil {
		t.Fatalf("gcs.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	store := &GCS{client: client, bucket: "test-bucket"}

	if _, err := store.Open(ctx, "missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing: got %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, "missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat missing: got %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing: got %v, want ErrNotFound", err)
	}
}
