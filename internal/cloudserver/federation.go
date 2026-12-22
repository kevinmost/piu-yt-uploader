package cloudserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
)

const (
	authCodeTTL = 60 * time.Second
	mediaURLTTL = 2 * time.Hour
)

// oauthCookiePayload is stored JSON base64url-encoded in the oauthStateCookieName cookie.
type oauthCookiePayload struct {
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	ReturnTo string `json:"return_to,omitempty"`
}

// authCodePayload is AES-256-GCM encrypted and passed via #auth_code=<token> to an allowed frontend.
type authCodePayload struct {
	Session   string `json:"s"`
	ExpiresAt int64  `json:"exp"`
	Origin    string `json:"o"`
}

// replayView extends ReplayMeta with short-lived HMAC-signed preview URLs.
type replayView struct {
	cloudstore.ReplayMeta
	ThumbURL     string `json:"thumb_url,omitempty"`
	TimelapseURL string `json:"timelapse_url,omitempty"`
}

func normalizeOrigin(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

func normalizeAllowedOrigins(origins []string) []string {
	seen := make(map[string]struct{}, len(origins))
	out := make([]string, 0, len(origins))
	for _, raw := range origins {
		norm := normalizeOrigin(raw)
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

func (s *Server) matchAllowedOrigin(rawOrigin string) (string, bool) {
	norm := normalizeOrigin(rawOrigin)
	if norm == "" {
		return "", false
	}
	_, ok := s.allowedOrigins[norm]
	return norm, ok
}

func (s *Server) validateReturnTo(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if _, ok := s.matchAllowedOrigin(scheme + "://" + u.Host); !ok {
		return ""
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	return u.String()
}

func encodeOAuthCookie(p oauthCookiePayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeOAuthCookie(val string) (oauthCookiePayload, error) {
	raw, err := base64.RawURLEncoding.DecodeString(val)
	if err != nil {
		return oauthCookiePayload{}, err
	}
	var p oauthCookiePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return oauthCookiePayload{}, err
	}
	return p, nil
}

func deriveDomainKey(secret []byte, domain string) []byte {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write(secret)
	return h.Sum(nil)
}

func (s *Server) encryptAuthCode(rawSession, returnOrigin string, now time.Time) (string, error) {
	payload := authCodePayload{
		Session:   rawSession,
		ExpiresAt: now.UTC().Add(authCodeTTL).Unix(),
		Origin:    normalizeOrigin(returnOrigin),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return s.authCodeBox.Encrypt(string(raw))
}

func (s *Server) decryptAuthCode(token string) (authCodePayload, error) {
	plain, err := s.authCodeBox.Decrypt(strings.TrimSpace(token))
	if err != nil || plain == "" {
		return authCodePayload{}, errors.New("invalid auth code")
	}
	var payload authCodePayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return authCodePayload{}, errors.New("invalid auth code payload")
	}
	return payload, nil
}

func (s *Server) redirectAuthError(w http.ResponseWriter, r *http.Request, returnTo, errCode string) {
	valid := s.validateReturnTo(returnTo)
	if valid != "" {
		u, err := url.Parse(valid)
		if err == nil {
			q := u.Query()
			q.Set("auth_error", errCode)
			u.RawQuery = q.Encode()
			u.Fragment = ""
			http.Redirect(w, r, u.String(), http.StatusFound)
			return
		}
	}
	http.Redirect(w, r, "/?auth_error="+url.QueryEscape(errCode), http.StatusFound)
}

func (s *Server) applyCORS(w http.ResponseWriter, r *http.Request) bool {
	rawOrigin := r.Header.Get("Origin")
	matchedOrigin, ok := s.matchAllowedOrigin(rawOrigin)
	if ok {
		w.Header().Set("Access-Control-Allow-Origin", matchedOrigin)
		w.Header().Add("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return true
		}
	}
	return false
}

func (s *Server) handleAuthExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body"})
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing auth code"})
		return
	}

	payload, err := s.decryptAuthCode(req.Code)
	if err != nil {
		s.cfg.Logger.Warn("Auth code exchange failed: invalid token")
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid auth code"})
		return
	}
	if time.Now().UTC().Unix() > payload.ExpiresAt {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Auth code expired"})
		return
	}
	if payload.Session == "" || payload.Origin == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Invalid auth code payload"})
		return
	}
	reqOrigin := normalizeOrigin(r.Header.Get("Origin"))
	if reqOrigin == "" || reqOrigin != payload.Origin {
		s.cfg.Logger.Warn("Auth code exchange rejected: origin mismatch", "request_origin", reqOrigin, "expected_origin", payload.Origin)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Origin does not match auth code"})
		return
	}

	if _, err := s.store.GetUserBySession(r.Context(), payload.Session, s.cfg.SessionTTL); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Session is invalid or expired"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"session_token": payload.Session,
	})
}

func (s *Server) computeMediaSig(kind, cabID, replayID string, exp int64) []byte {
	mac := hmac.New(sha256.New, s.mediaHMACKey)
	mac.Write([]byte(kind))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(cabID))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(replayID))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(strconv.FormatInt(exp, 10)))
	return mac.Sum(nil)
}

func (s *Server) signMediaURL(kind, cabID, replayID string, now time.Time) string {
	exp := now.UTC().Add(mediaURLTTL).Unix()
	sig := hex.EncodeToString(s.computeMediaSig(kind, cabID, replayID, exp))
	return fmt.Sprintf("/api/cabs/%s/replays/%s/%s?exp=%d&sig=%s",
		url.PathEscape(cabID),
		url.PathEscape(replayID),
		kind,
		exp,
		sig,
	)
}

func (s *Server) verifyMediaSignature(kind, cabID, replayID, expStr, sigHex string, now time.Time) bool {
	if expStr == "" || sigHex == "" {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || exp < now.UTC().Unix() {
		return false
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	expected := s.computeMediaSig(kind, cabID, replayID, exp)
	return hmac.Equal(got, expected)
}

func (s *Server) initFederationKeys() error {
	secret := s.cfg.SigningSecret
	if len(secret) == 0 {
		return errors.New("signing secret is empty")
	}
	box, err := crypto.NewBox(deriveDomainKey(secret, "stream-cab-auth-code-v1"))
	if err != nil {
		return err
	}
	s.authCodeBox = box
	s.mediaHMACKey = deriveDomainKey(secret, "stream-cab-media-sig-v1")
	return nil
}
