package hub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateSlug(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"abc", "abc"},
		{"  Round-1-SF  ", "round-1-sf"},
		{"my-arcade-2026", "my-arcade-2026"},
		{strings.Repeat("a", 40), strings.Repeat("a", 40)},
	}
	for _, tc := range valid {
		got, err := ValidateSlug(tc.in)
		if err != nil {
			t.Errorf("ValidateSlug(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	reserved := []string{
		"deploy", "api", "auth", "static", "hub-static", "healthz", "privacy", "terms",
		"admin", "login", "logout", "robots.txt", "favicon.ico", "favicon.svg", "a", "manage",
	}
	for _, r := range reserved {
		if _, err := ValidateSlug(r); err == nil {
			t.Errorf("ValidateSlug(%q) expected reserved error", r)
		}
		if !IsReservedSlug(r) {
			t.Errorf("IsReservedSlug(%q) = false, want true", r)
		}
	}

	invalid := []string{
		"",
		"ab",
		strings.Repeat("a", 41),
		"-abc",
		"abc-",
		"abc_def",
		"abc.def",
		"abc/def",
		"abc def",
		"café",
	}
	for _, in := range invalid {
		if _, err := ValidateSlug(in); err == nil {
			t.Errorf("ValidateSlug(%q) expected error", in)
		}
	}
}

func TestNormalizeAPIURL(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"https://My-Arcade.a.run.app/", "https://my-arcade.a.run.app"},
		{"https://arcade.example.com", "https://arcade.example.com"},
		{"https://arcade.example.com:8443/sub/", "https://arcade.example.com:8443/sub"},
	}
	for _, tc := range valid {
		got, err := NormalizeAPIURL(tc.in)
		if err != nil {
			t.Errorf("NormalizeAPIURL(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeAPIURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"http://arcade.example.com",
		"https://",
		"https://user:pass@arcade.example.com",
		"https://arcade.example.com?foo=bar",
		"https://arcade.example.com#frag",
		"ftp://arcade.example.com",
	}
	for _, in := range invalid {
		if _, err := NormalizeAPIURL(in); err == nil {
			t.Errorf("NormalizeAPIURL(%q) expected error", in)
		}
	}
}

func TestMemoryDirectoryStoreLifecycleAndOwnership(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryDirectoryStore()
	defer store.Close()

	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return now }

	if _, err := store.Get(ctx, "round-1"); !errors.Is(err, ErrSlugNotFound) {
		t.Fatalf("expected ErrSlugNotFound, got %v", err)
	}

	created, err := store.Upsert(ctx, ArcadeEntry{
		Slug:        "Round-1",
		Name:        "Round 1 Main",
		APIURL:      "https://r1-backend.a.run.app/",
		OwnerEmails: []string{"Owner@Example.com"},
		ProjectID:   "Arcade-Proj-1",
		Region:      "US-CENTRAL1",
		ServiceName: "Stream-Cab-Server",
	}, "owner@example.com", false)
	if err != nil {
		t.Fatalf("Upsert create: %v", err)
	}
	if created.Slug != "round-1" || created.APIURL != "https://r1-backend.a.run.app" {
		t.Fatalf("unexpected normalized entry: %+v", created)
	}
	if !created.CreatedAt.Equal(now) || !created.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected timestamps: %+v", created)
	}

	// Mutating returned slice must not affect stored entry.
	created.OwnerEmails[0] = "tampered@example.com"
	got, err := store.Get(ctx, "round-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.HasOwner("owner@example.com") || got.HasOwner("tampered@example.com") {
		t.Fatalf("stored entry was mutated: %+v", got.OwnerEmails)
	}

	// Non-owner conflict.
	if _, err := store.Upsert(ctx, ArcadeEntry{
		Slug:   "round-1",
		Name:   "Hijack",
		APIURL: "https://evil.example.com",
	}, "stranger@example.com", false); !errors.Is(err, ErrSlugTaken) {
		t.Fatalf("expected ErrSlugTaken, got %v", err)
	}

	// Owner update preserves CreatedAt and updates UpdatedAt.
	later := now.Add(10 * time.Minute)
	store.now = func() time.Time { return later }
	updated, err := store.Upsert(ctx, ArcadeEntry{
		Slug:        "round-1",
		Name:        "Round 1 Updated",
		APIURL:      "https://r1-v2.a.run.app",
		OwnerEmails: []string{"owner@example.com", "coowner@example.com"},
	}, "owner@example.com", false)
	if err != nil {
		t.Fatalf("owner Upsert: %v", err)
	}
	if !updated.CreatedAt.Equal(now) || !updated.UpdatedAt.Equal(later) {
		t.Fatalf("timestamps not preserved/updated: created=%v updated=%v", updated.CreatedAt, updated.UpdatedAt)
	}

	// Hub admin can override update even if not listed as owner.
	if _, err := store.Upsert(ctx, ArcadeEntry{
		Slug:        "round-1",
		Name:        "Round 1 Admin",
		APIURL:      "https://r1-v3.a.run.app",
		OwnerEmails: []string{"owner@example.com", "coowner@example.com"},
	}, "hubadmin@example.com", true); err != nil {
		t.Fatalf("hub admin Upsert: %v", err)
	}

	// Non-owner delete forbidden.
	if err := store.Delete(ctx, "round-1", "stranger@example.com", false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}

	// Owner delete succeeds.
	if err := store.Delete(ctx, "round-1", "owner@example.com", false); err != nil {
		t.Fatalf("owner Delete: %v", err)
	}
	if err := store.Delete(ctx, "round-1", "owner@example.com", false); !errors.Is(err, ErrSlugNotFound) {
		t.Fatalf("expected ErrSlugNotFound on second delete, got %v", err)
	}

	// Public projection omits sensitive fields.
	pub := updated.Public()
	if pub.Slug != "round-1" || pub.Name != "Round 1 Updated" || pub.APIURL != "https://r1-v2.a.run.app" {
		t.Fatalf("unexpected public projection: %+v", pub)
	}
}
