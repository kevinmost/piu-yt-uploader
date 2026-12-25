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

type fsUserDoc struct {
	GoogleSub       string    `firestore:"google_sub"`
	RefreshTokenEnc string    `firestore:"refresh_token_enc"`
	AccessTokenEnc  string    `firestore:"access_token_enc"`
	TokenExpiry     time.Time `firestore:"token_expiry"`
	CreatedAt       time.Time `firestore:"created_at"`
	UpdatedAt       time.Time `firestore:"updated_at"`
}

type fsArcadeProfileDoc struct {
	ArcadeSlug             string            `firestore:"arcade_slug"`
	UserSub                string            `firestore:"user_sub"`
	DisplayName            string            `firestore:"display_name"`
	GameTags               map[string]string `firestore:"game_tags,omitempty"`
	AutoSaveSessions       bool              `firestore:"auto_save_sessions,omitempty"`
	AutoSaveEnabledAt      time.Time         `firestore:"auto_save_enabled_at,omitempty"`
	YouTubeRefreshTokenEnc string            `firestore:"youtube_refresh_token_enc"`
	YouTubeAccessTokenEnc  string            `firestore:"youtube_access_token_enc"`
	YouTubeTokenExpiry     time.Time         `firestore:"youtube_token_expiry"`
	CreatedAt              time.Time         `firestore:"created_at"`
	UpdatedAt              time.Time         `firestore:"updated_at"`
}

type fsSessionDoc struct {
	UserSub   string    `firestore:"user_sub"`
	ExpiresAt time.Time `firestore:"expires_at"`
	CreatedAt time.Time `firestore:"created_at"`
}

type fsClipDoc struct {
	ID            string    `firestore:"id"`
	ArcadeSlug    string    `firestore:"arcade_slug"`
	CabID         string    `firestore:"cab_id"`
	CabName       string    `firestore:"cab_name"`
	CabStatusKey  string    `firestore:"cab_status_key"` // "<cabID>:<status>" avoids composite indexes
	UserSub       string    `firestore:"user_sub"`
	Title         string    `firestore:"title"`
	StartTime     time.Time `firestore:"start_time"`
	EndTime       time.Time `firestore:"end_time"`
	DurationSec   float64   `firestore:"duration_sec"`
	SizeBytes     int64     `firestore:"size_bytes"`
	BytesUploaded int64     `firestore:"bytes_uploaded"`
	Status        string    `firestore:"status"`
	StatusDetail  string    `firestore:"status_detail"`
	VideoBlobKey  string    `firestore:"video_blob_key"`
	ErrorMessage  string    `firestore:"error_message"`
	AutoSaved     bool      `firestore:"auto_saved,omitempty"`
	CreatedAt     time.Time `firestore:"created_at"`
	UpdatedAt     time.Time `firestore:"updated_at"`
	ExpiresAt     time.Time `firestore:"expires_at"`
}

type fsJobDoc struct {
	ID             string    `firestore:"id"`
	ArcadeSlug     string    `firestore:"arcade_slug"`
	CabID          string    `firestore:"cab_id"`
	CabName        string    `firestore:"cab_name"`
	CabStatusKey   string    `firestore:"cab_status_key"` // "<cabID>:<status>" avoids composite indexes
	ClipID         string    `firestore:"clip_id"`
	UserSub        string    `firestore:"user_sub"`
	Title          string    `firestore:"title"`
	Status         string    `firestore:"status"`
	StatusDetail   string    `firestore:"status_detail"`
	BytesUploaded  int64     `firestore:"bytes_uploaded"`
	BytesTotal     int64     `firestore:"bytes_total"`
	DurationSec    float64   `firestore:"duration_sec"`
	YouTubeVideoID string    `firestore:"youtube_video_id"`
	ErrorCode      string    `firestore:"error_code"`
	ErrorMessage   string    `firestore:"error_message"`
	Archived       bool      `firestore:"archived,omitempty"`
	CreatedAt      time.Time `firestore:"created_at"`
	UpdatedAt      time.Time `firestore:"updated_at"`
}

type fsCommandDoc struct {
	ID             string    `firestore:"id"`
	ArcadeSlug     string    `firestore:"arcade_slug"`
	CabID          string    `firestore:"cab_id"`
	CabStatusKey   string    `firestore:"cab_status_key"` // "<cabID>:<status>" avoids composite indexes
	Type           string    `firestore:"type"`
	RequestedBySub string    `firestore:"requested_by_sub"`
	Status         string    `firestore:"status"`
	StatusDetail   string    `firestore:"status_detail"`
	ErrorMessage   string    `firestore:"error_message"`
	ResultJSON     string    `firestore:"result_json,omitempty"`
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

type fsPlatformConfigDoc struct {
	SuperAdminSubs []string  `firestore:"super_admin_subs"`
	UpdatedAt      time.Time `firestore:"updated_at"`
}

func (s *FirestoreStore) platformConfigRef() *firestore.DocumentRef {
	return s.client.Collection("platform_config").Doc("singleton")
}

// --- Platform super-admins ---

func (s *FirestoreStore) ListSuperAdminSubs(ctx context.Context) ([]string, error) {
	snap, err := s.platformConfigRef().Get(ctx)
	if isNotFoundErr(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc fsPlatformConfigDoc
	if err := snap.DataTo(&doc); err != nil {
		return nil, err
	}
	return NormalizeIDs(doc.SuperAdminSubs), nil
}

func (s *FirestoreStore) AddSuperAdmin(ctx context.Context, userSub string) error {
	sub := strings.TrimSpace(userSub)
	if sub == "" {
		return errors.New("super-admin sub is required")
	}
	ref := s.platformConfigRef()
	return s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		var doc fsPlatformConfigDoc
		snap, err := tx.Get(ref)
		if err != nil && !isNotFoundErr(err) {
			return err
		}
		if err == nil {
			if err := snap.DataTo(&doc); err != nil {
				return err
			}
		}
		doc.SuperAdminSubs = NormalizeIDs(append(doc.SuperAdminSubs, sub))
		doc.UpdatedAt = time.Now().UTC()
		return tx.Set(ref, doc)
	})
}

