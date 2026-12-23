package cloudstore

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

	reservedSlugs = map[string]struct{}{
		"deploy":      {},
		"api":         {},
		"auth":        {},
		"static":      {},
		"hub-static":  {},
		"healthz":     {},
		"privacy":     {},
		"terms":       {},
		"admin":       {},
		"super-admin": {},
		"login":       {},
		"logout":      {},
		"robots.txt":  {},
		"favicon.ico": {},
		"favicon.svg": {},
		"a":           {},
		"arcade":      {},
		"manage":      {},
		"daemon":      {},
	}
)

// IsReservedSlug reports whether slug is reserved for platform routes or static assets.
func IsReservedSlug(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	_, reserved := reservedSlugs[s]
	return reserved
}

// ValidateSlug trims, lowercases, and validates an arcade URL slug.
func ValidateSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", errors.New("slug is required")
	}
	if IsReservedSlug(s) {
		return "", fmt.Errorf("slug %q is reserved", s)
	}
	if !slugRE.MatchString(s) {
		return "", fmt.Errorf("slug %q must be 3-40 lowercase letters, digits, or hyphens and start and end with a letter or digit", s)
	}
	return s, nil
}
