package cloudstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/kevinmost/stream-cab/internal/crypto"
)

var _ Store = (*FirestoreStore)(nil)

// FirestoreStore implements Store on Google Cloud Firestore without requiring custom composite indexes.
type FirestoreStore struct {
	client *firestore.Client
	box    *crypto.Box
}

// OpenFirestore connects to Firestore (databaseID empty uses "(default)").
func OpenFirestore(ctx context.Context, projectID, databaseID string, box *crypto.Box) (*FirestoreStore, error) {
	var (
		cl  *firestore.Client
		err error
	)
	if databaseID != "" && databaseID != "(default)" {
		cl, err = firestore.NewClientWithDatabase(ctx, projectID, databaseID)
	} else {
		cl, err = firestore.NewClient(ctx, projectID)
	}
	if err != nil {
		return nil, fmt.Errorf("open firestore: %w", err)
	}
	return &FirestoreStore{client: cl, box: box}, nil
}

func (s *FirestoreStore) Close() error {
	return s.client.Close()
}

type fsPlatformConfigDoc struct {
	ApprovedCreators []string  `firestore:"approved_creators"`
	UpdatedAt        time.Time `firestore:"updated_at"`
}

type fsArcadeDoc struct {
	Slug                 string    `firestore:"slug"`
	Name                 string    `firestore:"name"`
	OwnerEmails          []string  `firestore:"owner_emails"`
	AdminEmails          []string  `firestore:"admin_emails"`
	Timezone             string    `firestore:"timezone"`
	TitlePrefix          string    `firestore:"title_prefix"`
	OAuthClientID        string    `firestore:"oauth_client_id,omitempty"`
	OAuthClientSecretEnc string    `firestore:"oauth_client_secret_enc"`
	CreatedAt            time.Time `firestore:"created_at"`
	UpdatedAt            time.Time `firestore:"updated_at"`
}

type fsUserOAuthTokenDoc struct {
	GoogleSub       string    `firestore:"google_sub"`
	ScopeKey        string    `firestore:"scope_key"`
	RefreshTokenEnc string    `firestore:"refresh_token_enc"`
	AccessTokenEnc  string    `firestore:"access_token_enc"`
	TokenExpiry     time.Time `firestore:"token_expiry"`
	UpdatedAt       time.Time `firestore:"updated_at"`
}

type fsUserDoc struct {
	GoogleSub       string    `firestore:"google_sub"`
	Email           string    `firestore:"email"`
	Name            string    `firestore:"name"`
	Picture         string    `firestore:"picture"`
	RefreshTokenEnc string    `firestore:"refresh_token_enc"`
	AccessTokenEnc  string    `firestore:"access_token_enc"`
	TokenExpiry     time.Time `firestore:"token_expiry"`
	CreatedAt       time.Time `firestore:"created_at"`
	UpdatedAt       time.Time `firestore:"updated_at"`
}

type fsSessionDoc struct {
	UserSub   string    `firestore:"user_sub"`
	ExpiresAt time.Time `firestore:"expires_at"`
	CreatedAt time.Time `firestore:"created_at"`
}

type fsJobDoc struct {
	ID             string    `firestore:"id"`
	ArcadeSlug     string    `firestore:"arcade_slug"`
	CabID          string    `firestore:"cab_id"`
	CabName        string    `firestore:"cab_name"`
	CabStatusKey   string    `firestore:"cab_status_key"` // "<cabID>:<status>" avoids composite indexes
	ReplayID       string    `firestore:"replay_id"`
	UserSub        string    `firestore:"user_sub"`
	UserEmail      string    `firestore:"user_email"`
	Title          string    `firestore:"title"`
	Status         string    `firestore:"status"`
	StatusDetail   string    `firestore:"status_detail"`
	BytesUploaded  int64     `firestore:"bytes_uploaded"`
	BytesTotal     int64     `firestore:"bytes_total"`
	Trimmed        bool      `firestore:"trimmed"`
	DurationSec    float64   `firestore:"duration_sec"`
	YouTubeVideoID string    `firestore:"youtube_video_id"`
	ErrorCode      string    `firestore:"error_code"`
	ErrorMessage   string    `firestore:"error_message"`
	CreatedAt      time.Time `firestore:"created_at"`
	UpdatedAt      time.Time `firestore:"updated_at"`
}