func (s *FirestoreStore) RemoveSuperAdmin(ctx context.Context, userSub string) error {
	sub := strings.TrimSpace(userSub)
	if sub == "" {
		return ErrNotFound
	}
	ref := s.platformConfigRef()
	return s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if isNotFoundErr(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var doc fsPlatformConfigDoc
		if err := snap.DataTo(&doc); err != nil {
			return err
		}
		subs := NormalizeIDs(doc.SuperAdminSubs)
		if !containsID(subs, sub) {
			return ErrNotFound
		}
		if len(subs) <= 1 {
			return ErrLastSuperAdmin
		}
		next := make([]string, 0, len(subs)-1)
		for _, id := range subs {
			if id != sub {
				next = append(next, id)
			}
		}
		doc.SuperAdminSubs = next
		doc.UpdatedAt = time.Now().UTC()
		return tx.Set(ref, doc)
	})
}

// --- Invite codes ---

func (s *FirestoreStore) CreateInviteCode(ctx context.Context, inv InviteCode) error {
	inv.Code = normalizeInviteCode(inv.Code)
	if inv.Code == "" {
		return errors.New("invite code is required")
	}
	if inv.Kind == "" {
		return errors.New("invite kind is required")
	}
	inv.ArcadeSlug = strings.ToLower(strings.TrimSpace(inv.ArcadeSlug))
	inv.CreatedBySub = strings.TrimSpace(inv.CreatedBySub)
	inv.RedeemedBySub = strings.TrimSpace(inv.RedeemedBySub)
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now().UTC()
	} else {
		inv.CreatedAt = inv.CreatedAt.UTC()
	}
	if !inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = inv.ExpiresAt.UTC()
	}
	if !inv.RedeemedAt.IsZero() {
		inv.RedeemedAt = inv.RedeemedAt.UTC()
	}
	_, err := s.client.Collection("invite_codes").Doc(inv.Code).Create(ctx, inv)
	if isAlreadyExistsErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *FirestoreStore) GetInviteCode(ctx context.Context, code string) (InviteCode, error) {
	key := normalizeInviteCode(code)
	if key == "" {
		return InviteCode{}, ErrNotFound
	}
	snap, err := s.client.Collection("invite_codes").Doc(key).Get(ctx)
	if isNotFoundErr(err) {
		return InviteCode{}, ErrNotFound
	}
	if err != nil {
		return InviteCode{}, err
	}
	var inv InviteCode
	if err := snap.DataTo(&inv); err != nil {
		return InviteCode{}, err
	}
	return normalizeInviteTimes(inv, snap.Ref.ID), nil
}

func (s *FirestoreStore) ListInviteCodes(ctx context.Context, kind InviteKind, arcadeSlug string) ([]InviteCode, error) {
	slug := strings.ToLower(strings.TrimSpace(arcadeSlug))
	var q firestore.Query
	if kind != "" {
		q = s.client.Collection("invite_codes").Where("kind", "==", string(kind))
	} else {
		q = s.client.Collection("invite_codes").Query
	}
	it := q.Documents(ctx)
	defer it.Stop()

	var out []InviteCode
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var inv InviteCode
		if err := snap.DataTo(&inv); err != nil {
			return nil, err
		}
		inv = normalizeInviteTimes(inv, snap.Ref.ID)
		if slug != "" && strings.ToLower(strings.TrimSpace(inv.ArcadeSlug)) != slug {
			continue
		}
		out = append(out, inv)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

func (s *FirestoreStore) RedeemInviteCode(ctx context.Context, code, userSub string, expectedKind InviteKind, expectedSlug string) (InviteCode, error) {
	key := normalizeInviteCode(code)
	sub := strings.TrimSpace(userSub)
	slug := strings.ToLower(strings.TrimSpace(expectedSlug))
	if key == "" || sub == "" {
		return InviteCode{}, fmt.Errorf("%w: invite code and user are required", ErrInviteInvalid)
	}

	ref := s.client.Collection("invite_codes").Doc(key)
	var redeemed InviteCode
	err := s.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if isNotFoundErr(err) {
			return fmt.Errorf("%w: invite code not found", ErrInviteInvalid)
		}
		if err != nil {
			return err
		}
		var inv InviteCode
		if err := snap.DataTo(&inv); err != nil {
			return err
		}
		inv = normalizeInviteTimes(inv, snap.Ref.ID)
		if inv.Kind != expectedKind {
			return fmt.Errorf("%w: invite code is for %s, not %s", ErrInviteInvalid, inv.Kind, expectedKind)
		}
		if slug != "" && strings.ToLower(strings.TrimSpace(inv.ArcadeSlug)) != slug {
			return fmt.Errorf("%w: invite code is not valid for arcade %q", ErrInviteInvalid, slug)
		}
		if strings.TrimSpace(inv.RedeemedBySub) != "" {
			return fmt.Errorf("%w: invite code has already been redeemed", ErrInviteInvalid)
		}
		now := time.Now().UTC()
		if !inv.ExpiresAt.IsZero() && now.After(inv.ExpiresAt) {
			return fmt.Errorf("%w: invite code has expired", ErrInviteInvalid)
		}
		inv.RedeemedBySub = sub
		inv.RedeemedAt = now
		if err := tx.Set(ref, inv); err != nil {
			return err
		}
		redeemed = inv
		return nil
	})
	if err != nil {
		return InviteCode{}, err
	}
	return redeemed, nil
}

