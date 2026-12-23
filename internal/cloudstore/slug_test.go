package cloudstore

import "testing"

func TestValidateSlug(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"round1-burbank", "round1-burbank"},
		{"  My-Arcade-2026  ", "my-arcade-2026"},
		{"abc", "abc"},
		{"a12345678901234567890123456789012345678z", "a12345678901234567890123456789012345678z"}, // 40 chars
		{"007", "007"},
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

	invalid := []string{
		"",
		"   ",
		"ab",
		"a",
		"a123456789012345678901234567890123456789z", // 41 chars
		"-leading",
		"trailing-",
		"has_underscore",
		"has space",
		"has.dot",
		"has/slash",
		"café",
	}
	for _, in := range invalid {
		if got, err := ValidateSlug(in); err == nil {
			t.Errorf("ValidateSlug(%q) = %q, want error", in, got)
		}
	}
}

func TestIsReservedSlug(t *testing.T) {
	reserved := []string{
		"deploy", "api", "auth", "static", "hub-static", "healthz",
		"privacy", "terms", "admin", "super-admin", "login", "logout",
		"robots.txt", "favicon.ico", "favicon.svg", "a", "manage", "daemon",
		"ADMIN", "  Deploy  ",
	}
	for _, slug := range reserved {
		if !IsReservedSlug(slug) {
			t.Errorf("IsReservedSlug(%q) = false, want true", slug)
		}
		if _, err := ValidateSlug(slug); err == nil {
			t.Errorf("ValidateSlug(%q) succeeded, want reserved error", slug)
		}
	}
	if IsReservedSlug("round1-burbank") {
		t.Error("IsReservedSlug(\"round1-burbank\") = true, want false")
	}
}
