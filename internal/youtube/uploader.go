package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultUploadInitURL = "https://www.googleapis.com/upload/youtube/v3/videos?uploadType=resumable&part=snippet,status,paidProductPlacementDetails"
	defaultChunkSize     = 16 * 1024 * 1024 // 16 MiB (must be a multiple of 256 KiB)
	maxChunkRetries      = 5
)

// APIError wraps a structured YouTube Data API v3 error response with a player-friendly message.
type APIError struct {
	HTTPStatus  int
	Reason      string
	Message     string
	FriendlyMsg string
}

func (e *APIError) Error() string {
	if e.FriendlyMsg != "" {
		return e.FriendlyMsg
	}
	return fmt.Sprintf("YouTube API error (%d %s): %s", e.HTTPStatus, e.Reason, e.Message)
}

// UploadRequest defines the parameters for a YouTube video upload.
type UploadRequest struct {
	AccessToken string
	FilePath    string
	Title       string
	Description string
	CategoryID  string // Defaults to "20" (Gaming).
	Privacy     string // Defaults to "unlisted".
	OnProgress  func(uploaded, total int64)
}

// Uploader streams local video files to YouTube via the Resumable Upload Protocol.
type Uploader struct {
	HTTPClient    *http.Client
	UploadInitURL string
	ChunkSize     int64
}

// NewUploader returns an Uploader configured for YouTube Data API v3.
func NewUploader() *Uploader {
	return &Uploader{
		HTTPClient:    &http.Client{Timeout: 10 * time.Minute},
		UploadInitURL: defaultUploadInitURL,
		ChunkSize:     defaultChunkSize,
	}
}

// Upload uploads req.FilePath to YouTube and returns the created video ID.
func (u *Uploader) Upload(ctx context.Context, req UploadRequest) (string, error) {
	f, err := os.Open(req.FilePath)
	if err != nil {
		return "", fmt.Errorf("open video file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat video file: %w", err)
	}
	totalSize := info.Size()
	if totalSize <= 0 {
		return "", errors.New("video file is empty")
	}

	contentType := detectContentType(req.FilePath)
	sessionURL, err := u.initiateSession(ctx, req, totalSize, contentType)
	if err != nil {
		return "", err
	}

	chunkSize := u.ChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	buf := make([]byte, chunkSize)

	var offset int64
	if req.OnProgress != nil {
		req.OnProgress(0, totalSize)
	}

	for offset < totalSize {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		remaining := totalSize - offset
		toRead := chunkSize
		if remaining < toRead {
			toRead = remaining
		}

		n, readErr := readFullAt(f, buf[:toRead], offset)
		if readErr != nil {
			return "", fmt.Errorf("read video chunk at %d: %w", offset, readErr)
		}

		videoID, nextOffset, err := u.uploadChunkWithRetry(ctx, sessionURL, req.AccessToken, contentType, buf[:n], offset, totalSize)
		if err != nil {
			return "", err
		}
		offset = nextOffset
		if req.OnProgress != nil {
			req.OnProgress(offset, totalSize)
		}
		if videoID != "" {
			return videoID, nil
		}
	}

	return "", errors.New("upload reached end of file without receiving a video ID from YouTube")
}

func (u *Uploader) initiateSession(ctx context.Context, req UploadRequest, totalSize int64, contentType string) (string, error) {
	categoryID := req.CategoryID
	if categoryID == "" {
		categoryID = "20" // Gaming
	}
	privacy := req.Privacy
	if privacy == "" {
		privacy = "unlisted"
	}

	meta := map[string]any{
		"snippet": map[string]any{
			"title":       req.Title,
			"description": req.Description,
			"categoryId":  categoryID,
		},
		"status": map[string]any{
			"privacyStatus":           privacy,
			"selfDeclaredMadeForKids": false,
		},
		"paidProductPlacementDetails": map[string]any{
			"hasPaidProductPlacement": false,
		},
	}

	payload, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u.UploadInitURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+req.AccessToken)
	httpReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	httpReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(totalSize, 10))
	httpReq.Header.Set("X-Upload-Content-Type", contentType)

	resp, err := u.HTTPClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("initiate YouTube resumable upload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return "", parseYouTubeError(resp.StatusCode, body)
	}

	location := resp.Header.Get("Location")
	if location == "" {
		return "", errors.New("YouTube did not return an upload session Location header")
	}
	return location, nil
}

