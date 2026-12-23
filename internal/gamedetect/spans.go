package gamedetect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
)

// DefaultBridgeWindow merges consecutive sightings of the same player(s) up to 8 minutes
// apart so 6+ minute Full Songs between Song Select and Play Result form one contiguous span.
// No trailing tail is needed because PIU Phoenix 2 shows the AMPass bar on Play Result.
const DefaultBridgeWindow = 8 * time.Minute

// AnnotationTracker merges periodic raw tag sightings into contiguous DVRAnnotation spans
// and optionally persists them to disk so restarts keep recent timeline tags intact.
type AnnotationTracker struct {
	mu           sync.Mutex
	path         string
	bridgeWindow time.Duration
	spans        []cloudstore.DVRAnnotation
}

// NewAnnotationTracker creates a tracker optionally backed by path.
func NewAnnotationTracker(path string) *AnnotationTracker {
	t := &AnnotationTracker{
		path:         strings.TrimSpace(path),
		bridgeWindow: DefaultBridgeWindow,
	}
	t.loadLocked()
	return t
}

func (t *AnnotationTracker) loadLocked() {
	if t.path == "" {
		return
	}
	raw, err := os.ReadFile(t.path)
	if err != nil {
		return
	}
	var loaded []cloudstore.DVRAnnotation
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return
	}
	t.spans = loaded
}

func (t *AnnotationTracker) saveLocked() {
	if t.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
		return
	}
	raw, err := json.Marshal(t.spans)
	if err != nil {
		return
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, t.path)
}

// Record records a sighting of one or more raw tags at now. Returns true if the span
// list changed (new span added or an existing span's end time extended).
func (t *AnnotationTracker) Record(now time.Time, tags []string) bool {
	if len(tags) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(tags))
	norm := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := NormalizeGameTag(raw)
		if tag == "" {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		norm = append(norm, tag)
	}
	if len(norm) == 0 {
		return false
	}
	sort.Strings(norm)
	now = now.UTC()

	t.mu.Lock()
	defer t.mu.Unlock()

	if n := len(t.spans); n > 0 {
		last := &t.spans[n-1]
		if slices.Equal(last.RawTags, norm) && now.Sub(last.EndTime) <= t.bridgeWindow {
			if now.After(last.EndTime) {
				last.EndTime = now
				t.saveLocked()
				return true
			}
			return false
		}
	}

	t.spans = append(t.spans, cloudstore.DVRAnnotation{
		StartTime: now,
		EndTime:   now,
		RawTags:   norm,
	})
	if len(t.spans) > 500 {
		t.spans = t.spans[len(t.spans)-500:]
	}
	t.saveLocked()
	return true
}

// Prune removes spans whose EndTime is strictly before cutoff.
func (t *AnnotationTracker) Prune(cutoff time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	kept := t.spans[:0]
	changed := false
	for _, sp := range t.spans {
		if sp.EndTime.Before(cutoff) {
			changed = true
			continue
		}
		kept = append(kept, sp)
	}
	if changed {
		t.spans = append([]cloudstore.DVRAnnotation(nil), kept...)
		t.saveLocked()
	}
}

// Snapshot returns a copy of all tracked spans.
func (t *AnnotationTracker) Snapshot() []cloudstore.DVRAnnotation {
	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.spans) == 0 {
		return nil
	}
	out := make([]cloudstore.DVRAnnotation, len(t.spans))
	for i, sp := range t.spans {
		out[i] = cloudstore.DVRAnnotation{
			StartTime: sp.StartTime,
			EndTime:   sp.EndTime,
			RawTags:   append([]string(nil), sp.RawTags...),
		}
	}
	return out
}
