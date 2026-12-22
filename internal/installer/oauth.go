package installer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ParseOAuthClientJSON extracts client_id and client_secret from a Google
// Cloud Console downloaded client_secret_*.json payload (web or installed).
func ParseOAuthClientJSON(raw []byte) (clientID, clientSecret string, err error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "", errors.New("empty OAuth JSON")
	}
	var doc struct {
		Web *struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"web"`
		Installed *struct {
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"installed"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return "", "", fmt.Errorf("invalid OAuth JSON: %w", err)
	}
	switch {
	case doc.Web != nil && doc.Web.ClientID != "" && doc.Web.ClientSecret != "":
		return strings.TrimSpace(doc.Web.ClientID), strings.TrimSpace(doc.Web.ClientSecret), nil
	case doc.Installed != nil && doc.Installed.ClientID != "" && doc.Installed.ClientSecret != "":
		return strings.TrimSpace(doc.Installed.ClientID), strings.TrimSpace(doc.Installed.ClientSecret), nil
	case doc.ClientID != "" && doc.ClientSecret != "":
		return strings.TrimSpace(doc.ClientID), strings.TrimSpace(doc.ClientSecret), nil
	default:
		return "", "", errors.New("JSON must contain web.client_id and web.client_secret")
	}
}

func randomURLToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// RevokeGoogleToken best-effort revokes a Google OAuth access token.
func RevokeGoogleToken(ctx context.Context, client *http.Client, revokeURL, token string) error {
	if token == "" {
		return nil
	}
	if revokeURL == "" {
		revokeURL = "https://oauth2.googleapis.com/revoke"
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	form := url.Values{"token": {token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusBadRequest {
		// 400 can simply mean the token already expired/revoked.
		return fmt.Errorf("token revoke returned HTTP %d", resp.StatusCode)
	}
	return nil
}