type fsCommandDoc struct {
	ID             string    `firestore:"id"`
	ArcadeSlug     string    `firestore:"arcade_slug"`
	CabID          string    `firestore:"cab_id"`
	CabStatusKey   string    `firestore:"cab_status_key"` // "<cabID>:<status>" avoids composite indexes
	Type           string    `firestore:"type"`
	RequestedBy    string    `firestore:"requested_by"`
	Status         string    `firestore:"status"`
	StatusDetail   string    `firestore:"status_detail"`
	ResultReplayID string    `firestore:"result_replay_id"`
	ErrorMessage   string    `firestore:"error_message"`
	CreatedAt      time.Time `firestore:"created_at"`
	UpdatedAt      time.Time `firestore:"updated_at"`
	ExpiresAt      time.Time `firestore:"expires_at"`
}

func isNotFoundErr(err error) bool {
	return status.Code(err) == codes.NotFound
}

func isAlreadyExistsErr(err error) bool {
	return status.Code(err) == codes.AlreadyExists
}

func oauthTokenDocID(googleSub, scopeKey string) string {
	return googleSub + "__" + scopeKey
}

func (s *FirestoreStore) GetPlatformConfig(ctx context.Context) (PlatformConfig, error) {
	snap, err := s.client.Collection("platform").Doc("config").Get(ctx)
	if isNotFoundErr(err) {
		return PlatformConfig{}, nil
	}
	if err != nil {
		return PlatformConfig{}, err
	}
	var doc fsPlatformConfigDoc
	if err := snap.DataTo(&doc); err != nil {
		return PlatformConfig{}, err
	}
	return PlatformConfig{
		ApprovedCreators: NormalizeEmails(doc.ApprovedCreators),
		UpdatedAt:        doc.UpdatedAt.UTC(),
	}, nil
}

func (s *FirestoreStore) SetApprovedCreators(ctx context.Context, emails []string) error {
	doc := fsPlatformConfigDoc{
		ApprovedCreators: NormalizeEmails(emails),
		UpdatedAt:        time.Now().UTC(),
	}
	_, err := s.client.Collection("platform").Doc("config").Set(ctx, doc)
	return err
}

func (s *FirestoreStore) CreateArcade(ctx context.Context, a Arcade) error {
	slug, err := ValidateSlug(a.Slug)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	a.Slug = slug
	a.OwnerEmails = NormalizeEmails(a.OwnerEmails)
	a.AdminEmails = NormalizeEmails(a.AdminEmails)
	a.OAuthClientID = strings.TrimSpace(a.OAuthClientID)
	secretEnc, err := s.box.Encrypt(strings.TrimSpace(a.OAuthClientSecret))
	if err != nil {
		return err
	}
	doc := fsArcadeDoc{
		Slug:                 a.Slug,
		Name:                 a.Name,
		OwnerEmails:          a.OwnerEmails,
		AdminEmails:          a.AdminEmails,
		Timezone:             a.Timezone,
		TitlePrefix:          a.TitlePrefix,
		OAuthClientID:        a.OAuthClientID,
		OAuthClientSecretEnc: secretEnc,
		CreatedAt:            a.CreatedAt.UTC(),
		UpdatedAt:            now,
	}
	_, err = s.client.Collection("arcades").Doc(a.Slug).Create(ctx, doc)
	if isAlreadyExistsErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *FirestoreStore) UpsertArcade(ctx context.Context, a Arcade) error {
	slug, err := ValidateSlug(a.Slug)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if a.CreatedAt.IsZero() {
		if existing, err := s.GetArcade(ctx, slug); err == nil {
			a.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			a.CreatedAt = now
		}
	}
	a.Slug = slug
	a.OwnerEmails = NormalizeEmails(a.OwnerEmails)
	a.AdminEmails = NormalizeEmails(a.AdminEmails)
	a.OAuthClientID = strings.TrimSpace(a.OAuthClientID)
	secretEnc, err := s.box.Encrypt(strings.TrimSpace(a.OAuthClientSecret))
	if err != nil {
		return err
	}
	doc := fsArcadeDoc{
		Slug:                 a.Slug,
		Name:                 a.Name,
		OwnerEmails:          a.OwnerEmails,
		AdminEmails:          a.AdminEmails,
		Timezone:             a.Timezone,
		TitlePrefix:          a.TitlePrefix,
		OAuthClientID:        a.OAuthClientID,
		OAuthClientSecretEnc: secretEnc,
		CreatedAt:            a.CreatedAt.UTC(),
		UpdatedAt:            now,
	}
	_, err = s.client.Collection("arcades").Doc(a.Slug).Set(ctx, doc)
	return err
}

