package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/tvaroska/podcaster/internal/storage"
)

func (a *App) putInlineCover(ctx context.Context, key string, data []byte, contentType string) error {
	if a.Storage == nil || len(data) == 0 {
		return nil
	}
	return a.Storage.Put(ctx, key, bytes.NewReader(data), int64(len(data)), contentType)
}

func (a *App) deleteCoverIfExists(ctx context.Context, key string) error {
	if a.Storage == nil {
		return nil
	}
	err := a.Storage.Delete(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	return err
}

func (a *App) deleteStaleCover(ctx context.Context, key, newImageURL, hostedURL string) error {
	if a.Storage == nil || newImageURL == hostedURL {
		return nil
	}
	if err := a.deleteCoverIfExists(ctx, key); err != nil {
		return fmt.Errorf("delete cover: %w", err)
	}
	return nil
}
