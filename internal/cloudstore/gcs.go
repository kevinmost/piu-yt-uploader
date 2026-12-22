package cloudstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"cloud.google.com/go/storage"
)

// GCSBlobStore stores replay thumbnails and 5-minute time-lapse MP4s in a Google Cloud Storage bucket.
type GCSBlobStore struct {
	client *storage.Client
	bucket string
}

// OpenGCS opens a GCS-backed BlobStore using Application Default Credentials (automatic on Cloud Run).
func OpenGCS(ctx context.Context, bucket string) (*GCSBlobStore, error) {
	if strings.TrimSpace(bucket) == "" {
		return nil, errors.New("GCS bucket name is required")
	}
	cl, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("open GCS client: %w", err)
	}
	return &GCSBlobStore{client: cl, bucket: bucket}, nil
}

func (g *GCSBlobStore) Put(ctx context.Context, key, contentType string, r io.Reader) error {
	w := g.client.Bucket(g.bucket).Object(cleanBlobKey(key)).NewWriter(ctx)
	if contentType != "" {
		w.ContentType = contentType
	}
	w.CacheControl = "private, max-age=3600"
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return fmt.Errorf("write GCS object %q: %w", key, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close GCS object %q: %w", key, err)
	}
	return nil
}

func (g *GCSBlobStore) Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	obj := g.client.Bucket(g.bucket).Object(cleanBlobKey(key))
	r, err := obj.NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, "", 0, ErrNotFound
	}
	if err != nil {
		return nil, "", 0, err
	}
	return r, r.Attrs.ContentType, r.Attrs.Size, nil
}

func (g *GCSBlobStore) Close() error {
	return g.client.Close()
}

// DiskBlobStore implements BlobStore on local disk for local dev and hermetic tests.
type DiskBlobStore struct {
	root string
}

// OpenDiskBlobStore creates a local filesystem BlobStore rooted at dir.
func OpenDiskBlobStore(dir string) (*DiskBlobStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &DiskBlobStore{root: dir}, nil
}

func (d *DiskBlobStore) pathFor(key string) (string, error) {
	clean := cleanBlobKey(key)
	full := filepath.Join(d.root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(d.root, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", errors.New("invalid blob key")
	}
	return full, nil
}

func (d *DiskBlobStore) Put(ctx context.Context, key, contentType string, r io.Reader) error {
	full, err := d.pathFor(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	tmp := full + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, full)
}

func (d *DiskBlobStore) Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	full, err := d.pathFor(key)
	if err != nil {
		return nil, "", 0, ErrNotFound
	}
	f, err := os.Open(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", 0, ErrNotFound
	}
	if err != nil {
		return nil, "", 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", 0, err
	}
	ct := "application/octet-stream"
	switch strings.ToLower(filepath.Ext(full)) {
	case ".jpg", ".jpeg":
		ct = "image/jpeg"
	case ".mp4":
		ct = "video/mp4"
	}
	return f, ct, info.Size(), nil
}

func (d *DiskBlobStore) Close() error { return nil }

func cleanBlobKey(key string) string {
	key = strings.TrimLeft(filepath.ToSlash(key), "/")
	return key
}
