package hub

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const arcadesCollection = "arcades"

var (
	// ErrSlugNotFound is returned when a slug does not exist in the directory.
	ErrSlugNotFound = errors.New("arcade slug not found")
	// ErrSlugTaken is returned when a slug is already owned by another account.
	ErrSlugTaken = errors.New("arcade slug is already registered by another owner")
	// ErrForbidden is returned when a caller lacks permission to modify a slug.
	ErrForbidden = errors.New("not authorized to modify this arcade slug")

	validSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

	reservedSlugs = map[string]bool{
		"deploy":      true,
		"api":         true,
		"auth":        true,
		"static":      true,
		"hub-static":  true,
		"healthz":     true,
		"privacy":     true,
		"terms":       true,
		"admin":       true,
		"login":       true,
		"logout":      true,
		"robots.txt":  true,
		"favicon.ico": true,
		"favicon.svg": true,
		"a":           true,
		"manage":      true,
	}
)

// ArcadeEntry represents a registered arcade backend in the unlisted directory.
type ArcadeEntry struct {
	Slug        string    `json:"slug" firestore:"slug"`
	Name        string    `json:"name" firestore:"name"`
	APIURL      string    `json:"api_url" firestore:"api_url"`
	OwnerEmails []string  `json:"owner_emails" firestore:"owner_emails"`
	ProjectID   string    `json:"project_id,omitempty" firestore:"project_id,omitempty"`
	Region      string    `json:"region,omitempty" firestore:"region,omitempty"`
	ServiceName string    `json:"service_name,omitempty" firestore:"service_name,omitempty"`
	CreatedAt   time.Time `json:"created_at" firestore:"created_at"`
	UpdatedAt   time.Time `json:"updated_at" firestore:"updated_at"`
}

// PublicArcadeEntry is the safe public projection returned for single-slug lookup.
// It never exposes OwnerEmails or GCP project metadata.
type PublicArcadeEntry struct {
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	APIURL string `json:"api_url"`
}

// Public strips private ownership and GCP metadata from an ArcadeEntry.
func (e ArcadeEntry) Public() PublicArcadeEntry {
	return PublicArcadeEntry{
		Slug:   e.Slug,
		Name:   e.Name,
		APIURL: e.APIURL,
	}
}

// HasOwner reports whether email is listed in OwnerEmails (case-insensitive).
func (e ArcadeEntry) HasOwner(email string) bool {
	return containsEmail(e.OwnerEmails, email)
}

func cloneArcadeEntry(e ArcadeEntry) *ArcadeEntry {
	cp := e
	if e.OwnerEmails != nil {
		cp.OwnerEmails = make([]string, len(e.OwnerEmails))
		copy(cp.OwnerEmails, e.OwnerEmails)
	}
	return &cp
}

func containsEmail(list []string, target string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" {
		return false
	}
	for _, item := range list {
		if strings.ToLower(strings.TrimSpace(item)) == t {
			return true
		}
	}
	return false
}

func mergeOwnerEmails(existing []string, extras ...string) []string {
	seen := make(map[string]bool, len(existing)+len(extras))
	out := make([]string, 0, len(existing)+len(extras))
	add := func(raw string) {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || !strings.Contains(e, "@") || seen[e] {
			return
		}
		seen[e] = true
		out = append(out, e)
	}
	for _, e := range existing {
		add(e)
	}
	for _, e := range extras {
		add(e)
	}
	return out
}

// DirectoryStore stores unlisted slug -> backend API URL mappings.
// By design it exposes no List/Browse method.
type DirectoryStore interface {
	Get(ctx context.Context, slug string) (*ArcadeEntry, error)
	Upsert(ctx context.Context, entry ArcadeEntry, actorEmail string, isHubAdmin bool) (*ArcadeEntry, error)
	Delete(ctx context.Context, slug string, actorEmail string, isHubAdmin bool) error
	Close() error
}

