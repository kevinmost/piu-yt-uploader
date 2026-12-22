package installer

import (
	"sync"
	"time"
)

const (
	sessionTTL    = 30 * time.Minute
	maxSessions   = 500
	oauthStateTTL = 10 * time.Minute
)

// Session holds a signed-in user's ephemeral Google OAuth access token in memory only.
// It is never written to disk, a database, or logs.
type Session struct {
	ID           string
	Email        string
	Name         string
	Picture      string
	AccessToken  string
	TokenExpiry  time.Time
	CreatedAt    time.Time
	ExpiresAt    time.Time
	Deploying    bool
	LastDeploy   *DeployResult
}

type oauthPending struct {
	Verifier  string
	CreatedAt time.Time
}

// SessionStore manages short-lived in-memory sessions and CSRF/PKCE OAuth states.
type SessionStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
	states   map[string]oauthPending
	now      func() time.Time
}

// NewSessionStore constructs an in-memory SessionStore.
func NewSessionStore() *SessionStore {
	return &SessionStore{
		sessions: make(map[string]*Session),
		states:   make(map[string]oauthPending),
		now:      time.Now,
	}
}

func (s *SessionStore) pruneLocked(now time.Time) {
	for id, sess := range s.sessions {
		if now.After(sess.ExpiresAt) || (!sess.TokenExpiry.IsZero() && now.After(sess.TokenExpiry)) {
			delete(s.sessions, id)
		}
	}
	for st, p := range s.states {
		if now.Sub(p.CreatedAt) > oauthStateTTL {
			delete(s.states, st)
		}
	}
}

// CreateState records a new OAuth state + PKCE verifier.
func (s *SessionStore) CreateState() (state, verifier string, err error) {
	state, err = randomURLToken(24)
	if err != nil {
		return "", "", err
	}
	verifier, err = randomURLToken(32)
	if err != nil {
		return "", "", err
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	if len(s.states) >= maxSessions {
		for k := range s.states {
			delete(s.states, k)
			break
		}
	}
	s.states[state] = oauthPending{Verifier: verifier, CreatedAt: now}
	return state, verifier, nil
}

// ConsumeState validates and removes a single-use OAuth state.
func (s *SessionStore) ConsumeState(state string) (verifier string, ok bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	p, exists := s.states[state]
	if !exists {
		return "", false
	}
	delete(s.states, state)
	return p.Verifier, true
}

// CreateSession stores a new ephemeral session in memory.
func (s *SessionStore) CreateSession(email, name, picture, accessToken string, tokenExpiry time.Time) (*Session, error) {
	id, err := randomURLToken(32)
	if err != nil {
		return nil, err
	}
	now := s.now()
	expiresAt := now.Add(sessionTTL)
	if !tokenExpiry.IsZero() && tokenExpiry.Before(expiresAt) {
		expiresAt = tokenExpiry
	}
	sess := &Session{
		ID:          id,
		Email:       email,
		Name:        name,
		Picture:     picture,
		AccessToken: accessToken,
		TokenExpiry: tokenExpiry,
		CreatedAt:   now,
		ExpiresAt:   expiresAt,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	if len(s.sessions) >= maxSessions {
		for k := range s.sessions {
			delete(s.sessions, k)
			break
		}
	}
	s.sessions[id] = sess
	return sess, nil
}

// Get returns a live session snapshot if valid.
func (s *SessionStore) Get(id string) (*Session, bool) {
	if id == "" {
		return nil, false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	sess, ok := s.sessions[id]
	if !ok {
		return nil, false
	}
	cp := *sess
	return &cp, true
}

// Delete removes a session and returns its access token for best-effort revocation.
func (s *SessionStore) Delete(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return ""
	}
	tok := sess.AccessToken
	sess.AccessToken = ""
	delete(s.sessions, id)
	return tok
}

// BeginDeploy marks a session as having an active deploy to prevent concurrent runs.
func (s *SessionStore) BeginDeploy(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok || sess.Deploying {
		return false
	}
	sess.Deploying = true
	return true
}

// EndDeploy clears the active deploy flag and optionally records the last result.
func (s *SessionStore) EndDeploy(id string, res *DeployResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return
	}
	sess.Deploying = false
	if res != nil {
		cp := *res
		sess.LastDeploy = &cp
	}
}