func (s *FirestoreStore) DeleteInviteCode(ctx context.Context, code string) error {
	key := normalizeInviteCode(code)
	if key == "" {
		return ErrNotFound
	}
	ref := s.client.Collection("invite_codes").Doc(key)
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

func normalizeInviteTimes(inv InviteCode, id string) InviteCode {
	if inv.Code == "" {
		inv.Code = id
	}
	if !inv.CreatedAt.IsZero() {
		inv.CreatedAt = inv.CreatedAt.UTC()
	}
	if !inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = inv.ExpiresAt.UTC()
	}
	if !inv.RedeemedAt.IsZero() {
		inv.RedeemedAt = inv.RedeemedAt.UTC()
	}
	return inv
}

// --- Arcades ---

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
	a.OwnerSub = strings.TrimSpace(a.OwnerSub)
	a.AdminSubs = NormalizeIDs(a.AdminSubs)
	a.CreatedAt = a.CreatedAt.UTC()
	a.UpdatedAt = now
	_, err = s.client.Collection("arcades").Doc(a.Slug).Create(ctx, a)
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
	a.OwnerSub = strings.TrimSpace(a.OwnerSub)
	a.AdminSubs = NormalizeIDs(a.AdminSubs)
	a.CreatedAt = a.CreatedAt.UTC()
	a.UpdatedAt = now
	_, err = s.client.Collection("arcades").Doc(a.Slug).Set(ctx, a)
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
	var a Arcade
	if err := snap.DataTo(&a); err != nil {
		return Arcade{}, err
	}
	return normalizeArcade(a, snap.Ref.ID), nil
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
		var a Arcade
		if err := snap.DataTo(&a); err != nil {
			return nil, err
		}
		out = append(out, normalizeArcade(a, snap.Ref.ID))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Slug < out[j].Slug
	})
	return out, nil
}

