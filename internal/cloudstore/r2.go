package cloudstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	r2Region          = "auto"
	r2Service         = "s3"
	r2Algorithm       = "AWS4-HMAC-SHA256"
	r2UnsignedPayload = "UNSIGNED-PAYLOAD"
	r2MaxPresignDur   = 7 * 24 * time.Hour
	r2CacheControl    = "private, max-age=3600"
	emptyPayloadHash  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

var _ MultipartBlobStore = (*R2BlobStore)(nil)

// R2Config configures a Cloudflare R2 S3-compatible object store using AWS Signature V4.
type R2Config struct {
	AccountID       string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	Endpoint        string
	HTTPClient      *http.Client
}

// R2BlobStore implements PresigningBlobStore against Cloudflare R2 using pure Go stdlib SigV4.
type R2BlobStore struct {
	endpoint        string
	scheme          string
	host            string
	basePath        string
	bucket          string
	accessKeyID     string
	secretAccessKey string
	httpClient      *http.Client
	now             func() time.Time
}

// OpenR2 validates cfg and returns a configured R2BlobStore.
func OpenR2(cfg R2Config) (*R2BlobStore, error) {
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, errors.New("R2 bucket is required")
	}
	accessKey := strings.TrimSpace(cfg.AccessKeyID)
	if accessKey == "" {
		return nil, errors.New("R2 access key ID is required")
	}
	secretKey := strings.TrimSpace(cfg.SecretAccessKey)
	if secretKey == "" {
		return nil, errors.New("R2 secret access key is required")
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		accountID := strings.TrimSpace(cfg.AccountID)
		if accountID == "" {
			return nil, errors.New("R2 account ID or endpoint is required")
		}
		endpoint = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse R2 endpoint: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid R2 endpoint scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("R2 endpoint host is required")
	}
	cl := cfg.HTTPClient
	if cl == nil {
		cl = &http.Client{Timeout: 60 * time.Second}
	}
	return &R2BlobStore{
		endpoint:        u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"),
		scheme:          u.Scheme,
		host:            u.Host,
		basePath:        strings.TrimRight(u.Path, "/"),
		bucket:          bucket,
		accessKeyID:     accessKey,
		secretAccessKey: secretKey,
		httpClient:      cl,
		now:             time.Now,
	}, nil
}

// PublicHost returns the scheme://host of the configured R2 endpoint.
func (r *R2BlobStore) PublicHost() string {
	return r.scheme + "://" + r.host
}

// Close satisfies BlobStore; R2BlobStore holds no persistent resources to release.
func (r *R2BlobStore) Close() error { return nil }