// NormalizeSlug trims whitespace and lowercases a slug candidate.
func NormalizeSlug(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// IsReservedSlug reports whether a normalized slug conflicts with a hub route.
func IsReservedSlug(slug string) bool {
	return reservedSlugs[NormalizeSlug(slug)]
}

// ValidateSlug checks slug syntax (3-40 lowercase alphanumeric/hyphen chars)
// and rejects reserved hub paths.
func ValidateSlug(raw string) (string, error) {
	slug := NormalizeSlug(raw)
	if slug == "" {
		return "", errors.New("slug is required")
	}
	if reservedSlugs[slug] {
		return "", fmt.Errorf("slug %q is reserved", slug)
	}
	if len(slug) < 3 || len(slug) > 40 {
		return "", errors.New("slug must be 3-40 characters long")
	}
	if !validSlugPattern.MatchString(slug) {
		return "", errors.New("slug must start and end with a letter or digit and contain only lowercase letters, digits, or hyphens")
	}
	return slug, nil
}

// NormalizeAPIURL validates and normalizes a backend HTTPS base URL (no trailing slash,
// no path query/fragment, no userinfo).
func NormalizeAPIURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("api_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid api_url: %w", err)
	}
	if strings.ToLower(u.Scheme) != "https" {
		return "", errors.New("api_url must use https://")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("api_url must include a valid hostname")
	}
	if u.User != nil {
		return "", errors.New("api_url must not contain credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("api_url must not contain a query string or fragment")
	}
	if strings.ContainsAny(u.Host, " \t\r\n;") {
		return "", errors.New("api_url host contains invalid characters")
	}
	u.Scheme = "https"
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

// URLOrigin extracts the scheme://host origin of an HTTP(S) URL.
func URLOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid URL origin %q", raw)
	}
	return scheme + "://" + strings.ToLower(u.Host), nil
}

// MemoryDirectoryStore is a thread-safe in-memory DirectoryStore for local dev and tests.
type MemoryDirectoryStore struct {
	mu      sync.RWMutex
	entries map[string]ArcadeEntry
	now     func() time.Time
}

// NewMemoryDirectoryStore constructs an empty in-memory DirectoryStore.
func NewMemoryDirectoryStore() *MemoryDirectoryStore {
	return &MemoryDirectoryStore{
		entries: make(map[string]ArcadeEntry),
		now:     func() time.Time { return time.Now().UTC() },
	}
}

func (m *MemoryDirectoryStore) Get(_ context.Context, slug string) (*ArcadeEntry, error) {
	s, err := ValidateSlug(slug)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.entries[s]
	if !ok {
		return nil, ErrSlugNotFound
	}
	return cloneArcadeEntry(entry), nil
}

func (m *MemoryDirectoryStore) Upsert(_ context.Context, entry ArcadeEntry, actorEmail string, isHubAdmin bool) (*ArcadeEntry, error) {
	s, err := ValidateSlug(entry.Slug)
	if err != nil {
		return nil, err
	}
	apiURL, err := NormalizeAPIURL(entry.APIURL)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		name = s
	}
	owners := mergeOwnerEmails(entry.OwnerEmails, actorEmail)
	if len(owners) == 0 {
		return nil, errors.New("at least one owner email is required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if existing, exists := m.entries[s]; exists {
		if !isHubAdmin && !existing.HasOwner(actorEmail) {
			return nil, ErrSlugTaken
		}
		entry.CreatedAt = existing.CreatedAt
	} else {
		entry.CreatedAt = now
	}
	entry.Slug = s
	entry.Name = name
	entry.APIURL = apiURL
	entry.OwnerEmails = owners
	entry.ProjectID = strings.ToLower(strings.TrimSpace(entry.ProjectID))
	entry.Region = strings.ToLower(strings.TrimSpace(entry.Region))
	entry.ServiceName = strings.ToLower(strings.TrimSpace(entry.ServiceName))
	entry.UpdatedAt = now
	m.entries[s] = *cloneArcadeEntry(entry)
	return cloneArcadeEntry(entry), nil
}

func (m *MemoryDirectoryStore) Delete(_ context.Context, slug string, actorEmail string, isHubAdmin bool) error {
	s, err := ValidateSlug(slug)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.entries[s]
	if !ok {
		return ErrSlugNotFound
	}
	if !isHubAdmin && !existing.HasOwner(actorEmail) {
		return ErrForbidden
	}
	delete(m.entries, s)
	return nil
}