func (s *FirestoreStore) ListArcadesByAdminSub(ctx context.Context, userSub string) ([]Arcade, error) {
	target := strings.TrimSpace(userSub)
	if target == "" {
		return nil, nil
	}
	all, err := s.ListArcades(ctx)
	if err != nil {
		return nil, err
	}
	var out []Arcade
	for _, a := range all {
		if strings.TrimSpace(a.OwnerSub) == target || containsID(a.AdminSubs, target) {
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

func normalizeArcade(a Arcade, id string) Arcade {
	if a.Slug == "" {
		a.Slug = id
	}
	a.OwnerSub = strings.TrimSpace(a.OwnerSub)
	a.AdminSubs = NormalizeIDs(a.AdminSubs)
	a.CreatedAt = a.CreatedAt.UTC()
	a.UpdatedAt = a.UpdatedAt.UTC()
	return a
}

// --- Users & sessions ---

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
	if strings.TrimSpace(googleSub) == "" {
		return User{}, ErrNotFound
	}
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
	var expiry time.Time
	if !doc.TokenExpiry.IsZero() {
		expiry = doc.TokenExpiry.UTC()
	}
	return User{
		GoogleSub:    doc.GoogleSub,
		RefreshToken: refresh,
		AccessToken:  access,
		TokenExpiry:  expiry,
		CreatedAt:    doc.CreatedAt.UTC(),
		UpdatedAt:    doc.UpdatedAt.UTC(),
	}, nil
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
	if isNotFoundErr(err) {
		return ErrNotFound
	}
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

// --- Cabs ---

func (s *FirestoreStore) UpsertCab(ctx context.Context, c Cab) error {
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	} else {
		c.CreatedAt = c.CreatedAt.UTC()
	}
	if !c.LastSeenAt.IsZero() {
		c.LastSeenAt = c.LastSeenAt.UTC()
	}
	if !c.ActiveUntil.IsZero() {
		c.ActiveUntil = c.ActiveUntil.UTC()
	}
	if !c.LastSplitAt.IsZero() {
		c.LastSplitAt = c.LastSplitAt.UTC()
	}
	c.UpdatedAt = now
	_, err := s.client.Collection("cabs").Doc(c.ID).Set(ctx, c)
	return err
}

func (s *FirestoreStore) GetCab(ctx context.Context, cabID string) (Cab, error) {
	if strings.TrimSpace(cabID) == "" {
		return Cab{}, ErrNotFound
	}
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
	return normalizeCab(c, snap.Ref.ID), nil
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
	return normalizeCab(c, snap.Ref.ID), nil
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
		out = append(out, normalizeCab(c, snap.Ref.ID))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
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
		out = append(out, normalizeCab(c, snap.Ref.ID))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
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

	// Clean up members subcollection documents so no orphaned membership rows remain.
	it := ref.Collection("members").Documents(ctx)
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

	// Clean up timeline document.
	if _, err := s.client.Collection("cab_timelines").Doc(cabID).Delete(ctx); err != nil && !isNotFoundErr(err) {
		return err
	}

	if _, err := ref.Delete(ctx); err != nil && !isNotFoundErr(err) {
		return err
	}
	return nil
}

func (s *FirestoreStore) UpdateCabHeartbeat(ctx context.Context, cabID string, hb CabHeartbeat) error {
	seen := hb.SeenAt.UTC()
	if hb.SeenAt.IsZero() {
		seen = time.Now().UTC()
	}
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "obs_connected", Value: hb.OBSConnected},
		{Path: "recording_active", Value: hb.RecordingActive},
		{Path: "split_supported", Value: hb.SplitSupported},
		{Path: "recording_error", Value: hb.RecordingError},
		{Path: "dvr_retention_hours", Value: hb.DVRRetentionHours},
		{Path: "dvr_chunk_count", Value: hb.DVRChunkCount},
		{Path: "dvr_span_sec", Value: hb.DVRSpanSec},
		{Path: "obs_version", Value: hb.OBSVersion},
		{Path: "daemon_version", Value: hb.DaemonVersion},
		{Path: "obs_sources", Value: hb.OBSSources},
		{Path: "last_seen_at", Value: seen},
	})
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) TouchCabActivity(ctx context.Context, cabID string, activeUntil time.Time) error {
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "active_until", Value: activeUntil.UTC()},
	})
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) TouchCabSplit(ctx context.Context, cabID string, splitAt time.Time) error {
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "last_split_at", Value: splitAt.UTC()},
	})
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) UpdateCabSettings(ctx context.Context, cabID string, settings CabSettings) error {
	// Doc("") yields a nil ref, which would not report as not-found.
	if strings.TrimSpace(cabID) == "" {
		return ErrNotFound
	}
	updates := []firestore.Update{{Path: "updated_at", Value: time.Now().UTC()}}
	if settings.Name != nil {
		updates = append(updates, firestore.Update{Path: "name", Value: *settings.Name})
	}
	if settings.GameType != nil {
		updates = append(updates, firestore.Update{Path: "game_type", Value: *settings.GameType})
	}
	if settings.OBSCaptureSource != nil {
		updates = append(updates, firestore.Update{Path: "obs_capture_source", Value: *settings.OBSCaptureSource})
	}
	if settings.AutoSaveDisabled != nil {
		updates = append(updates, firestore.Update{Path: "auto_save_disabled", Value: *settings.AutoSaveDisabled})
	}
	if settings.TunnelEnabled != nil {
		updates = append(updates, firestore.Update{Path: "tunnel_enabled", Value: *settings.TunnelEnabled})
	}
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, updates)
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) SetCabTokenHash(ctx context.Context, cabID, hash string) error {
	if strings.TrimSpace(cabID) == "" {
		return ErrNotFound
	}
	_, err := s.client.Collection("cabs").Doc(cabID).Update(ctx, []firestore.Update{
		{Path: "daemon_token_hash", Value: hash},
		{Path: "updated_at", Value: time.Now().UTC()},
	})
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func normalizeCab(c Cab, id string) Cab {
	c.ID = id
	if !c.LastSeenAt.IsZero() {
		c.LastSeenAt = c.LastSeenAt.UTC()
	}
	if !c.ActiveUntil.IsZero() {
		c.ActiveUntil = c.ActiveUntil.UTC()
	}
	if !c.LastSplitAt.IsZero() {
		c.LastSplitAt = c.LastSplitAt.UTC()
	}
	if !c.CreatedAt.IsZero() {
		c.CreatedAt = c.CreatedAt.UTC()
	}
	if !c.UpdatedAt.IsZero() {
		c.UpdatedAt = c.UpdatedAt.UTC()
	}
	return c
}

// --- Arcade profiles ---

func (s *FirestoreStore) UpsertArcadeProfile(ctx context.Context, p ArcadeProfile) error {
	p.ArcadeSlug = strings.ToLower(strings.TrimSpace(p.ArcadeSlug))
	p.UserSub = strings.TrimSpace(p.UserSub)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	if p.ArcadeSlug == "" || p.UserSub == "" || p.DisplayName == "" {
		return errors.New("arcade_slug, user_sub, and display_name are required")
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		if existing, err := s.GetArcadeProfile(ctx, p.ArcadeSlug, p.UserSub); err == nil {
			p.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			p.CreatedAt = now
		}
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = now
	_, err := s.client.Collection("arcades").Doc(p.ArcadeSlug).Collection("profiles").Doc(p.UserSub).Set(ctx, map[string]any{
		"arcade_slug":  p.ArcadeSlug,
		"user_sub":     p.UserSub,
		"display_name": p.DisplayName,
		"created_at":   p.CreatedAt,
		"updated_at":   p.UpdatedAt,
	}, firestore.MergeAll)
	return err
}

func (s *FirestoreStore) GetArcadeProfile(ctx context.Context, arcadeSlug, userSub string) (ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return ArcadeProfile{}, ErrNotFound
	}
	snap, err := s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Doc(userSub).Get(ctx)
	if isNotFoundErr(err) {
		return ArcadeProfile{}, ErrNotFound
	}
	if err != nil {
		return ArcadeProfile{}, err
	}
	var doc fsArcadeProfileDoc
	if err := snap.DataTo(&doc); err != nil {
		return ArcadeProfile{}, err
	}
	refresh, err := s.box.Decrypt(doc.YouTubeRefreshTokenEnc)
	if err != nil {
		return ArcadeProfile{}, fmt.Errorf("decrypt arcade youtube refresh token: %w", err)
	}
	access, err := s.box.Decrypt(doc.YouTubeAccessTokenEnc)
	if err != nil {
		return ArcadeProfile{}, fmt.Errorf("decrypt arcade youtube access token: %w", err)
	}
	p := ArcadeProfile{
		ArcadeSlug:          arcadeSlug,
		UserSub:             userSub,
		DisplayName:         doc.DisplayName,
		GameTags:            doc.GameTags,
		AutoSaveSessions:    doc.AutoSaveSessions,
		YouTubeRefreshToken: refresh,
		YouTubeAccessToken:  access,
	}
	if !doc.AutoSaveEnabledAt.IsZero() {
		p.AutoSaveEnabledAt = doc.AutoSaveEnabledAt.UTC()
	}
	if !doc.YouTubeTokenExpiry.IsZero() {
		p.YouTubeTokenExpiry = doc.YouTubeTokenExpiry.UTC()
	}
	if !doc.CreatedAt.IsZero() {
		p.CreatedAt = doc.CreatedAt.UTC()
	}
	if !doc.UpdatedAt.IsZero() {
		p.UpdatedAt = doc.UpdatedAt.UTC()
	}
	return p, nil
}

func (s *FirestoreStore) SetArcadeProfileGameTag(ctx context.Context, arcadeSlug, userSub, gameType, tag string) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	gameType = strings.ToLower(strings.TrimSpace(gameType))
	tag = strings.TrimSpace(tag)
	if arcadeSlug == "" || userSub == "" || gameType == "" {
		return errors.New("arcade_slug, user_sub, and game_type are required")
	}
	now := time.Now().UTC()
	created := now
	tags := map[string]string{}
	if existing, err := s.GetArcadeProfile(ctx, arcadeSlug, userSub); err == nil {
		if !existing.CreatedAt.IsZero() {
			created = existing.CreatedAt
		}
		for k, v := range existing.GameTags {
			tags[k] = v
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if tag == "" {
		delete(tags, gameType)
	} else {
		tags[gameType] = tag
	}
	_, err := s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Doc(userSub).Set(ctx, map[string]any{
		"arcade_slug": arcadeSlug,
		"user_sub":    userSub,
		"game_tags":   tags,
		"created_at":  created.UTC(),
		"updated_at":  now,
	}, firestore.MergeAll)
	return err
}

func (s *FirestoreStore) SetArcadeProfileAutoSave(ctx context.Context, arcadeSlug, userSub string, enabled bool, enabledAt time.Time) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return errors.New("arcade_slug and user_sub are required")
	}
	now := time.Now().UTC()
	created := now
	if existing, err := s.GetArcadeProfile(ctx, arcadeSlug, userSub); err == nil {
		if !existing.CreatedAt.IsZero() {
			created = existing.CreatedAt
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if !enabledAt.IsZero() {
		enabledAt = enabledAt.UTC()
	}
	_, err := s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Doc(userSub).Set(ctx, map[string]any{
		"arcade_slug":          arcadeSlug,
		"user_sub":             userSub,
		"auto_save_sessions":   enabled,
		"auto_save_enabled_at": enabledAt,
		"created_at":           created.UTC(),
		"updated_at":           now,
	}, firestore.MergeAll)
	return err
}

func (s *FirestoreStore) UpdateArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub, accessToken, refreshToken string, expiry time.Time) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return errors.New("arcade_slug and user_sub are required")
	}
	now := time.Now().UTC()
	created := now
	existing, err := s.GetArcadeProfile(ctx, arcadeSlug, userSub)
	if err == nil {
		if !existing.CreatedAt.IsZero() {
			created = existing.CreatedAt
		}
		if refreshToken == "" {
			refreshToken = existing.YouTubeRefreshToken
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	refreshEnc, err := s.box.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	accessEnc, err := s.box.Encrypt(accessToken)
	if err != nil {
		return err
	}
	_, err = s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Doc(userSub).Set(ctx, map[string]any{
		"arcade_slug":               arcadeSlug,
		"user_sub":                  userSub,
		"youtube_refresh_token_enc": refreshEnc,
		"youtube_access_token_enc":  accessEnc,
		"youtube_token_expiry":      expiry.UTC(),
		"created_at":                created.UTC(),
		"updated_at":                now,
	}, firestore.MergeAll)
	return err
}

func (s *FirestoreStore) ClearArcadeProfileYouTubeTokens(ctx context.Context, arcadeSlug, userSub string) error {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	userSub = strings.TrimSpace(userSub)
	if arcadeSlug == "" || userSub == "" {
		return ErrNotFound
	}
	_, err := s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Doc(userSub).Update(ctx, []firestore.Update{
		{Path: "youtube_refresh_token_enc", Value: ""},
		{Path: "youtube_access_token_enc", Value: ""},
		{Path: "youtube_token_expiry", Value: time.Time{}},
		{Path: "updated_at", Value: time.Now().UTC()},
	})
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	return err
}

func (s *FirestoreStore) ListArcadeProfiles(ctx context.Context, arcadeSlug string) ([]ArcadeProfile, error) {
	arcadeSlug = strings.ToLower(strings.TrimSpace(arcadeSlug))
	if arcadeSlug == "" {
		return []ArcadeProfile{}, nil
	}
	it := s.client.Collection("arcades").Doc(arcadeSlug).Collection("profiles").Documents(ctx)
	defer it.Stop()

	out := []ArcadeProfile{}
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var p ArcadeProfile
		if err := snap.DataTo(&p); err != nil {
			return nil, err
		}
		p.ArcadeSlug = arcadeSlug
		if p.UserSub == "" {
			p.UserSub = snap.Ref.ID
		}
		if !p.AutoSaveEnabledAt.IsZero() {
			p.AutoSaveEnabledAt = p.AutoSaveEnabledAt.UTC()
		}
		if !p.CreatedAt.IsZero() {
			p.CreatedAt = p.CreatedAt.UTC()
		}
		if !p.UpdatedAt.IsZero() {
			p.UpdatedAt = p.UpdatedAt.UTC()
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DisplayName != out[j].DisplayName {
			return out[i].DisplayName < out[j].DisplayName
		}
		return out[i].UserSub < out[j].UserSub
	})
	return out, nil
}

