package cloudstore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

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

func (d *DiskBlobStore) OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, string, int64, error) {
	if start < 0 || end < start {
		return nil, "", 0, ErrNotFound
	}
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
	if start >= info.Size() {
		_ = f.Close()
		return nil, "", 0, ErrNotFound
	}
	if end >= info.Size() {
		end = info.Size() - 1
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, "", 0, err
	}
	length := end - start + 1
	type limitedFile struct {
		io.Reader
		io.Closer
	}
	return limitedFile{Reader: io.LimitReader(f, length), Closer: f}, "application/octet-stream", length, nil
}

func (d *DiskBlobStore) Delete(ctx context.Context, key string) error {
	full, err := d.pathFor(key)
	if err != nil {
		return ErrNotFound
	}
	if err := os.Remove(full); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

func (d *DiskBlobStore) Close() error { return nil }

func cleanBlobKey(key string) string {
	key = strings.TrimLeft(filepath.ToSlash(key), "/")
	return key
}
