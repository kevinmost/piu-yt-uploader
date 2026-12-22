package cloudstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenR2Validation(t *testing.T) {
	cases := []struct {
		name string
		cfg  R2Config
	}{
		{"missing bucket", R2Config{AccountID: "acct", AccessKeyID: "ak", SecretAccessKey: "sk"}},
		{"missing access key", R2Config{AccountID: "acct", Bucket: "b", SecretAccessKey: "sk"}},
		{"missing secret key", R2Config{AccountID: "acct", Bucket: "b", AccessKeyID: "ak"}},
		{"missing account and endpoint", R2Config{Bucket: "b", AccessKeyID: "ak", SecretAccessKey: "sk"}},
		{"invalid scheme", R2Config{Endpoint: "ftp://example.com", Bucket: "b", AccessKeyID: "ak", SecretAccessKey: "sk"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := OpenR2(tc.cfg); err == nil {
				t.Fatalf("OpenR2(%s) succeeded, want error", tc.name)
			}
		})
	}

	store, err := OpenR2(R2Config{
		AccountID:       "acct123",
		Bucket:          "replays",
		AccessKeyID:     "AKIA",
		SecretAccessKey: "SECRET",
	})
	if err != nil {
		t.Fatalf("OpenR2 default endpoint: %v", err)
	}
	if got, want := store.PublicHost(), "https://acct123.r2.cloudflarestorage.com"; got != want {
		t.Fatalf("PublicHost() = %q, want %q", got, want)
	}
}

func TestR2PutOpenAndNotFound(t *testing.T) {
	type storedObj struct {
		data        []byte
		contentType string
	}
	var (
		mu      sync.Mutex
		objects = map[string]storedObj{}
	)
	const (
		accessKey = "test-access-key"
		secretKey = "test-secret-key"
		bucket    = "preview-bucket"
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || !strings.HasPrefix(r.URL.EscapedPath(), "/"+bucket+"/") {
			http.Error(w, "bad path: "+r.URL.EscapedPath(), http.StatusBadRequest)
			return
		}
		if err := verifySigV4Header(r, secretKey, accessKey, "auto", "s3"); err != nil {
			http.Error(w, "sigv4 mismatch: "+err.Error(), http.StatusForbidden)
			return
		}
		key := r.URL.Path
		switch r.Method {
		case http.MethodPut:
			if got := r.Header.Get("Cache-Control"); got != "private, max-age=3600" {
				http.Error(w, "unexpected Cache-Control: "+got, http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			sum := sha256.Sum256(body)
			if got := r.Header.Get("x-amz-content-sha256"); got != hex.EncodeToString(sum[:]) {
				http.Error(w, "payload hash mismatch", http.StatusBadRequest)
				return
			}
			mu.Lock()
			objects[key] = storedObj{data: body, contentType: r.Header.Get("Content-Type")}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			obj, ok := objects[key]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", obj.contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(obj.data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store, err := OpenR2(R2Config{
		Endpoint:        srv.URL + "/",
		Bucket:          bucket,
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		HTTPClient:      srv.Client(),
	})
	if err != nil {
		t.Fatalf("OpenR2: %v", err)
	}
	defer store.Close()

	if got := store.PublicHost(); got != srv.URL {
		t.Fatalf("PublicHost() = %q, want %q", got, srv.URL)
	}

	// Test key containing spaces and special chars to verify RFC 3986 path encoding.
	key := "my arcade/cab 1/replay+01 (final).jpg"
	payload := []byte("jpeg-preview-bytes")
	ctx := context.Background()

	if err := store.Put(ctx, key, "image/jpeg", bytes.NewReader(payload)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, ct, size, err := store.Open(ctx, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read Open body: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("Open body = %q, want %q", got, payload)
	}
	if ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", ct)
	}
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}

	if _, _, _, err := store.Open(ctx, "does/not/exist.mp4"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open missing = %v, want ErrNotFound", err)
	}
}

func TestR2PresignGetAndPut(t *testing.T) {
	store, err := OpenR2(R2Config{
		Endpoint:        "https://acct123.r2.cloudflarestorage.com/",
		Bucket:          "bucket-a",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "SECRETEXAMPLE",
	})
	if err != nil {
		t.Fatalf("OpenR2: %v", err)
	}
	fixedNow := time.Date(2026, 12, 22, 18, 30, 0, 0, time.UTC)
	store.now = func() time.Time { return fixedNow }

	key := "arcade 1/cab/clip (1).mp4"
	ctx := context.Background()

	getURL, err := store.PresignGet(ctx, key, 15*time.Minute)
	if err != nil {
		t.Fatalf("PresignGet: %v", err)
	}
	putURL, err := store.PresignPut(ctx, key, "video/mp4", 10*time.Minute)
	if err != nil {
		t.Fatalf("PresignPut: %v", err)
	}

	if !strings.Contains(getURL, "/bucket-a/arcade%201/cab/clip%20%281%29.mp4?") {
		t.Fatalf("PresignGet URL missing RFC3986-encoded path: %s", getURL)
	}
	if err := verifyPresignedURL(http.MethodGet, getURL, "AKIAEXAMPLE", "SECRETEXAMPLE", "900", "20261222T183000Z"); err != nil {
		t.Fatalf("PresignGet verification failed: %v", err)
	}
	if err := verifyPresignedURL(http.MethodPut, putURL, "AKIAEXAMPLE", "SECRETEXAMPLE", "600", "20261222T183000Z"); err != nil {
		t.Fatalf("PresignPut verification failed: %v", err)
	}

	if _, err := store.PresignGet(ctx, key, 0); err == nil {
		t.Fatal("PresignGet with zero expiry succeeded, want error")
	}
	if _, err := store.PresignPut(ctx, key, "video/mp4", 8*24*time.Hour); err == nil {
		t.Fatal("PresignPut with >7d expiry succeeded, want error")
	}
}

func verifySigV4Header(r *http.Request, secretKey, accessKey, region, service string) error {
	auth := r.Header.Get("Authorization")
	prefix := "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, prefix) {
		return errors.New("missing AWS4-HMAC-SHA256 prefix")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, prefix), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return errors.New("malformed auth field")
		}
		fields[k] = v
	}
	amzDate := r.Header.Get("x-amz-date")
	if len(amzDate) < 8 {
		return errors.New("missing x-amz-date")
	}
	dateStamp := amzDate[:8]
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	wantCred := accessKey + "/" + scope
	if fields["Credential"] != wantCred {
		return errors.New("credential mismatch: " + fields["Credential"])
	}
	signedList := strings.Split(fields["SignedHeaders"], ";")
	var hdrBuf strings.Builder
	for _, h := range signedList {
		val := r.Header.Get(h)
		if h == "host" {
			val = r.Host
		}
		hdrBuf.WriteString(h + ":" + normalizeHeaderValue(val) + "\n")
	}
	canonURI := awsURIEscape(r.URL.Path, false)
	payloadHash := r.Header.Get("x-amz-content-sha256")
	canonReq := strings.Join([]string{
		r.Method,
		canonURI,
		"",
		hdrBuf.String(),
		fields["SignedHeaders"],
		payloadHash,
	}, "\n")
	sum := sha256.Sum256([]byte(canonReq))
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(sum[:])}, "\n")
	wantSig := testSigV4(secretKey, dateStamp, region, service, sts)
	if !hmac.Equal([]byte(fields["Signature"]), []byte(wantSig)) {
		return errors.New("signature mismatch: got " + fields["Signature"] + " want " + wantSig)
	}
	return nil
}