// Put buffers r to compute its SHA-256 digest and uploads the object via a SigV4-signed PUT.
func (r *R2BlobStore) Put(ctx context.Context, key, contentType string, body io.Reader) error {
	clean := cleanBlobKey(key)
	if clean == "" {
		return errors.New("blob key is required")
	}
	payload, err := io.ReadAll(body)
	if err != nil {
		return fmt.Errorf("read blob %q payload: %w", clean, err)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])

	canonURI := r.canonicalURI(clean)
	targetURL := r.scheme + "://" + r.host + canonURI
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(payload))
	req.Host = r.host
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Cache-Control", r2CacheControl)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, "", payloadHash, ts, []string{
		"cache-control",
		"content-type",
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("R2 PUT %q: %w", clean, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("R2 PUT %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// Open fetches an object via a SigV4-signed GET, returning ErrNotFound on HTTP 404.
func (r *R2BlobStore) Open(ctx context.Context, key string) (io.ReadCloser, string, int64, error) {
	clean := cleanBlobKey(key)
	if clean == "" {
		return nil, "", 0, ErrNotFound
	}
	canonURI := r.canonicalURI(clean)
	targetURL := r.scheme + "://" + r.host + canonURI
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Host = r.host
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, "", emptyPayloadHash, ts, []string{
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, "", 0, fmt.Errorf("R2 GET %q: %w", clean, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, "", 0, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, "", 0, fmt.Errorf("R2 GET %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp.Body, resp.Header.Get("Content-Type"), resp.ContentLength, nil
}

// OpenRange fetches an inclusive byte range [start, end] via a SigV4-signed GET with a Range header.
func (r *R2BlobStore) OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, string, int64, error) {
	if start < 0 || end < start {
		return nil, "", 0, ErrNotFound
	}
	clean := cleanBlobKey(key)
	if clean == "" {
		return nil, "", 0, ErrNotFound
	}
	canonURI := r.canonicalURI(clean)
	targetURL := r.scheme + "://" + r.host + canonURI
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", 0, err
	}
	req.Host = r.host
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, "", emptyPayloadHash, ts, []string{
		"host",
		"range",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, "", 0, fmt.Errorf("R2 GET range %q: %w", clean, err)
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = resp.Body.Close()
		return nil, "", 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, "", 0, fmt.Errorf("R2 GET range %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return resp.Body, resp.Header.Get("Content-Type"), resp.ContentLength, nil
}

// Delete removes an object via a SigV4-signed DELETE, returning ErrNotFound on HTTP 404.
func (r *R2BlobStore) Delete(ctx context.Context, key string) error {
	clean := cleanBlobKey(key)
	if clean == "" {
		return ErrNotFound
	}
	canonURI := r.canonicalURI(clean)
	targetURL := r.scheme + "://" + r.host + canonURI
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return err
	}
	req.Host = r.host
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, "", emptyPayloadHash, ts, []string{
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("R2 DELETE %q: %w", clean, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("R2 DELETE %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// PresignGet returns a SigV4 query-string presigned GET URL using UNSIGNED-PAYLOAD.
func (r *R2BlobStore) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return r.presignWithParams(http.MethodGet, key, nil, expiry)
}

// PresignGetWithDisposition returns a SigV4 presigned GET URL overriding Content-Disposition when non-empty.
func (r *R2BlobStore) PresignGetWithDisposition(ctx context.Context, key, contentDisposition string, expiry time.Duration) (string, error) {
	var extra [][2]string
	if strings.TrimSpace(contentDisposition) != "" {
		extra = append(extra, [2]string{"response-content-disposition", contentDisposition})
	}
	return r.presignWithParams(http.MethodGet, key, extra, expiry)
}

// PresignPut returns a SigV4 query-string presigned PUT URL using UNSIGNED-PAYLOAD.
// Only the host header is signed so uploaders never fail signature verification on minor Content-Type differences.
func (r *R2BlobStore) PresignPut(ctx context.Context, key, contentType string, expiry time.Duration) (string, error) {
	return r.presignWithParams(http.MethodPut, key, nil, expiry)
}

// CreateMultipartUpload initiates an S3/R2 multipart upload and returns its upload ID.
func (r *R2BlobStore) CreateMultipartUpload(ctx context.Context, key, contentType string) (string, error) {
	clean := cleanBlobKey(key)
	if clean == "" {
		return "", errors.New("blob key is required")
	}
	if strings.TrimSpace(contentType) == "" {
		contentType = "application/octet-stream"
	}
	canonURI := r.canonicalURI(clean)
	canonQuery := canonicalQueryString([][2]string{{"uploads", ""}})
	targetURL := r.scheme + "://" + r.host + canonURI + "?" + canonQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, nil)
	if err != nil {
		return "", err
	}
	req.Host = r.host
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, canonQuery, emptyPayloadHash, ts, []string{
		"content-type",
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("R2 CreateMultipartUpload %q: %w", clean, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("R2 CreateMultipartUpload %q read body: %w", clean, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("R2 CreateMultipartUpload %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("R2 CreateMultipartUpload %q decode XML: %w", clean, err)
	}
	if strings.TrimSpace(out.UploadID) == "" {
		return "", fmt.Errorf("R2 CreateMultipartUpload %q missing UploadId", clean)
	}
	return out.UploadID, nil
}

// PresignUploadPart returns a SigV4 presigned PUT URL for one multipart upload part (1-based).
func (r *R2BlobStore) PresignUploadPart(ctx context.Context, key, uploadID string, partNumber int, expiry time.Duration) (string, error) {
	uploadID = strings.TrimSpace(uploadID)
	if uploadID == "" {
		return "", errors.New("upload ID is required")
	}
	if partNumber < 1 || partNumber > 10000 {
		return "", fmt.Errorf("part number %d out of range [1, 10000]", partNumber)
	}
	extra := [][2]string{
		{"partNumber", strconv.Itoa(partNumber)},
		{"uploadId", uploadID},
	}
	return r.presignWithParams(http.MethodPut, key, extra, expiry)
}

// CompleteMultipartUpload finalizes an S3/R2 multipart upload from its uploaded part ETags.
func (r *R2BlobStore) CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []CompletedPart) error {
	clean := cleanBlobKey(key)
	if clean == "" {
		return errors.New("blob key is required")
	}
	uploadID = strings.TrimSpace(uploadID)
	if uploadID == "" {
		return errors.New("upload ID is required")
	}
	if len(parts) == 0 {
		return errors.New("at least one completed part is required")
	}

	sortedParts := make([]CompletedPart, len(parts))
	copy(sortedParts, parts)
	sort.Slice(sortedParts, func(i, j int) bool {
		return sortedParts[i].PartNumber < sortedParts[j].PartNumber
	})

	type xmlPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type xmlComplete struct {
		XMLName xml.Name  `xml:"CompleteMultipartUpload"`
		Parts   []xmlPart `xml:"Part"`
	}
	reqXML := xmlComplete{Parts: make([]xmlPart, len(sortedParts))}
	for i, p := range sortedParts {
		if p.PartNumber < 1 || p.PartNumber > 10000 {
			return fmt.Errorf("part number %d out of range [1, 10000]", p.PartNumber)
		}
		etag := strings.TrimSpace(p.ETag)
		if etag == "" {
			return fmt.Errorf("part %d missing ETag", p.PartNumber)
		}
		reqXML.Parts[i] = xmlPart{PartNumber: p.PartNumber, ETag: etag}
	}
	payload, err := xml.Marshal(reqXML)
	if err != nil {
		return fmt.Errorf("marshal CompleteMultipartUpload XML: %w", err)
	}
	sum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(sum[:])

	canonURI := r.canonicalURI(clean)
	canonQuery := canonicalQueryString([][2]string{{"uploadId", uploadID}})
	targetURL := r.scheme + "://" + r.host + canonURI + "?" + canonQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(payload))
	req.Host = r.host
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("x-amz-content-sha256", payloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, canonQuery, payloadHash, ts, []string{
		"content-type",
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("R2 CompleteMultipartUpload %q: %w", clean, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("R2 CompleteMultipartUpload %q read body: %w", clean, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("R2 CompleteMultipartUpload %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if bytes.Contains(body, []byte("<Error>")) {
		var xmlErr struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		if err := xml.Unmarshal(body, &xmlErr); err == nil && (xmlErr.Code != "" || xmlErr.Message != "") {
			return fmt.Errorf("R2 CompleteMultipartUpload %q error (%s): %s", clean, xmlErr.Code, xmlErr.Message)
		}
		return fmt.Errorf("R2 CompleteMultipartUpload %q returned error body: %s", clean, strings.TrimSpace(string(body)))
	}
	return nil
}

// AbortMultipartUpload cancels an in-progress S3/R2 multipart upload (treating 404 as already gone).
func (r *R2BlobStore) AbortMultipartUpload(ctx context.Context, key, uploadID string) error {
	clean := cleanBlobKey(key)
	if clean == "" {
		return errors.New("blob key is required")
	}
	uploadID = strings.TrimSpace(uploadID)
	if uploadID == "" {
		return errors.New("upload ID is required")
	}
	canonURI := r.canonicalURI(clean)
	canonQuery := canonicalQueryString([][2]string{{"uploadId", uploadID}})
	targetURL := r.scheme + "://" + r.host + canonURI + "?" + canonQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil)
	if err != nil {
		return err
	}
	req.Host = r.host
	req.Header.Set("x-amz-content-sha256", emptyPayloadHash)

	ts := r.now().UTC()
	r.signRequest(req, canonURI, canonQuery, emptyPayloadHash, ts, []string{
		"host",
		"x-amz-content-sha256",
		"x-amz-date",
	})

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("R2 AbortMultipartUpload %q: %w", clean, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("R2 AbortMultipartUpload %q HTTP %d: %s", clean, resp.StatusCode, strings.TrimSpace(string(snippet)))
}

func (r *R2BlobStore) presignWithParams(method, key string, extraParams [][2]string, expiry time.Duration) (string, error) {
	clean := cleanBlobKey(key)
	if clean == "" {
		return "", errors.New("blob key is required")
	}
	if expiry <= 0 {
		return "", errors.New("presign expiry must be positive")
	}
	if expiry > r2MaxPresignDur {
		return "", fmt.Errorf("presign expiry %s exceeds maximum %s", expiry, r2MaxPresignDur)
	}
	expiresSec := int64(expiry / time.Second)
	if expiresSec == 0 {
		expiresSec = 1
	}

	ts := r.now().UTC()
	dateStamp := ts.Format("20060102")
	amzDate := ts.Format("20060102T150405Z")
	scope := credentialScope(dateStamp)
	canonURI := r.canonicalURI(clean)

	params := make([][2]string, 0, 5+len(extraParams))
	params = append(params,
		[2]string{"X-Amz-Algorithm", r2Algorithm},
		[2]string{"X-Amz-Credential", r.accessKeyID + "/" + scope},
		[2]string{"X-Amz-Date", amzDate},
		[2]string{"X-Amz-Expires", fmt.Sprintf("%d", expiresSec)},
		[2]string{"X-Amz-SignedHeaders", "host"},
	)
	params = append(params, extraParams...)
	canonQuery := canonicalQueryString(params)
	canonHeaders := "host:" + r.host + "\n"
	canonReq := strings.Join([]string{
		method,
		canonURI,
		canonQuery,
		canonHeaders,
		"host",
		r2UnsignedPayload,
	}, "\n")

	sig := r.computeSignature(dateStamp, amzDate, scope, canonReq)
	return r.scheme + "://" + r.host + canonURI + "?" + canonQuery + "&X-Amz-Signature=" + sig, nil
}

func (r *R2BlobStore) canonicalURI(cleanKey string) string {
	rawPath := r.basePath + "/" + r.bucket + "/" + cleanKey
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	return awsURIEscape(rawPath, false)
}

func (r *R2BlobStore) signRequest(req *http.Request, canonURI, canonQuery, payloadHash string, ts time.Time, headerNames []string) {
	dateStamp := ts.Format("20060102")
	amzDate := ts.Format("20060102T150405Z")
	scope := credentialScope(dateStamp)

	req.Header.Set("x-amz-date", amzDate)

	sorted := make([]string, len(headerNames))
	copy(sorted, headerNames)
	sort.Strings(sorted)

	var hdrBuf strings.Builder
	for _, name := range sorted {
		var val string
		if name == "host" {
			val = r.host
		} else {
			val = normalizeHeaderValue(req.Header.Get(name))
		}
		hdrBuf.WriteString(name)
		hdrBuf.WriteByte(':')
		hdrBuf.WriteString(val)
		hdrBuf.WriteByte('\n')
	}
	signedHeaders := strings.Join(sorted, ";")

	canonReq := strings.Join([]string{
		req.Method,
		canonURI,
		canonQuery,
		hdrBuf.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	sig := r.computeSignature(dateStamp, amzDate, scope, canonReq)
	auth := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		r2Algorithm, r.accessKeyID, scope, signedHeaders, sig)
	req.Header.Set("Authorization", auth)
}

func (r *R2BlobStore) computeSignature(dateStamp, amzDate, scope, canonReq string) string {
	sum := sha256.Sum256([]byte(canonReq))
	stringToSign := strings.Join([]string{
		r2Algorithm,
		amzDate,
		scope,
		hex.EncodeToString(sum[:]),
	}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+r.secretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, r2Region)
	kService := hmacSHA256(kRegion, r2Service)
	kSigning := hmacSHA256(kService, "aws4_request")
	return hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
}

func credentialScope(dateStamp string) string {
	return dateStamp + "/" + r2Region + "/" + r2Service + "/aws4_request"
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func canonicalQueryString(params [][2]string) string {
	encoded := make([][2]string, len(params))
	for i, kv := range params {
		encoded[i] = [2]string{awsURIEscape(kv[0], true), awsURIEscape(kv[1], true)}
	}
	sort.Slice(encoded, func(i, j int) bool {
		if encoded[i][0] != encoded[j][0] {
			return encoded[i][0] < encoded[j][0]
		}
		return encoded[i][1] < encoded[j][1]
	})
	parts := make([]string, len(encoded))
	for i, kv := range encoded {
		parts[i] = kv[0] + "=" + kv[1]
	}
	return strings.Join(parts, "&")
}

func normalizeHeaderValue(v string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
}

// awsURIEscape percent-encodes s according to RFC 3986 rules required by AWS Signature V4.
func awsURIEscape(s string, encodeSlash bool) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&0x0F])
		}
	}
	return b.String()
}