func (s *FirestoreStore) GetArcade(ctx context.Context, slug string) (Arcade, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return Arcade{}, ErrNotFound
	}
	snap, err := s.client.Collection("arcades").Doc(key).Get(ctx)
	if isNotFoundErr(err) {
		return Arcade{}, ErrNotFound
	}
	if err != nil {
		return Arcade{}, err
	}
	var doc fsArcadeDoc
	if err := snap.DataTo(&doc); err != nil {
		return Arcade{}, err
	}
	return s.fromFSArcade(snap.Ref.ID, doc)
}

func (s *FirestoreStore) ListArcades(ctx context.Context) ([]Arcade, error) {
	it := s.client.Collection("arcades").Documents(ctx)
	defer it.Stop()

	var out []Arcade
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsArcadeDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		a, err := s.fromFSArcade(snap.Ref.ID, doc)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

func (s *FirestoreStore) ListArcadesByAdmin(ctx context.Context, email string) ([]Arcade, error) {
	target := strings.ToLower(strings.TrimSpace(email))
	if target == "" {
		return nil, nil
	}
	all, err := s.ListArcades(ctx)
	if err != nil {
		return nil, err
	}
	var out []Arcade
	for _, a := range all {
		if containsEmail(a.OwnerEmails, target) || containsEmail(a.AdminEmails, target) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *FirestoreStore) DeleteArcade(ctx context.Context, slug string) error {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return ErrNotFound
	}
	ref := s.client.Collection("arcades").Doc(key)
	if _, err := ref.Get(ctx); err != nil {
		if isNotFoundErr(err) {
			return ErrNotFound
		}
		return err
	}
	_, err := ref.Delete(ctx)
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) fromFSArcade(id string, doc fsArcadeDoc) (Arcade, error) {
	secret, err := s.box.Decrypt(doc.OAuthClientSecretEnc)
	if err != nil {
		return Arcade{}, err
	}
	slug := doc.Slug
	if slug == "" {
		slug = id
	}
	return Arcade{
		Slug:              slug,
		Name:              doc.Name,
		OwnerEmails:       NormalizeEmails(doc.OwnerEmails),
		AdminEmails:       NormalizeEmails(doc.AdminEmails),
		Timezone:          doc.Timezone,
		TitlePrefix:       doc.TitlePrefix,
		OAuthClientID:     doc.OAuthClientID,
		OAuthClientSecret: secret,
		CreatedAt:         doc.CreatedAt.UTC(),
		UpdatedAt:         doc.UpdatedAt.UTC(),
	}, nil
}

func (s *FirestoreStore) GetUserOAuthToken(ctx context.Context, googleSub, scopeKey string) (UserOAuthToken, error) {
	if googleSub == "" || scopeKey == "" {
		return UserOAuthToken{}, ErrNotFound
	}
	snap, err := s.client.Collection("user_oauth_tokens").Doc(oauthTokenDocID(googleSub, scopeKey)).Get(ctx)
	if isNotFoundErr(err) {
		return UserOAuthToken{}, ErrNotFound
	}
	if err != nil {
		return UserOAuthToken{}, err
	}
	var doc fsUserOAuthTokenDoc
	if err := snap.DataTo(&doc); err != nil {
		return UserOAuthToken{}, err
	}
	refresh, err := s.box.Decrypt(doc.RefreshTokenEnc)
	if err != nil {
		return UserOAuthToken{}, err
	}
	access, err := s.box.Decrypt(doc.AccessTokenEnc)
	if err != nil {
		return UserOAuthToken{}, err
	}
	return UserOAuthToken{
		GoogleSub:    doc.GoogleSub,
		ScopeKey:     doc.ScopeKey,
		RefreshToken: refresh,
		AccessToken:  access,
		TokenExpiry:  doc.TokenExpiry.UTC(),
		UpdatedAt:    doc.UpdatedAt.UTC(),
	}, nil
}

func (s *FirestoreStore) UpsertUserOAuthToken(ctx context.Context, tok UserOAuthToken) error {
	if tok.GoogleSub == "" || tok.ScopeKey == "" {
		return errors.New("google_sub and scope_key are required")
	}
	if tok.RefreshToken == "" {
		if existing, err := s.GetUserOAuthToken(ctx, tok.GoogleSub, tok.ScopeKey); err == nil {
			tok.RefreshToken = existing.RefreshToken
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	refreshEnc, err := s.box.Encrypt(tok.RefreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(tok.AccessToken)
	if err != nil {
		return err
	}
	doc := fsUserOAuthTokenDoc{
		GoogleSub:       tok.GoogleSub,
		ScopeKey:        tok.ScopeKey,
		RefreshTokenEnc: refreshEnc,
		AccessTokenEnc:  accessEnc,
		TokenExpiry:     tok.TokenExpiry.UTC(),
		UpdatedAt:       time.Now().UTC(),
	}
	_, err = s.client.Collection("user_oauth_tokens").Doc(oauthTokenDocID(tok.GoogleSub, tok.ScopeKey)).Set(ctx, doc)
	return err
}

func (s *FirestoreStore) ClearUserOAuthToken(ctx context.Context, googleSub, scopeKey string) error {
	if googleSub == "" || scopeKey == "" {
		return nil
	}
	_, err := s.client.Collection("user_oauth_tokens").Doc(oauthTokenDocID(googleSub, scopeKey)).Update(ctx, []firestore.Update{
		{Path: "refresh_token_enc", Value: ""},
		{Path: "access_token_enc", Value: ""},
		{Path: "token_expiry", Value: time.Time{}},
		{Path: "updated_at", Value: time.Now().UTC()},
	})
	if isNotFoundErr(err) {
		return nil
	}
	return err
}

func (s *FirestoreStore) UpsertUser(ctx context.Context, u User) error {
	now := time.Now().UTC()
	existing, err := s.GetUser(ctx, u.GoogleSub)
	if err == nil {
		if u.RefreshToken == "" {
			u.RefreshToken = existing.RefreshToken
		}
		if u.CreatedAt.IsZero() {
			u.CreatedAt = existing.CreatedAt
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	refreshEnc, err := s.box.Encrypt(u.RefreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(u.AccessToken)
	if err != nil {
		return err
	}

	doc := fsUserDoc{
		GoogleSub:       u.GoogleSub,
		Email:           u.Email,
		Name:            u.Name,
		Picture:         u.Picture,
		RefreshTokenEnc: refreshEnc,
		AccessTokenEnc:  accessEnc,
		TokenExpiry:     u.TokenExpiry.UTC(),
		CreatedAt:       u.CreatedAt.UTC(),
		UpdatedAt:       now,
	}
	_, err = s.client.Collection("users").Doc(u.GoogleSub).Set(ctx, doc)
	return err
}

func (s *FirestoreStore) GetUser(ctx context.Context, googleSub string) (User, error) {
	snap, err := s.client.Collection("users").Doc(googleSub).Get(ctx)
	if isNotFoundErr(err) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	var doc fsUserDoc
	if err := snap.DataTo(&doc); err != nil {
		return User{}, err
	}
	refresh, err := s.box.Decrypt(doc.RefreshTokenEnc)
	if err != nil {
		return User{}, err
	}
	access, err := s.box.Decrypt(doc.AccessTokenEnc)
	if err != nil {
		return User{}, err
	}
	return User{
		GoogleSub:    doc.GoogleSub,
		Email:        doc.Email,
		Name:         doc.Name,
		Picture:      doc.Picture,
		RefreshToken: refresh,
		AccessToken:  access,
		TokenExpiry:  doc.TokenExpiry.UTC(),
		CreatedAt:    doc.CreatedAt.UTC(),
		UpdatedAt:    doc.UpdatedAt.UTC(),
	}, nil
}

func (s *FirestoreStore) ListRecentUsers(ctx context.Context, limit int) ([]User, error) {
	if limit <= 0 {
		limit = 50
	}
	it := s.client.Collection("users").OrderBy("updated_at", firestore.Desc).Limit(limit).Documents(ctx)
	defer it.Stop()

	var out []User
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsUserDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		out = append(out, User{
			GoogleSub: doc.GoogleSub,
			Email:     doc.Email,
			Name:      doc.Name,
			Picture:   doc.Picture,
			CreatedAt: doc.CreatedAt.UTC(),
			UpdatedAt: doc.UpdatedAt.UTC(),
		})
	}
	return out, nil
}

func (s *FirestoreStore) UpdateUserTokens(ctx context.Context, googleSub, accessToken, refreshToken string, expiry time.Time) error {
	existing, err := s.GetUser(ctx, googleSub)
	if err != nil {
		return err
	}
	if refreshToken == "" {
		refreshToken = existing.RefreshToken
	}
	refreshEnc, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(accessToken)
	if err != nil {
		return err
	}
	_, err = s.client.Collection("users").Doc(googleSub).Update(ctx, []firestore.Update{
		{Path: "refresh_token_enc", Value: refreshEnc},
		{Path: "access_token_enc", Value: accessEnc},
		{Path: "token_expiry", Value: expiry.UTC()},
		{Path: "updated_at", Value: time.Now().UTC()},
	})
	return err
}

func (s *FirestoreStore) ClearUserTokens(ctx context.Context, googleSub string) error {
	_, err := s.client.Collection("users").Doc(googleSub).Update(ctx, []firestore.Update{
		{Path: "refresh_token_enc", Value: ""},
		{Path: "access_token_enc", Value: ""},
		{Path: "token_expiry", Value: time.Time{}},
		{Path: "updated_at", Value: time.Now().UTC()},
	})
	return err
}

func (s *FirestoreStore) CreateSession(ctx context.Context, userSub string, ttl time.Duration) (string, error) {
	rawToken, err := crypto.RandomToken(32)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	doc := fsSessionDoc{
		UserSub:   userSub,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	if _, err := s.client.Collection("sessions").Doc(crypto.HashToken(rawToken)).Set(ctx, doc); err != nil {
		return "", err
	}
	return rawToken, nil
}

func (s *FirestoreStore) GetUserBySession(ctx context.Context, rawToken string, ttl time.Duration) (User, error) {
	if rawToken == "" {
		return User{}, ErrNotFound
	}
	hash := crypto.HashToken(rawToken)
	ref := s.client.Collection("sessions").Doc(hash)
	snap, err := ref.Get(ctx)
	if isNotFoundErr(err) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	var doc fsSessionDoc
	if err := snap.DataTo(&doc); err != nil {
		return User{}, err
	}
	now := time.Now().UTC()
	if now.After(doc.ExpiresAt) {
		_, _ = ref.Delete(ctx)
		return User{}, ErrNotFound
	}
	if time.Until(doc.ExpiresAt) < ttl/2 {
		_, _ = ref.Update(ctx, []firestore.Update{{Path: "expires_at", Value: now.Add(ttl)}})
	}
	return s.GetUser(ctx, doc.UserSub)
}

func (s *FirestoreStore) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.client.Collection("sessions").Doc(crypto.HashToken(rawToken)).Delete(ctx)
	if isNotFoundErr(err) {
		return nil
	}
	return err
}

func (s *FirestoreStore) UpsertCab(ctx context.Context, c Cab) error {
	now := time.Now().UTC()
	c.AllowedEmails = NormalizeEmails(c.AllowedEmails)
	c.TriggerEmails = NormalizeEmails(c.TriggerEmails)
	c.AdminEmails = NormalizeEmails(c.AdminEmails)
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	c.UpdatedAt = now
	_, err := s.client.Collection("cabs").Doc(c.ID).Set(ctx, c)
	return err
}

func (s *FirestoreStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	snap, err := s.client.Collection("cabs").Doc(cabID).Get(ctx)
	if isNotFoundErr(err) {
		return Cab{}, ErrNotFound
	}
	if err != nil {
		return Cab{}, err
	}
	var c Cab
	if err := snap.DataTo(&c); err != nil {
		return Cab{}, err
	}
	c.ID = snap.Ref.ID
	return c, nil
}

func (s *FirestoreStore) GetCabByTokenHash(ctx context.Context, tokenHash string) (Cab, error) {
	if tokenHash == "" {
		return Cab{}, ErrNotFound
	}
	it := s.client.Collection("cabs").Where("daemon_token_hash", "==", tokenHash).Limit(1).Documents(ctx)
	defer it.Stop()

	snap, err := it.Next()
	if errors.Is(err, iterator.Done) {
		return Cab{}, ErrNotFound
	}
	if err != nil {
		return Cab{}, err
	}
	var c Cab
	if err := snap.DataTo(&c); err != nil {
		return Cab{}, err
	}
	c.ID = snap.Ref.ID
	return c, nil
}

func (s *FirestoreStore) ListCabs(ctx context.Context) ([]Cab, error) {
	it := s.client.Collection("cabs").Documents(ctx)
	defer it.Stop()

	var out []Cab
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var c Cab
		if err := snap.DataTo(&c); err != nil {
			return nil, err
		}
		c.ID = snap.Ref.ID
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *FirestoreStore) ListCabsByArcade(ctx context.Context, arcadeSlug string) ([]Cab, error) {
	it := s.client.Collection("cabs").Where("arcade_slug", "==", arcadeSlug).Documents(ctx)
	defer it.Stop()

	var out []Cab
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var c Cab
		if err := snap.DataTo(&c); err != nil {
			return nil, err
		}
		c.ID = snap.Ref.ID
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *FirestoreStore) DeleteCab(ctx context.Context, cabID string) error {
	ref := s.client.Collection("cabs").Doc(cabID)
	if _, err := ref.Get(ctx); err != nil {
		if isNotFoundErr(err) {
			return ErrNotFound
		}
		return err
	}

	// Clean up replays subcollection documents so no orphaned subcollection remains.
	it := ref.Collection("replays").Documents(ctx)
	defer it.Stop()
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return err
		}
		if _, err := snap.Ref.Delete(ctx); err != nil && !isNotFoundErr(err) {
			return err
		}
	}

	if _, err := ref.Delete(ctx); err != nil && !isNotFoundErr(err) {
		return err
	}
	return nil
}

func (s *FirestoreStore) UpdateCabHeartbeat(ctx context.Context, cabID string, obsConnected, replayActive bool, obsVersion, daemonVersion string, seenAt time.Time) error {
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "obs_connected", Value: obsConnected},
		{Path: "replay_buffer_active", Value: replayActive},
		{Path: "obs_version", Value: obsVersion},
		{Path: "daemon_version", Value: daemonVersion},
		{Path: "last_seen_at", Value: seenAt.UTC()},
	})
	return err
}

func (s *FirestoreStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "active_until", Value: activeUntil.UTC()},
	})
	return err
}

