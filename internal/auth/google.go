package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kevinmost/piu-yt-uploader/internal/cloudstore"
	"github.com/kevinmost/piu-yt-uploader/internal/crypto"
	"github.com/kevinmost/piu-yt-uploader/internal/store"
)

const (
	googleAuthURL     = "https://accounts.google.com/o/oauth2/v2/auth"
	googleTokenURL    = "https://oauth2.googleapis.com/token"
	googleUserInfoURL = "https://openidconnect.googleapis.com/v1/userinfo"

	// Minimal scope set: basic identity (non-sensitive) + youtube.upload (single sensitive scope).
	defaultScopes = "openid email profile https://www.googleapis.com/auth/youtube.upload"
)

// ErrReauthRequired indicates the user's OAuth grant is missing or revoked and they must sign in again.
var ErrReauthRequired = errors.New("google re-authentication required")

// GoogleClient handles Google OAuth 2.0 authorization, token exchange, and token refresh.
type GoogleClient struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	HTTPClient   *http.Client

	// Overridable endpoints for unit testing.
	AuthURL     string
	TokenURL    string
	UserInfoURL string
}

// NewGoogleClient constructs a GoogleClient with standard Google OAuth endpoints.
func NewGoogleClient(clientID, clientSecret, redirectURL string) *GoogleClient {
	return &GoogleClient{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		HTTPClient:   &http.Client{Timeout: 20 * time.Second},
		AuthURL:      googleAuthURL,
		TokenURL:     googleTokenURL,
		UserInfoURL:  googleUserInfoURL,
	}
}

// TokenResponse represents Google's OAuth 2.0 token endpoint JSON response.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
	TokenType    string `json:"token_type"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// UserInfo represents Google's OpenID Connect userinfo response.
type UserInfo struct {
	Sub     string `json:"sub"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
}

// AuthCodeURL builds the Google OAuth consent URL with PKCE (S256), CSRF state, and offline access.
func (g *GoogleClient) AuthCodeURL(state, pkceVerifier string) string {
	q := url.Values{}
	q.Set("client_id", g.ClientID)
	q.Set("redirect_uri", g.RedirectURL)
	q.Set("response_type", "code")
	q.Set("scope", defaultScopes)
	q.Set("state", state)
	q.Set("access_type", "offline")
	// Always request consent + account picker so players can select their personal/Brand YouTube
	// channel and Google issues a fresh refresh token.
	q.Set("prompt", "consent select_account")
	q.Set("code_challenge", crypto.PKCEChallenge(pkceVerifier))
	q.Set("code_challenge_method", "S256")
	return g.AuthURL + "?" + q.Encode()
}

// Exchange exchanges an authorization code + PKCE verifier for access and refresh tokens.
func (g *GoogleClient) Exchange(ctx context.Context, code, pkceVerifier string) (TokenResponse, error) {
	form := url.Values{}
	form.Set("client_id", g.ClientID)
	form.Set("client_secret", g.ClientSecret)
	form.Set("code", code)
	form.Set("code_verifier", pkceVerifier)
	form.Set("grant_type", "authorization_code")
	form.Set("redirect_uri", g.RedirectURL)

	return g.postToken(ctx, form)
}

// Refresh refreshes an expired access token using the stored refresh token.
func (g *GoogleClient) Refresh(ctx context.Context, refreshToken string) (TokenResponse, error) {
	if refreshToken == "" {
		return TokenResponse{}, ErrReauthRequired
	}
	form := url.Values{}
	form.Set("client_id", g.ClientID)
	form.Set("client_secret", g.ClientSecret)
	form.Set("refresh_token", refreshToken)
	form.Set("grant_type", "refresh_token")

	return g.postToken(ctx, form)
}

func (g *GoogleClient) postToken(ctx context.Context, form url.Values) (TokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return TokenResponse{}, fmt.Errorf("oauth token request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return TokenResponse{}, fmt.Errorf("read oauth token response: %w", err)
	}

	var tr TokenResponse
	_ = json.Unmarshal(body, &tr)

	if resp.StatusCode != http.StatusOK {
		if tr.Error == "invalid_grant" {
			return tr, fmt.Errorf("%w: %s", ErrReauthRequired, tr.ErrorDesc)
		}
		if tr.Error != "" {
			return tr, fmt.Errorf("oauth token error (%s): %s", tr.Error, tr.ErrorDesc)
		}
		return tr, fmt.Errorf("oauth token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return tr, nil
}

// FetchUserInfo retrieves the signed-in user's Google profile using an access token.
func (g *GoogleClient) FetchUserInfo(ctx context.Context, accessToken string) (UserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.UserInfoURL, nil)
	if err != nil {
		return UserInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return UserInfo{}, fmt.Errorf("fetch userinfo: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return UserInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return UserInfo{}, fmt.Errorf("userinfo HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var info UserInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return UserInfo{}, fmt.Errorf("decode userinfo: %w", err)
	}
	if info.Sub == "" {
		return UserInfo{}, errors.New("userinfo missing sub")
	}
	return info, nil
}

// ValidAccessToken returns a valid access token for googleSub, refreshing and persisting it
// in SQLite when expired or within 2 minutes of expiry.
func (g *GoogleClient) ValidAccessToken(ctx context.Context, st *store.Store, googleSub string) (string, error) {
	u, err := st.GetUser(ctx, googleSub)
	if err != nil {
		return "", err
	}
	if u.AccessToken != "" && time.Now().UTC().Add(2*time.Minute).Before(u.TokenExpiry) {
		return u.AccessToken, nil
	}
	if u.RefreshToken == "" {
		return "", ErrReauthRequired
	}

	tr, err := g.Refresh(ctx, u.RefreshToken)
	if err != nil {
		if errors.Is(err, ErrReauthRequired) {
			_ = st.ClearUserTokens(ctx, googleSub)
		}
		return "", err
	}

	expiry := time.Now().UTC().Add(time.Duration(tr.ExpiresIn) * time.Second)
	if err := st.UpdateUserTokens(ctx, googleSub, tr.AccessToken, tr.RefreshToken, expiry); err != nil {
		return "", fmt.Errorf("persist refreshed token: %w", err)
	}
	return tr.AccessToken, nil
}

// ValidAccessTokenCloud returns a valid short-lived Google access token for googleSub using cloudstore.Store.
func (g *GoogleClient) ValidAccessTokenCloud(ctx context.Context, st cloudstore.Store, googleSub string) (string, error) {
	u, err := st.GetUser(ctx, googleSub)
	if err != nil {
		return "", err
	}
	if u.AccessToken != "" && time.Now().UTC().Add(2*time.Minute).Before(u.TokenExpiry) {
		return u.AccessToken, nil
	}
	if u.RefreshToken == "" {
		return "", ErrReauthRequired
	}

	tr, err := g.Refresh(ctx, u.RefreshToken)
	if err != nil {
		if errors.Is(err, ErrReauthRequired) {
			_ = st.ClearUserTokens(ctx, googleSub)
		}
		return "", err
	}

	expiry := time.Now().UTC().Add(time.Duration(tr.ExpiresIn) * time.Second)
	if err := st.UpdateUserTokens(ctx, googleSub, tr.AccessToken, tr.RefreshToken, expiry); err != nil {
		return "", fmt.Errorf("persist refreshed token: %w", err)
	}
	return tr.AccessToken, nil
}
