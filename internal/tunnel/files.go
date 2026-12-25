package tunnel

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// Names of the daemon directories the server can read.
const (
	RootDVR     = "dvr"
	RootClips   = "clips"
	RootSprites = "sprites"
)

// Root is one flat, read-only directory exposed to the server.
type Root struct {
	// Dir is called per request because the OBS recording directory can change.
	// An empty result means the root is currently unavailable.
	Dir func() string
	// Allow optionally restricts which file names are served.
	Allow func(name string) bool
}

// validName accepts only a plain file name. ':' is refused because it selects an
// alternate data stream or drive on Windows.
func validName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && !strings.ContainsAny(name, "/\\:\x00")
}

func filesHandler(roots map[string]Root) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files/{root}/{name}", func(w http.ResponseWriter, r *http.Request) {
		root, ok := roots[r.PathValue("root")]
		name := r.PathValue("name")
		if !ok || !validName(name) || (root.Allow != nil && !root.Allow(name)) {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		f, info, err := openRegular(root.Dir(), name)
		if err != nil {
			// The cause can contain a local path, so it is not sent to the server.
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano()))
		// Pin the size: OBS may still be appending, and the ETag must match the served length.
		http.ServeContent(w, r, "", info.ModTime(), io.NewSectionReader(f, 0, info.Size()))
	})
	return mux
}

// openRegular opens a regular file directly inside dir. os.Root keeps the lookup inside dir
// and, on Windows, opens with delete sharing so DVR pruning is not blocked by a transfer.
func openRegular(dir, name string) (*os.File, os.FileInfo, error) {
	if dir == "" {
		return nil, nil, os.ErrNotExist
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	// Lstat first: this refuses symlinks, and opening a FIFO would block.
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, os.ErrNotExist
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	info, err = f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = os.ErrNotExist
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}