func (s *FirestoreStore) UpsertReplay(ctx context.Context, r ReplayMeta) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := s.client.Collection("cabs").Doc(r.CabID).Collection("replays").Doc(r.ID).Set(ctx, r)
	return err
}

func (s *FirestoreStore) GetReplay(ctx context.Context, cabID, replayID string) (ReplayMeta, error) {
	snap, err := s.client.Collection("cabs").Doc(cabID).Collection("replays").Doc(replayID).Get(ctx)
	if isNotFoundErr(err) {
		return ReplayMeta{}, ErrNotFound
	}
	if err != nil {
		return ReplayMeta{}, err
	}
	var r ReplayMeta
	if err := snap.DataTo(&r); err != nil {
		return ReplayMeta{}, err
	}
	return r, nil
}

func (s *FirestoreStore) ListReplaysByCab(ctx context.Context, cabID string, maxAge time.Duration, limit int) ([]ReplayMeta, error) {
	if limit <= 0 {
		limit = 20
	}
	cutoff := time.Now().UTC().Add(-maxAge)
	it := s.client.Collection("cabs").Doc(cabID).Collection("replays").
		OrderBy("recorded_at", firestore.Desc).
		Limit(limit).
		Documents(ctx)
	defer it.Stop()

	var out []ReplayMeta
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var r ReplayMeta
		if err := snap.DataTo(&r); err != nil {
			return nil, err
		}
		if maxAge > 0 && r.RecordedAt.Before(cutoff) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *FirestoreStore) CreateJob(ctx context.Context, j Job) error {
	now := time.Now().UTC()
	if j.CreatedAt.IsZero() {
		j.CreatedAt = now
	}
	j.UpdatedAt = now
	_, err := s.client.Collection("jobs").Doc(j.ID).Set(ctx, toFSJob(j))
	return err
}