func verifyPresignedURL(method, rawURL, accessKey, secretKey, wantExpires, wantDate string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	q := u.Query()
	if got := q.Get("X-Amz-Algorithm"); got != "AWS4-HMAC-SHA256" {
		return errors.New("unexpected algorithm: " + got)
	}
	dateStamp := wantDate[:8]
	scope := dateStamp + "/auto/s3/aws4_request"
	if got := q.Get("X-Amz-Credential"); got != accessKey+"/"+scope {
		return errors.New("unexpected credential: " + got)
	}
	if got := q.Get("X-Amz-Date"); got != wantDate {
		return errors.New("unexpected date: " + got)
	}
	if got := q.Get("X-Amz-Expires"); got != wantExpires {
		return errors.New("unexpected expires: " + got)
	}
	if got := q.Get("X-Amz-SignedHeaders"); got != "host" {
		return errors.New("unexpected signed headers: " + got)
	}
	sig := q.Get("X-Amz-Signature")
	if len(sig) != 64 {
		return errors.New("invalid signature length")
	}

	keys := make([]string, 0, len(q))
	for k := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = awsURIEscape(k, true) + "=" + awsURIEscape(q.Get(k), true)
	}
	canonQuery := strings.Join(parts, "&")
	canonURI := awsURIEscape(u.Path, false)
	canonReq := strings.Join([]string{
		method,
		canonURI,
		canonQuery,
		"host:" + u.Host + "\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	sum := sha256.Sum256([]byte(canonReq))
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", wantDate, scope, hex.EncodeToString(sum[:])}, "\n")
	wantSig := testSigV4(secretKey, dateStamp, "auto", "s3", sts)
	if sig != wantSig {
		return errors.New("signature mismatch: got " + sig + " want " + wantSig)
	}
	return nil
}

func testSigV4(secret, dateStamp, region, service, stringToSign string) string {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	return hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
}