// --- Cab members ---

func (s *FirestoreStore) UpsertCabMember(ctx context.Context, m CabMember) error {
	m.CabID = strings.TrimSpace(m.CabID)
	m.UserSub = strings.TrimSpace(m.UserSub)
	if m.CabID == "" || m.UserSub == "" {
		return errors.New("cab_id and user_sub are required")
	}
	now := time.Now().UTC()
	if m.CreatedAt.IsZero() {
		if existing, err := s.GetCabMember(ctx, m.CabID, m.UserSub); err == nil {
			m.CreatedAt = existing.CreatedAt
		} else if !errors.Is(err, ErrNotFound) {
			return err
		} else {
			m.CreatedAt = now
		}
	}
	if m.Status == "" {
		m.Status = MemberPending
	}
	if m.Role == "" {
		m.Role = RoleMember
	}
	m.CreatedAt = m.CreatedAt.UTC()
	m.UpdatedAt = now
	_, err := s.client.Collection("cabs").Doc(m.CabID).Collection("members").Doc(m.UserSub).Set(ctx, m)
	return err
}

func (s *FirestoreStore) GetCabMember(ctx context.Context, cabID, userSub string) (CabMember, error) {
	cabID = strings.TrimSpace(cabID)
	userSub = strings.TrimSpace(userSub)
	if cabID == "" || userSub == "" {
		return CabMember{}, ErrNotFound
	}
	snap, err := s.client.Collection("cabs").Doc(cabID).Collection("members").Doc(userSub).Get(ctx)
	if isNotFoundErr(err) {
		return CabMember{}, ErrNotFound
	}
	if err != nil {
		return CabMember{}, err
	}
	var m CabMember
	if err := snap.DataTo(&m); err != nil {
		return CabMember{}, err
	}
	return normalizeCabMember(m), nil
}