func (u *Uploader) uploadChunkWithRetry(
	ctx context.Context,
	sessionURL, accessToken, contentType string,
	chunk []byte,
	offset, totalSize int64,
) (videoID string, nextOffset int64, err error) {
	end := offset + int64(len(chunk)) - 1
	backoff := 2 * time.Second

	for attempt := 0; attempt < maxChunkRetries; attempt++ {
		if ctx.Err() != nil {
			return "", offset, ctx.Err()
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, bytes.NewReader(chunk))
		if reqErr != nil {
			return "", offset, reqErr
		}
		req.ContentLength = int64(len(chunk))
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end, totalSize))

		resp, doErr := u.HTTPClient.Do(req)
		if doErr != nil {
			if attempt == maxChunkRetries-1 {
				return "", offset, fmt.Errorf("upload chunk failed after retries: %w", doErr)
			}
			// Probe how much YouTube actually received before retrying.
			if resumed, ok := u.queryResumeOffset(ctx, sessionURL, accessToken, totalSize); ok && resumed > offset {
				return "", resumed, nil
			}
			if err := sleepCtx(ctx, backoff); err != nil {
				return "", offset, err
			}
			backoff *= 2
			continue
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()

		switch resp.StatusCode {
		case http.StatusOK, http.StatusCreated:
			var out struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(body, &out); err != nil || out.ID == "" {
				return "", totalSize, fmt.Errorf("decode YouTube upload completion response: %s", strings.TrimSpace(string(body)))
			}
			return out.ID, totalSize, nil

		case http.StatusPermanentRedirect: // 308 Resume Incomplete
			if next, ok := parseRangeNextOffset(resp.Header.Get("Range")); ok {
				return "", next, nil
			}
			return "", end + 1, nil

		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			if attempt == maxChunkRetries-1 {
				return "", offset, parseYouTubeError(resp.StatusCode, body)
			}
			if resumed, ok := u.queryResumeOffset(ctx, sessionURL, accessToken, totalSize); ok && resumed > offset {
				return "", resumed, nil
			}
			if err := sleepCtx(ctx, backoff); err != nil {
				return "", offset, err
			}
			backoff *= 2
			continue

		default:
			return "", offset, parseYouTubeError(resp.StatusCode, body)
		}
	}

	return "", offset, errors.New("upload chunk exhausted retries")
}

func (u *Uploader) queryResumeOffset(ctx context.Context, sessionURL, accessToken string, totalSize int64) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, nil)
	if err != nil {
		return 0, false
	}
	req.ContentLength = 0
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))

	resp, err := u.HTTPClient.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPermanentRedirect {
		return parseRangeNextOffset(resp.Header.Get("Range"))
	}
	return 0, false
}

// parseRangeNextOffset parses "bytes=0-16777215" and returns 16777216.
func parseRangeNextOffset(hdr string) (int64, bool) {
	if hdr == "" {
		return 0, false
	}
	_, rest, ok := strings.Cut(hdr, "bytes=")
	if !ok {
		return 0, false
	}
	_, endStr, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, false
	}
	end, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || end < 0 {
		return 0, false
	}
	return end + 1, true
}

func parseYouTubeError(statusCode int, body []byte) *APIError {
	apiErr := &APIError{
		HTTPStatus: statusCode,
		Message:    strings.TrimSpace(string(body)),
	}

	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		apiErr.Message = parsed.Error.Message
		if len(parsed.Error.Errors) > 0 {
			apiErr.Reason = parsed.Error.Errors[0].Reason
		}
	}

	switch apiErr.Reason {
	case "videoTooLong":
		apiErr.FriendlyMsg = "YouTube rejected this video because it exceeds 15 minutes and your channel isn't phone-verified yet (verify at youtube.com/verify or enable ffmpeg trimming)."
	case "quotaExceeded":
		apiErr.FriendlyMsg = "This cab's shared daily YouTube API upload quota (100/day) is full until midnight Pacific Time."
	case "uploadLimitExceeded":
		apiErr.FriendlyMsg = "Your personal YouTube channel hit its daily upload limit. Try again later."
	case "youtubeSignupRequired":
		apiErr.FriendlyMsg = "This Google account doesn't have a YouTube channel yet. Open youtube.com once to create a channel, then tap Retry."
	case "forbidden", "insufficientPermissions":
		apiErr.FriendlyMsg = "Missing YouTube upload permission. Sign out and sign back in to grant YouTube upload access."
	case "authError":
		apiErr.FriendlyMsg = "Your Google sign-in expired. Sign in again and tap Retry."
	default:
		if statusCode == http.StatusUnauthorized {
			apiErr.Reason = "authError"
			apiErr.FriendlyMsg = "Your Google sign-in expired. Sign in again and tap Retry."
		} else {
			apiErr.FriendlyMsg = fmt.Sprintf("YouTube upload failed (%d): %s", statusCode, apiErr.Message)
		}
	}
	return apiErr
}

func detectContentType(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".mkv":
		return "video/x-matroska"
	case ".mp4":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".flv":
		return "video/x-flv"
	case ".ts":
		return "video/mp2t"
	case ".webm":
		return "video/webm"
	}
	if mt := mime.TypeByExtension(ext); strings.HasPrefix(mt, "video/") {
		return mt
	}
	return "application/octet-stream"
}

func readFullAt(f *os.File, buf []byte, offset int64) (int, error) {
	var total int
	for total < len(buf) {
		n, err := f.ReadAt(buf[total:], offset+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total > 0 {
				return total, nil
			}
			return total, err
		}
	}
	return total, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