func (s *FirestoreStore) UpdateJob(ctx context.Context, j Job) error {
	j.UpdatedAt = time.Now().UTC()
	_, err := s.client.Collection("jobs").Doc(j.ID).Set(ctx, toFSJob(j))
	return err
}

func (s *FirestoreStore) GetJob(ctx context.Context, jobID string) (Job, error) {
	snap, err := s.client.Collection("jobs").Doc(jobID).Get(ctx)
	if isNotFoundErr(err) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	var doc fsJobDoc
	if err := snap.DataTo(&doc); err != nil {
		return Job{}, err
	}
	return fromFSJob(doc), nil
}

func (s *FirestoreStore) ListJobsByUser(ctx context.Context, userSub string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	it := s.client.Collection("jobs").Where("user_sub", "==", userSub).Documents(ctx)
	defer it.Stop()

	var out []Job
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsJobDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		out = append(out, fromFSJob(doc))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *FirestoreStore) ListJobsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 25
	}
	it := s.client.Collection("jobs").Where("user_sub", "==", userSub).Documents(ctx)
	defer it.Stop()

	var out []Job
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsJobDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		if doc.ArcadeSlug != arcadeSlug {
			continue
		}
		out = append(out, fromFSJob(doc))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *FirestoreStore) ListPendingJobsByCab(ctx context.Context, cabID string, limit int) ([]Job, error) {
	if limit <= 0 {
		limit = 5
	}
	key := cabID + ":" + string(JobStatusQueued)
	it := s.client.Collection("jobs").Where("cab_status_key", "==", key).Limit(limit).Documents(ctx)
	defer it.Stop()

	var out []Job
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsJobDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		out = append(out, fromFSJob(doc))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *FirestoreStore) CreateCommand(ctx context.Context, cmd Command) error {
	now := time.Now().UTC()
	if cmd.CreatedAt.IsZero() {
		cmd.CreatedAt = now
	}
	cmd.UpdatedAt = now
	_, err := s.client.Collection("commands").Doc(cmd.ID).Set(ctx, toFSCommand(cmd))
	return err
}

