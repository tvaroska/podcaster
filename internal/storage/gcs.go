package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GCS struct {
	client *gcs.Client
	bucket string
}

func OpenGCS(ctx context.Context, bucket string) (*GCS, error) {
	if bucket == "" {
		return nil, fmt.Errorf("GCS bucket is required")
	}
	client, err := gcs.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs client: %w", err)
	}
	return &GCS{client: client, bucket: bucket}, nil
}

func (s *GCS) obj(key string) *gcs.ObjectHandle {
	return s.client.Bucket(s.bucket).Object(key)
}

func isPreconditionFailed(err error) bool {
	var gerr *googleapi.Error
	if errors.As(err, &gerr) && gerr.Code == http.StatusPreconditionFailed {
		return true
	}
	return status.Code(err) == codes.FailedPrecondition
}

func (s *GCS) Put(ctx context.Context, key string, r io.Reader, _ int64, contentType string) error {
	putCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	h := s.obj(key)
	immutable := isImmutableAudioKey(key)
	if immutable {
		h = h.If(gcs.Conditions{DoesNotExist: true})
	}
	w := h.NewWriter(putCtx)
	if contentType != "" {
		w.ContentType = contentType
	}
	if _, err := io.Copy(w, r); err != nil {
		// Cancel before Close so GCS aborts the upload rather than committing truncated bytes.
		cancel()
		_ = w.Close()
		if immutable && isPreconditionFailed(err) {
			return nil
		}
		return err
	}
	if err := w.Close(); err != nil {
		if immutable && isPreconditionFailed(err) {
			return nil
		}
		return err
	}
	return nil
}

func (s *GCS) Open(ctx context.Context, key string) (Object, error) {
	h := s.obj(key)
	attrs, err := h.Attrs(ctx)
	if err != nil {
		if errors.Is(err, gcs.ErrObjectNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &gcsObject{
		ctx:    ctx,
		handle: h,
		meta: ObjectMeta{
			Key:          key,
			Size:         attrs.Size,
			ContentType:  attrs.ContentType,
			LastModified: attrs.Updated,
		},
	}, nil
}

func (s *GCS) Delete(ctx context.Context, key string) error {
	err := s.obj(key).Delete(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return ErrNotFound
	}
	return err
}

func (s *GCS) Close() error {
	return s.client.Close()
}

func buildSignedURLOptions(opts SignedURLOptions, now time.Time) *gcs.SignedURLOptions {
	expiry := opts.Expiry
	if expiry <= 0 {
		expiry = 15 * time.Minute
	}
	method := opts.Method
	if method == "" {
		method = "GET"
	}
	return &gcs.SignedURLOptions{
		Scheme:  gcs.SigningSchemeV4,
		Method:  method,
		Expires: now.Add(expiry),
	}
}

// SignedURL generates a direct, expiring V4 download URL using GCS credentials.
func (s *GCS) SignedURL(ctx context.Context, key string, opts SignedURLOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.client.Bucket(s.bucket).SignedURL(key, buildSignedURLOptions(opts, time.Now()))
}

// gcsObject implements Object so http.ServeContent can Seek and issue Range reads.
type gcsObject struct {
	ctx    context.Context
	handle *gcs.ObjectHandle
	meta   ObjectMeta
	offset int64
	r      io.ReadCloser
}

func (o *gcsObject) Stat() ObjectMeta { return o.meta }

func (o *gcsObject) Read(p []byte) (int, error) {
	if o.offset >= o.meta.Size {
		return 0, io.EOF
	}
	if o.r == nil {
		r, err := o.handle.NewRangeReader(o.ctx, o.offset, -1)
		if err != nil {
			return 0, err
		}
		o.r = r
	}
	n, err := o.r.Read(p)
	o.offset += int64(n)
	return n, err
}

func (o *gcsObject) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = o.offset + offset
	case io.SeekEnd:
		abs = o.meta.Size + offset
	default:
		return 0, fmt.Errorf("invalid whence")
	}
	if abs < 0 {
		return 0, fmt.Errorf("negative seek")
	}
	if o.r != nil {
		_ = o.r.Close()
		o.r = nil
	}
	o.offset = abs
	return abs, nil
}

func (o *gcsObject) Close() error {
	if o.r != nil {
		err := o.r.Close()
		o.r = nil
		return err
	}
	return nil
}