func (s *FirestoreStore) ListCabMembers(ctx context.Context, cabID string) ([]CabMember, error) {
	it := s.client.Collection("cabs").Doc(cabID).Collection("members").Documents(ctx)
	defer it.Stop()

	var out []CabMember
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var m CabMember
		if err := snap.DataTo(&m); err != nil {
			return nil, err
		}
		out = append(out, normalizeCabMember(m))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].UserSub < out[j].UserSub
	})
	return out, nil
}

func (s *FirestoreStore) ListCabMembershipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string) ([]CabMember, error) {
	userSub = strings.TrimSpace(userSub)
	if userSub == "" {
		return nil, nil
	}
	cabs, err := s.ListCabsByArcade(ctx, arcadeSlug)
	if err != nil {
		return nil, err
	}
	var out []CabMember
	for _, c := range cabs {
		m, err := s.GetCabMember(ctx, c.ID, userSub)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CabID < out[j].CabID })
	return out, nil
}

func (s *FirestoreStore) DeleteCabMember(ctx context.Context, cabID, userSub string) error {
	cabID = strings.TrimSpace(cabID)
	userSub = strings.TrimSpace(userSub)
	if cabID == "" || userSub == "" {
		return ErrNotFound
	}
	ref := s.client.Collection("cabs").Doc(cabID).Collection("members").Doc(userSub)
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

func normalizeCabMember(m CabMember) CabMember {
	if !m.CreatedAt.IsZero() {
		m.CreatedAt = m.CreatedAt.UTC()
	}
	if !m.UpdatedAt.IsZero() {
		m.UpdatedAt = m.UpdatedAt.UTC()
	}
	return m
}

// --- Cab timelines ---

func (s *FirestoreStore) UpsertCabTimeline(ctx context.Context, tl CabTimeline) error {
	tl.CabID = strings.TrimSpace(tl.CabID)
	if tl.CabID == "" {
		return errors.New("cab_id is required")
	}
	chunks := make([]DVRChunkMeta, len(tl.Chunks))
	for i, ch := range tl.Chunks {
		if !ch.StartTime.IsZero() {
			ch.StartTime = ch.StartTime.UTC()
		}
		if !ch.EndTime.IsZero() {
			ch.EndTime = ch.EndTime.UTC()
		}
		chunks[i] = ch
	}
	tl.Chunks = chunks
	tl.UpdatedAt = time.Now().UTC()
	_, err := s.client.Collection("cab_timelines").Doc(tl.CabID).Set(ctx, tl)
	return err
}

func (s *FirestoreStore) GetCabTimeline(ctx context.Context, cabID string) (CabTimeline, error) {
	cabID = strings.TrimSpace(cabID)
	if cabID == "" {
		return CabTimeline{}, ErrNotFound
	}
	snap, err := s.client.Collection("cab_timelines").Doc(cabID).Get(ctx)
	if isNotFoundErr(err) {
		return CabTimeline{}, ErrNotFound
	}
	if err != nil {
		return CabTimeline{}, err
	}
	var tl CabTimeline
	if err := snap.DataTo(&tl); err != nil {
		return CabTimeline{}, err
	}
	if tl.CabID == "" {
		tl.CabID = snap.Ref.ID
	}
	if tl.Chunks == nil {
		tl.Chunks = []DVRChunkMeta{}
	}
	for i := range tl.Chunks {
		if !tl.Chunks[i].StartTime.IsZero() {
			tl.Chunks[i].StartTime = tl.Chunks[i].StartTime.UTC()
		}
		if !tl.Chunks[i].EndTime.IsZero() {
			tl.Chunks[i].EndTime = tl.Chunks[i].EndTime.UTC()
		}
	}
	if !tl.UpdatedAt.IsZero() {
		tl.UpdatedAt = tl.UpdatedAt.UTC()
	}
	return tl, nil
}

// --- Clips ---

func (s *FirestoreStore) CreateClip(ctx context.Context, c Clip) error {
	now := time.Now().UTC()
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.Status == "" {
		c.Status = ClipStatusQueued
	}
	c.UpdatedAt = now
	_, err := s.client.Collection("clips").Doc(c.ID).Set(ctx, toFSClip(c))
	return err
}

func (s *FirestoreStore) UpdateClip(ctx context.Context, c Clip) error {
	c.UpdatedAt = time.Now().UTC()
	_, err := s.client.Collection("clips").Doc(c.ID).Set(ctx, toFSClip(c))
	return err
}

func (s *FirestoreStore) GetClip(ctx context.Context, clipID string) (Clip, error) {
	if strings.TrimSpace(clipID) == "" {
		return Clip{}, ErrNotFound
	}
	snap, err := s.client.Collection("clips").Doc(clipID).Get(ctx)
	if isNotFoundErr(err) {
		return Clip{}, ErrNotFound
	}
	if err != nil {
		return Clip{}, err
	}
	var doc fsClipDoc
	if err := snap.DataTo(&doc); err != nil {
		return Clip{}, err
	}
	return fromFSClip(doc), nil
}

func (s *FirestoreStore) DeleteClip(ctx context.Context, clipID string) error {
	clipID = strings.TrimSpace(clipID)
	if clipID == "" {
		return ErrNotFound
	}
	ref := s.client.Collection("clips").Doc(clipID)
	snap, err := ref.Get(ctx)
	if isNotFoundErr(err) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !snap.Exists() {
		return ErrNotFound
	}
	_, err = ref.Delete(ctx)
	return err
}

func (s *FirestoreStore) ListClipsByUserAndArcade(ctx context.Context, userSub, arcadeSlug string, limit int) ([]Clip, error) {
	if limit <= 0 {
		limit = 25
	}
	it := s.client.Collection("clips").Where("user_sub", "==", userSub).Documents(ctx)
	defer it.Stop()

	var out []Clip
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsClipDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		if doc.ArcadeSlug != arcadeSlug {
			continue
		}
		out = append(out, fromFSClip(doc))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *FirestoreStore) ListPendingClipsByCab(ctx context.Context, cabID string, limit int) ([]Clip, error) {
	if limit <= 0 {
		limit = 5
	}
	key := cabID + ":" + string(ClipStatusQueued)
	it := s.client.Collection("clips").Where("cab_status_key", "==", key).Documents(ctx)
	defer it.Stop()

	var out []Clip
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		var doc fsClipDoc
		if err := snap.DataTo(&doc); err != nil {
			return nil, err
		}
		out = append(out, fromFSClip(doc))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AutoSaved != out[j].AutoSaved {
			return !out[i].AutoSaved
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- Auto-save claims ---

type fsAutoSaveClaimDoc struct {
	ExpiresAt time.Time `firestore:"expires_at"`
}

func (s *FirestoreStore) RecordAutoSaveClaim(ctx context.Context, claimID string, expiresAt time.Time) (bool, error) {
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return false, errors.New("claim id is required")
	}
	var exp time.Time
	if !expiresAt.IsZero() {
		exp = expiresAt.UTC()
	}
	_, err := s.client.Collection("auto_save_claims").Doc(claimID).Create(ctx, fsAutoSaveClaimDoc{ExpiresAt: exp})
	if isAlreadyExistsErr(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *FirestoreStore) DeleteAutoSaveClaim(ctx context.Context, claimID string) error {
	claimID = strings.TrimSpace(claimID)
	if claimID == "" {
		return nil
	}
	_, err := s.client.Collection("auto_save_claims").Doc(claimID).Delete(ctx)
	if isNotFoundErr(err) {
		return nil
	}
	return err
}

// --- Upload jobs ---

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
	if strings.TrimSpace(jobID) == "" {
		return Job{}, ErrNotFound
	}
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

// --- Commands ---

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
	if strings.TrimSpace(cmdID) == "" {
		return Command{}, ErrNotFound
	}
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
			cmd.StatusDetail = "Timed out waiting for cab daemon"
			_ = s.UpdateCommand(ctx, cmd)
			continue
		}
		out = append(out, cmd)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func toFSClip(c Clip) fsClipDoc {
	var exp time.Time
	if !c.ExpiresAt.IsZero() {
		exp = c.ExpiresAt.UTC()
	}
	return fsClipDoc{
		ID:            c.ID,
		ArcadeSlug:    c.ArcadeSlug,
		CabID:         c.CabID,
		CabName:       c.CabName,
		CabStatusKey:  c.CabID + ":" + string(c.Status),
		UserSub:       c.UserSub,
		Title:         c.Title,
		StartTime:     c.StartTime.UTC(),
		EndTime:       c.EndTime.UTC(),
		DurationSec:   c.DurationSec,
		SizeBytes:     c.SizeBytes,
		BytesUploaded: c.BytesUploaded,
		Status:        string(c.Status),
		StatusDetail:  c.StatusDetail,
		VideoBlobKey:  c.VideoBlobKey,
		ErrorMessage:  c.ErrorMessage,
		AutoSaved:     c.AutoSaved,
		CreatedAt:     c.CreatedAt.UTC(),
		UpdatedAt:     c.UpdatedAt.UTC(),
		ExpiresAt:     exp,
	}
}

func fromFSClip(d fsClipDoc) Clip {
	var exp time.Time
	if !d.ExpiresAt.IsZero() {
		exp = d.ExpiresAt.UTC()
	}
	return Clip{
		ID:            d.ID,
		ArcadeSlug:    d.ArcadeSlug,
		CabID:         d.CabID,
		CabName:       d.CabName,
		UserSub:       d.UserSub,
		Title:         d.Title,
		StartTime:     d.StartTime.UTC(),
		EndTime:       d.EndTime.UTC(),
		DurationSec:   d.DurationSec,
		SizeBytes:     d.SizeBytes,
		BytesUploaded: d.BytesUploaded,
		Status:        ClipStatus(d.Status),
		StatusDetail:  d.StatusDetail,
		VideoBlobKey:  d.VideoBlobKey,
		ErrorMessage:  d.ErrorMessage,
		AutoSaved:     d.AutoSaved,
		CreatedAt:     d.CreatedAt.UTC(),
		UpdatedAt:     d.UpdatedAt.UTC(),
		ExpiresAt:     exp,
	}
}

func toFSJob(j Job) fsJobDoc {
	return fsJobDoc{
		ID:             j.ID,
		ArcadeSlug:     j.ArcadeSlug,
		CabID:          j.CabID,
		CabName:        j.CabName,
		CabStatusKey:   j.CabID + ":" + string(j.Status),
		ClipID:         j.ClipID,
		UserSub:        j.UserSub,
		Title:          j.Title,
		Status:         string(j.Status),
		StatusDetail:   j.StatusDetail,
		BytesUploaded:  j.BytesUploaded,
		BytesTotal:     j.BytesTotal,
		DurationSec:    j.DurationSec,
		YouTubeVideoID: j.YouTubeVideoID,
		ErrorCode:      j.ErrorCode,
		ErrorMessage:   j.ErrorMessage,
		Archived:       j.Archived,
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
		ClipID:         d.ClipID,
		UserSub:        d.UserSub,
		Title:          d.Title,
		Status:         JobStatus(d.Status),
		StatusDetail:   d.StatusDetail,
		BytesUploaded:  d.BytesUploaded,
		BytesTotal:     d.BytesTotal,
		DurationSec:    d.DurationSec,
		YouTubeVideoID: d.YouTubeVideoID,
		ErrorCode:      d.ErrorCode,
		ErrorMessage:   d.ErrorMessage,
		Archived:       d.Archived,
		CreatedAt:      d.CreatedAt.UTC(),
		UpdatedAt:      d.UpdatedAt.UTC(),
	}
	j.CanRetry = j.Status == JobStatusFailed
	return j
}

func toFSCommand(c Command) fsCommandDoc {
	var exp time.Time
	if !c.ExpiresAt.IsZero() {
		exp = c.ExpiresAt.UTC()
	}
	return fsCommandDoc{
		ID:             c.ID,
		ArcadeSlug:     c.ArcadeSlug,
		CabID:          c.CabID,
		CabStatusKey:   c.CabID + ":" + string(c.Status),
		Type:           c.Type,
		RequestedBySub: c.RequestedBySub,
		Status:         string(c.Status),
		StatusDetail:   c.StatusDetail,
		ErrorMessage:   c.ErrorMessage,
		ResultJSON:     c.ResultJSON,
		CreatedAt:      c.CreatedAt.UTC(),
		UpdatedAt:      c.UpdatedAt.UTC(),
		ExpiresAt:      exp,
	}
}

func fromFSCommand(d fsCommandDoc) Command {
	var exp time.Time
	if !d.ExpiresAt.IsZero() {
		exp = d.ExpiresAt.UTC()
	}
	return Command{
		ID:             d.ID,
		ArcadeSlug:     d.ArcadeSlug,
		CabID:          d.CabID,
		Type:           d.Type,
		RequestedBySub: d.RequestedBySub,
		Status:         CommandStatus(d.Status),
		StatusDetail:   d.StatusDetail,
		ErrorMessage:   d.ErrorMessage,
		ResultJSON:     d.ResultJSON,
		CreatedAt:      d.CreatedAt.UTC(),
		UpdatedAt:      d.UpdatedAt.UTC(),
		ExpiresAt:      exp,
	}
}