func (m *MemoryDirectoryStore) Close() error {
	return nil
}

// FirestoreDirectory persists unlisted arcade slug mappings in Google Cloud Firestore.
type FirestoreDirectory struct {
	client *firestore.Client
}

// OpenFirestoreDirectory opens a Firestore-backed DirectoryStore in the host GCP project.
func OpenFirestoreDirectory(ctx context.Context, projectID, databaseID string) (*FirestoreDirectory, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return nil, errors.New("projectID is required for Firestore directory")
	}
	databaseID = strings.TrimSpace(databaseID)
	var (
		client *firestore.Client
		err    error
	)
	if databaseID == "" || databaseID == "(default)" {
		client, err = firestore.NewClient(ctx, projectID)
	} else {
		client, err = firestore.NewClientWithDatabase(ctx, projectID, databaseID)
	}
	if err != nil {
		return nil, fmt.Errorf("open firestore directory: %w", err)
	}
	return &FirestoreDirectory{client: client}, nil
}

func (d *FirestoreDirectory) Get(ctx context.Context, slug string) (*ArcadeEntry, error) {
	s, err := ValidateSlug(slug)
	if err != nil {
		return nil, err
	}
	snap, err := d.client.Collection(arcadesCollection).Doc(s).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, ErrSlugNotFound
		}
		return nil, err
	}
	var entry ArcadeEntry
	if err := snap.DataTo(&entry); err != nil {
		return nil, err
	}
	if entry.Slug == "" {
		entry.Slug = s
	}
	return cloneArcadeEntry(entry), nil
}

func (d *FirestoreDirectory) Upsert(ctx context.Context, entry ArcadeEntry, actorEmail string, isHubAdmin bool) (*ArcadeEntry, error) {
	s, err := ValidateSlug(entry.Slug)
	if err != nil {
		return nil, err
	}
	apiURL, err := NormalizeAPIURL(entry.APIURL)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		name = s
	}
	owners := mergeOwnerEmails(entry.OwnerEmails, actorEmail)
	if len(owners) == 0 {
		return nil, errors.New("at least one owner email is required")
	}

	ref := d.client.Collection(arcadesCollection).Doc(s)
	var saved ArcadeEntry
	err = d.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		now := time.Now().UTC()
		snap, getErr := tx.Get(ref)
		createdAt := now
		if getErr == nil {
			var existing ArcadeEntry
			if err := snap.DataTo(&existing); err != nil {
				return err
			}
			if !isHubAdmin && !existing.HasOwner(actorEmail) {
				return ErrSlugTaken
			}
			if !existing.CreatedAt.IsZero() {
				createdAt = existing.CreatedAt
			}
		} else if status.Code(getErr) != codes.NotFound {
			return getErr
		}

		saved = ArcadeEntry{
			Slug:        s,
			Name:        name,
			APIURL:      apiURL,
			OwnerEmails: owners,
			ProjectID:   strings.ToLower(strings.TrimSpace(entry.ProjectID)),
			Region:      strings.ToLower(strings.TrimSpace(entry.Region)),
			ServiceName: strings.ToLower(strings.TrimSpace(entry.ServiceName)),
			CreatedAt:   createdAt,
			UpdatedAt:   now,
		}
		return tx.Set(ref, saved)
	})
	if err != nil {
		return nil, err
	}
	return cloneArcadeEntry(saved), nil
}

func (d *FirestoreDirectory) Delete(ctx context.Context, slug string, actorEmail string, isHubAdmin bool) error {
	s, err := ValidateSlug(slug)
	if err != nil {
		return err
	}
	ref := d.client.Collection(arcadesCollection).Doc(s)
	return d.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if err != nil {
			if status.Code(err) == codes.NotFound {
				return ErrSlugNotFound
			}
			return err
		}
		var existing ArcadeEntry
		if err := snap.DataTo(&existing); err != nil {
			return err
		}
		if !isHubAdmin && !existing.HasOwner(actorEmail) {
			return ErrForbidden
		}
		return tx.Delete(ref)
	})
}

func (d *FirestoreDirectory) Close() error {
	return d.client.Close()
}