func (s *FirestoreStore) GetCommand(ctx context.Context, cmdID string) (Command, error) {
	snap, err := s.client.Collection("commands").Doc(cmdID).Get(ctx)
	if isNotFoundErr(err) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	var doc fsCommandDoc
	if err := snap.DataTo(&doc); err != nil {
		return Command{}, err
	}
	return fromFSCommand(doc), nil
}

func (s *FirestoreStore) UpdateCommand(ctx context.Context, cmd Command) error {
	cmd.UpdatedAt = time.Now().UTC()
	_, err := s.client.Collection("commands").Doc(cmd.ID).Set(ctx, toFSCommand(cmd))
	return err
}

func (s *FirestoreStore) ListPendingCommandsByCab(ctx context.Context, cabID string, now time.Time) ([]Command, error) {
	key := cabID + ":" + string(CommandPending)
	it := s.client.Collection("commands").Where("cab_status_key", "==", key).Limit(10).Documents(ctx)
	defer it.Stop()

	var out []Command
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsCommandDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		cmd := fromFSCommand(doc)
		if !cmd.ExpiresAt.IsZero() && now.After(cmd.ExpiresAt) {
			cmd.Status = CommandFailed
			cmd.ErrorMessage = "Timed out waiting for cab daemon"
			cmd.StatusDetail = cmd.ErrorMessage
			_ = s.UpdateCommand(ctx, cmd)
			continue
		}
		out = append(out, cmd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func toFSJob(j Job) fsJobDoc {
	return fsJobDoc{
		ID:             j.ID,
		ArcadeSlug:     j.ArcadeSlug,
		CabID:          j.CabID,
		CabName:        j.CabName,
		CabStatusKey:   j.CabID + ":" + string(j.Status),
		ReplayID:       j.ReplayID,
		UserSub:        j.UserSub,
		UserEmail:      j.UserEmail,
		Title:          j.Title,
		Status:         string(j.Status),
		StatusDetail:   j.StatusDetail,
		BytesUploaded:  j.BytesUploaded,
		BytesTotal:     j.BytesTotal,
		Trimmed:        j.Trimmed,
		DurationSec:    j.DurationSec,
		YouTubeVideoID: j.YouTubeVideoID,
		ErrorCode:      j.ErrorCode,
		ErrorMessage:   j.ErrorMessage,
		CreatedAt:      j.CreatedAt.UTC(),
		UpdatedAt:      j.UpdatedAt.UTC(),
	}
}

func fromFSJob(d fsJobDoc) Job {
	j := Job{
		ID:             d.ID,
		ArcadeSlug:     d.ArcadeSlug,
		CabID:          d.CabID,
		CabName:        d.CabName,
		ReplayID:       d.ReplayID,
		UserSub:        d.UserSub,
		UserEmail:      d.UserEmail,
		Title:          d.Title,
		Status:         JobStatus(d.Status),
		StatusDetail:   d.StatusDetail,
		BytesUploaded:  d.BytesUploaded,
		BytesTotal:     d.BytesTotal,
		Trimmed:        d.Trimmed,
		DurationSec:    d.DurationSec,
		YouTubeVideoID: d.YouTubeVideoID,
		ErrorCode:      d.ErrorCode,
		ErrorMessage:   d.ErrorMessage,
		CreatedAt:      d.CreatedAt.UTC(),
		UpdatedAt:      d.UpdatedAt.UTC(),
	}
	j.CanRetry = j.Status == JobStatusFailed
	return j
}

func toFSCommand(c Command) fsCommandDoc {
	return fsCommandDoc{
		ID:             c.ID,
		ArcadeSlug:     c.ArcadeSlug,
		CabID:          c.CabID,
		CabStatusKey:   c.CabID + ":" + string(c.Status),
		Type:           c.Type,
		RequestedBy:    c.RequestedBy,
		Status:         string(c.Status),
		StatusDetail:   c.StatusDetail,
		ResultReplayID: c.ResultReplayID,
		ErrorMessage:   c.ErrorMessage,
		CreatedAt:      c.CreatedAt.UTC(),
		UpdatedAt:      c.UpdatedAt.UTC(),
		ExpiresAt:      c.ExpiresAt.UTC(),
	}
}

func fromFSCommand(d fsCommandDoc) Command {
	return Command{
		ID:             d.ID,
		ArcadeSlug:     d.ArcadeSlug,
		CabID:          d.CabID,
		Type:           d.Type,
		RequestedBy:    d.RequestedBy,
		Status:         CommandStatus(d.Status),
		StatusDetail:   d.StatusDetail,
		ResultReplayID: d.ResultReplayID,
		ErrorMessage:   d.ErrorMessage,
		CreatedAt:      d.CreatedAt.UTC(),
		UpdatedAt:      d.UpdatedAt.UTC(),
		ExpiresAt:      d.ExpiresAt.UTC(),
	}
}
