// Command demohub runs a self-contained local Stream Cab server seeded with
// realistic rhythm-game DVR chunks (packed 720p previews + audio waveforms),
// a sample 720p MP4 clip, mock Google OAuth, and simulated daemon workers so
// Playwright can record repeatable README demo videos against the real UI.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/kevinmost/stream-cab/internal/auth"
	"github.com/kevinmost/stream-cab/internal/cloudserver"
	"github.com/kevinmost/stream-cab/internal/cloudstore"
	"github.com/kevinmost/stream-cab/internal/crypto"
	"github.com/kevinmost/stream-cab/internal/media"
)

type songTheme struct {
	name      string
	bg        color.RGBA
	accent    color.RGBA
	accent2   color.RGBA
	energy    float64
}

var songThemes = []songTheme{
	{name: "BEETHOVEN VIRUS S18", bg: color.RGBA{12, 16, 36, 255}, accent: color.RGBA{99, 102, 241, 255}, accent2: color.RGBA{56, 189, 248, 255}, energy: 0.92},
	{name: "GARGOLYE D20", bg: color.RGBA{30, 12, 34, 255}, accent: color.RGBA{236, 72, 153, 255}, accent2: color.RGBA{168, 85, 247, 255}, energy: 0.88},
	{name: "CANON-D S17", bg: color.RGBA{10, 28, 30, 255}, accent: color.RGBA{16, 185, 129, 255}, accent2: color.RGBA{45, 212, 191, 255}, energy: 0.84},
	{name: "WINTER S16", bg: color.RGBA{34, 20, 10, 255}, accent: color.RGBA{245, 158, 11, 255}, accent2: color.RGBA{251, 113, 133, 255}, energy: 0.95},
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "listen address")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tmpDir, err := os.MkdirTemp("", "stream-cab-demohub-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)

	var (
		userMu      sync.Mutex
		currentUser = "owner"
	)

	mockGoogle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/demo/set-user":
			u := r.URL.Query().Get("user")
			if u == "" {
				u = "owner"
			}
			userMu.Lock()
			currentUser = u
			userMu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(u))
		case "/auth":
			q := r.URL.Query()
			redirectURI := q.Get("redirect_uri")
			state := q.Get("state")
			userMu.Lock()
			code := currentUser
			userMu.Unlock()
			http.Redirect(w, r, fmt.Sprintf("%s?code=%s&state=%s", redirectURI, code, state), http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			code := r.FormValue("code")
			if code == "" {
				code = "owner"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + code,
				"refresh_token": "ref-" + code,
				"expires_in":    3600,
			})
		case "/userinfo":
			users := map[string]map[string]any{
				"Bearer tok-owner":     {"sub": "sub-owner-demo"},
				"Bearer tok-newplayer": {"sub": "sub-newplayer-demo"},
			}
			u, ok := users[r.Header.Get("Authorization")]
			if !ok {
				http.Error(w, "unknown token", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(u)
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockGoogle.Close()

	key, err := crypto.LoadOrCreateKey("", filepath.Join(tmpDir, "secret.key"))
	if err != nil {
		panic(err)
	}
	box, err := crypto.NewBox(key)
	if err != nil {
		panic(err)
	}
	st, err := cloudstore.OpenSQLite(filepath.Join(tmpDir, "demo.db"), box)
	if err != nil {
		panic(err)
	}
	defer st.Close()

	blobs, err := cloudstore.OpenDiskBlobStore(filepath.Join(tmpDir, "blobs"))
	if err != nil {
		panic(err)
	}
	defer blobs.Close()

	sampleMP4, err := buildSampleMP4(ctx, tmpDir)
	if err != nil {
		panic(err)
	}

	if err := seedDemoData(ctx, st, blobs, sampleMP4); err != nil {
		panic(err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		panic(err)
	}
	publicURL := "http://" + ln.Addr().String()

	googleClient := &auth.GoogleClient{
		ClientID:     "demo-client-id",
		ClientSecret: "demo-client-secret",
		RedirectURL:  publicURL + "/auth/google/callback",
		HTTPClient:   mockGoogle.Client(),
		AuthURL:      mockGoogle.URL + "/auth",
		TokenURL:     mockGoogle.URL + "/token",
		UserInfoURL:  mockGoogle.URL + "/userinfo",
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	srv := cloudserver.New(st, blobs, googleClient, cloudserver.Config{
		PublicBaseURL: publicURL,
		SessionTTL:    24 * time.Hour,
		Logger:        logger,
		ServerVersion: "v0.6.8",
		ReleaseRepo:   "kevinmost/stream-cab",
		ContactEmail:  "admin@example.com",
	})

	// Expose /demo/set-user on the same host via a lightweight wrapper mux.
	rootMux := http.NewServeMux()
	rootMux.HandleFunc("/demo/set-user", func(w http.ResponseWriter, r *http.Request) {
		u := r.URL.Query().Get("user")
		if u == "" {
			u = "owner"
		}
		userMu.Lock()
		currentUser = u
		userMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(u))
	})
	rootMux.Handle("/", srv)

	go runSimulatedDaemon(ctx, st, blobs, sampleMP4)

	httpSrv := &http.Server{Handler: rootMux}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	fmt.Printf("READY %s\n", publicURL)
	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		panic(err)
	}
}

func seedDemoData(ctx context.Context, st *cloudstore.SQLiteStore, blobs *cloudstore.DiskBlobStore, sampleMP4 []byte) error {
	now := time.Now().UTC().Truncate(time.Second)

	if err := st.AddSuperAdmin(ctx, "sub-owner-demo"); err != nil {
		return err
	}
	if err := st.UpsertUser(ctx, cloudstore.User{
		GoogleSub: "sub-owner-demo",
	}); err != nil {
		return err
	}
	if err := st.CreateArcade(ctx, cloudstore.Arcade{
		Slug:        "neon-arcade",
		Name:        "Neon Arcade",
		Timezone:    "America/New_York",
		TitlePrefix: "Neon PIU",
		OwnerSub:    "sub-owner-demo",
		CreatedAt:   now.Add(-24 * time.Hour),
		UpdatedAt:   now,
	}); err != nil {
		return err
	}
	if err := st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{
		ArcadeSlug:  "neon-arcade",
		UserSub:     "sub-owner-demo",
		DisplayName: "Kevin",
	}); err != nil {
		return err
	}
	if err := st.UpdateArcadeProfileYouTubeTokens(ctx, "neon-arcade", "sub-owner-demo", "tok-owner", "ref-owner", now.Add(2*time.Hour)); err != nil {
		return err
	}

	cab := cloudstore.Cab{
		ID:                "piu-cab-1",
		ArcadeSlug:        "neon-arcade",
		Name:              "PIU Phoenix Cab",
		DaemonTokenHash:   crypto.HashToken("demo-cab-token"),
		OBSConnected:      true,
		RecordingActive:   true,
		SplitSupported:    true,
		DVRRetentionHours: 6,
		DVRChunkCount:     4,
		DVRSpanSec:        1200,
		OBSVersion:        "31.0.2",
		DaemonVersion:     "v0.6.8",
		LastSeenAt:        now,
		CreatedAt:         now.Add(-24 * time.Hour),
		UpdatedAt:         now,
	}
	if err := st.UpsertCab(ctx, cab); err != nil {
		return err
	}
	if err := st.UpdateCabHeartbeat(ctx, cab.ID, cloudstore.CabHeartbeat{
		OBSConnected:      true,
		RecordingActive:   true,
		SplitSupported:    true,
		DVRRetentionHours: 6,
		DVRChunkCount:     4,
		DVRSpanSec:        1200,
		OBSVersion:        "31.0.2",
		DaemonVersion:     "v0.6.8",
		SeenAt:            now,
	}); err != nil {
		return err
	}

	// Seed 2 existing approved regular members so the Admin dashboard looks lived-in.
	for _, m := range []cloudstore.CabMember{
		{CabID: cab.ID, ArcadeSlug: "neon-arcade", UserSub: "sub-reg-1", DisplayName: "Mika_S20", Status: cloudstore.MemberApproved, Role: cloudstore.RoleMember},
		{CabID: cab.ID, ArcadeSlug: "neon-arcade", UserSub: "sub-reg-2", DisplayName: "RhythmKen", Status: cloudstore.MemberApproved, Role: cloudstore.RoleMember},
	} {
		_ = st.UpsertArcadeProfile(ctx, cloudstore.ArcadeProfile{ArcadeSlug: "neon-arcade", UserSub: m.UserSub, DisplayName: m.DisplayName})
		if err := st.UpsertCabMember(ctx, m); err != nil {
			return err
		}
	}

	// Generate 4 x 5-minute DVR chunks (20 minutes total) with packed 720p frames + filmstrips + waveforms.
	chunks := make([]cloudstore.DVRChunkMeta, 0, 4)
	chunkDur := 5 * time.Minute
	baseStart := now.Add(-20 * time.Minute)
	for i := 0; i < 4; i++ {
		chunkID := fmt.Sprintf("chunk-demo-%02d", i+1)
		start := baseStart.Add(time.Duration(i) * chunkDur)
		end := start.Add(chunkDur)
		theme := songThemes[i%len(songThemes)]

		packData, spriteLen, frameSizes, cols, rows, err := buildPackedPreview(theme, i, 60)
		if err != nil {
			return err
		}
		blobKey := fmt.Sprintf("neon-arcade/cabs/%s/sprites/%s.pack", cab.ID, chunkID)
		if err := blobs.Put(ctx, blobKey, "application/octet-stream", bytes.NewReader(packData)); err != nil {
			return err
		}
		chunks = append(chunks, cloudstore.DVRChunkMeta{
			ID:                 chunkID,
			Filename:           fmt.Sprintf("2026-12-23_%02d-00-00.mkv", 18+i),
			StartTime:          start,
			EndTime:            end,
			DurationSec:        300,
			SizeBytes:          420 << 20,
			SpriteBlobKey:      blobKey,
			SpriteCols:         cols,
			SpriteRows:         rows,
			SpriteTileW:        media.SpriteTileWidth,
			SpriteTileH:        media.SpriteTileHeight,
			SpriteIntervalSec:  media.SpriteIntervalSec,
			SpriteFrames:       len(frameSizes),
			SpriteByteLen:      spriteLen,
			FrameSizes:         frameSizes,
			WaveformPeaks:      buildSyntheticWaveform(300, theme.energy, i),
			WaveformIntervalMs: 500,
		})
	}
	if err := st.UpsertCabTimeline(ctx, cloudstore.CabTimeline{
		CabID:      cab.ID,
		ArcadeSlug: "neon-arcade",
		Chunks:     chunks,
		UpdatedAt:  now,
	}); err != nil {
		return err
	}

	// Seed 1 ready clip and 2 completed unlisted YouTube uploads for the upload+archive flow.
	readyClipKey := fmt.Sprintf("neon-arcade/cabs/%s/clips/clip-ready-demo.mp4", cab.ID)
	if err := blobs.Put(ctx, readyClipKey, "video/mp4", bytes.NewReader(sampleMP4)); err != nil {
		return err
	}
	if err := st.CreateClip(ctx, cloudstore.Clip{
		ID:            "clip-ready-demo",
		ArcadeSlug:    "neon-arcade",
		CabID:         cab.ID,
		CabName:       cab.Name,
		UserSub:       "sub-owner-demo",
		Title:         "Neon PIU — Gargoyle D20 (Stage Pass)",
		StartTime:     now.Add(-9 * time.Minute),
		EndTime:       now.Add(-7 * time.Minute),
		DurationSec:   124,
		SizeBytes:     int64(len(sampleMP4)),
		BytesUploaded: int64(len(sampleMP4)),
		Status:        cloudstore.ClipStatusReady,
		StatusDetail:  "Ready to preview or upload",
		VideoBlobKey:  readyClipKey,
		CreatedAt:     now.Add(-4 * time.Minute),
		UpdatedAt:     now.Add(-4 * time.Minute),
		ExpiresAt:     now.Add(23 * time.Hour),
	}); err != nil {
		return err
	}

	for _, j := range []cloudstore.Job{
		{
			ID:             "job-done-demo-1",
			ArcadeSlug:     "neon-arcade",
			CabID:          cab.ID,
			CabName:        cab.Name,
			ClipID:         "clip-old-1",
			UserSub:        "sub-owner-demo",
			Title:          "Neon PIU — Canon-D S17 (Full Combo)",
			Status:         cloudstore.JobStatusDone,
			StatusDetail:   "Uploaded as Unlisted",
			BytesUploaded:  142 << 20,
			BytesTotal:     142 << 20,
			DurationSec:    132,
			YouTubeVideoID: "dQw4w9WgXcQ",
			CreatedAt:      now.Add(-18 * time.Minute),
			UpdatedAt:      now.Add(-17 * time.Minute),
		},
		{
			ID:             "job-done-demo-2",
			ArcadeSlug:     "neon-arcade",
			CabID:          cab.ID,
			CabName:        cab.Name,
			ClipID:         "clip-old-2",
			UserSub:        "sub-owner-demo",
			Title:          "Neon PIU — Winter S16 (SS)",
			Status:         cloudstore.JobStatusDone,
			StatusDetail:   "Uploaded as Unlisted",
			BytesUploaded:  118 << 20,
			BytesTotal:     118 << 20,
			DurationSec:    114,
			YouTubeVideoID: "M7lc1UVf-VE",
			CreatedAt:      now.Add(-12 * time.Minute),
			UpdatedAt:      now.Add(-11 * time.Minute),
		},
	} {
		if err := st.CreateJob(ctx, j); err != nil {
			return err
		}
	}

	return nil
}

func runSimulatedDaemon(ctx context.Context, st *cloudstore.SQLiteStore, blobs *cloudstore.DiskBlobStore, sampleMP4 []byte) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	activeClips := map[string]bool{}
	activeJobs := map[string]bool{}
	var mu sync.Mutex

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Keep cab heartbeat fresh.
			_ = st.UpdateCabHeartbeat(ctx, "piu-cab-1", cloudstore.CabHeartbeat{
				OBSConnected:      true,
				RecordingActive:   true,
				SplitSupported:    true,
				DVRRetentionHours: 6,
				DVRChunkCount:     4,
				DVRSpanSec:        1200,
				OBSVersion:        "31.0.2",
				DaemonVersion:     "v0.6.8",
				SeenAt:            time.Now().UTC(),
			})

			clips, _ := st.ListPendingClipsByCab(ctx, "piu-cab-1", 5)
			for _, cl := range clips {
				mu.Lock()
				if activeClips[cl.ID] {
					mu.Unlock()
					continue
				}
				activeClips[cl.ID] = true
				mu.Unlock()

				go func(c cloudstore.Clip) {
					key := fmt.Sprintf("neon-arcade/cabs/%s/clips/%s.mp4", c.CabID, c.ID)
					_ = blobs.Put(ctx, key, "video/mp4", bytes.NewReader(sampleMP4))
					total := int64(len(sampleMP4))

					c.Status = cloudstore.ClipStatusExtracting
					c.StatusDetail = "Trimming lossless MP4 on cab PC…"
					_ = st.UpdateClip(ctx, c)
					time.Sleep(650 * time.Millisecond)

					c.Status = cloudstore.ClipStatusUploading
					c.SizeBytes = total
					c.BytesUploaded = total * 45 / 100
					c.StatusDetail = "Uploading private clip to R2…"
					_ = st.UpdateClip(ctx, c)
					time.Sleep(650 * time.Millisecond)

					c.Status = cloudstore.ClipStatusReady
					c.BytesUploaded = total
					c.VideoBlobKey = key
					c.StatusDetail = "Ready to preview or upload"
					_ = st.UpdateClip(ctx, c)
				}(cl)
			}

			jobs, _ := st.ListPendingJobsByCab(ctx, "piu-cab-1", 5)
			for _, jb := range jobs {
				mu.Lock()
				if activeJobs[jb.ID] {
					mu.Unlock()
					continue
				}
				activeJobs[jb.ID] = true
				mu.Unlock()

				go func(j cloudstore.Job) {
					total := int64(164 << 20)
					for _, step := range []struct {
						pct    int64
						detail string
					}{
						{24, "Uploading directly from cab PC to YouTube…"},
						{62, "Uploading directly from cab PC to YouTube…"},
						{91, "Finalizing unlisted video on YouTube…"},
					} {
						j.Status = cloudstore.JobStatusUploading
						j.BytesTotal = total
						j.BytesUploaded = total * step.pct / 100
						j.StatusDetail = step.detail
						_ = st.UpdateJob(ctx, j)
						time.Sleep(650 * time.Millisecond)
					}
					j.Status = cloudstore.JobStatusDone
					j.BytesUploaded = total
					j.StatusDetail = "Uploaded as Unlisted"
					j.YouTubeVideoID = "aqz-KE-bpKQ"
					_ = st.UpdateJob(ctx, j)
				}(jb)
			}
		}
	}
}

func buildPackedPreview(theme songTheme, chunkIdx, frames int) ([]byte, int64, []int, int, int, error) {
	cols := media.SpriteCols
	rows := (frames + cols - 1) / cols
	sheet := image.NewRGBA(image.Rect(0, 0, cols*media.SpriteTileWidth, rows*media.SpriteTileHeight))
	draw.Draw(sheet, sheet.Bounds(), &image.Uniform{color.RGBA{8, 10, 18, 255}}, image.Point{}, draw.Src)

	frameBufs := make([][]byte, 0, frames)
	frameSizes := make([]int, 0, frames)

	for f := 0; f < frames; f++ {
		hd := renderRhythmFrame(media.PreviewFrameWidth, media.PreviewFrameHeight, theme, chunkIdx, f, frames)
		var jb bytes.Buffer
		if err := jpeg.Encode(&jb, hd, &jpeg.Options{Quality: 78}); err != nil {
			return nil, 0, nil, 0, 0, err
		}
		frameBufs = append(frameBufs, jb.Bytes())
		frameSizes = append(frameSizes, jb.Len())

		// Downscale fast into filmstrip tile cell.
		col := f % cols
		row := f / cols
		tile := renderRhythmFrame(media.SpriteTileWidth, media.SpriteTileHeight, theme, chunkIdx, f, frames)
		dstRect := image.Rect(
			col*media.SpriteTileWidth,
			row*media.SpriteTileHeight,
			(col+1)*media.SpriteTileWidth,
			(row+1)*media.SpriteTileHeight,
		)
		draw.Draw(sheet, dstRect, tile, image.Point{}, draw.Src)
	}

	var sheetBuf bytes.Buffer
	if err := jpeg.Encode(&sheetBuf, sheet, &jpeg.Options{Quality: 72}); err != nil {
		return nil, 0, nil, 0, 0, err
	}

	var pack bytes.Buffer
	pack.Write(sheetBuf.Bytes())
	for _, fb := range frameBufs {
		pack.Write(fb)
	}
	return pack.Bytes(), int64(sheetBuf.Len()), frameSizes, cols, rows, nil
}

func renderRhythmFrame(w, h int, theme songTheme, chunkIdx, frameIdx, totalFrames int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// Dark stage backdrop with subtle vertical gradient.
	for y := 0; y < h; y++ {
		t := float64(y) / float64(h)
		r := uint8(clampByte(float64(theme.bg.R) * (1.2 - 0.5*t)))
		g := uint8(clampByte(float64(theme.bg.G) * (1.2 - 0.5*t)))
		b := uint8(clampByte(float64(theme.bg.B) * (1.2 - 0.5*t)))
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{r, g, b, 255})
		}
	}

	// Stage lane columns (5 rhythm lanes centered like a dance cab).
	laneAreaW := w * 56 / 100
	laneStartX := (w - laneAreaW) / 2
	laneW := laneAreaW / 5
	laneBg := color.RGBA{10, 12, 22, 255}
	drawRect(img, laneStartX, 0, laneAreaW, h, laneBg)

	// Lane dividers & receptor bar at top.
	receptorY := h * 15 / 100
	receptorH := maxInt(4, h*5/100)
	drawRect(img, laneStartX, receptorY, laneAreaW, receptorH, color.RGBA{35, 42, 68, 255})
	for l := 0; l <= 5; l++ {
		x := laneStartX + l*laneW
		drawRect(img, x, 0, maxInt(1, w/320), h, color.RGBA{45, 52, 82, 255})
	}

	// Top life gauge bar (animated fullness).
	progress := float64(frameIdx) / float64(maxInt(1, totalFrames-1))
	barW := laneAreaW * 86 / 100
	barX := (w - barW) / 2
	barY := h * 5 / 100
	barH := maxInt(4, h*3/100)
	drawRect(img, barX, barY, barW, barH, color.RGBA{26, 30, 48, 255})
	fillPct := 0.55 + 0.35*math.Sin(progress*math.Pi*2+float64(chunkIdx))
	drawRect(img, barX, barY, int(float64(barW)*fillPct), barH, theme.accent2)

	// Scrolling neon note blocks in the 5 lanes.
	isBreak := frameIdx < 4 || frameIdx > totalFrames-5
	if !isBreak {
		noteH := maxInt(4, h*4/100)
		pad := maxInt(2, laneW/8)
		for n := 0; n < 7; n++ {
			lane := (frameIdx*3 + n*2 + chunkIdx) % 5
			yFrac := math.Mod(0.18+float64(n)*0.12+float64(frameIdx)*0.07, 0.80)
			ny := int(yFrac * float64(h))
			c := theme.accent
			if lane%2 == 1 {
				c = theme.accent2
			}
			if lane == 2 {
				c = color.RGBA{250, 204, 21, 255} // center panel gold
			}
			drawRect(img, laneStartX+lane*laneW+pad, ny, laneW-2*pad, noteH, c)
		}
	}

	// Side equalizer / stage lights pulsing with the beat.
	eqW := maxInt(4, w*3/100)
	for side := 0; side < 2; side++ {
		baseX := w * 8 / 100
		if side == 1 {
			baseX = w - w*8/100 - eqW*3
		}
		for b := 0; b < 3; b++ {
			amp := 0.25 + 0.65*math.Abs(math.Sin(float64(frameIdx)*0.9+float64(b)*1.3+float64(chunkIdx)))
			if isBreak {
				amp = 0.12
			}
			bh := int(float64(h*55/100) * amp)
			by := h*82/100 - bh
			c := theme.accent
			if b == 1 {
				c = theme.accent2
			}
			drawRect(img, baseX+b*(eqW+maxInt(2, eqW/2)), by, eqW, bh, c)
		}
	}

	// Bottom combo / stage progress strip.
	progY := h * 92 / 100
	progH := maxInt(2, h*2/100)
	drawRect(img, laneStartX, progY, laneAreaW, progH, color.RGBA{30, 35, 56, 255})
	drawRect(img, laneStartX, progY, int(float64(laneAreaW)*progress), progH, theme.accent)

	return img
}

func drawRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	if w <= 0 || h <= 0 {
		return
	}
	r := image.Rect(x, y, x+w, y+h).Intersect(img.Bounds())
	draw.Draw(img, r, &image.Uniform{c}, image.Point{}, draw.Src)
}

func clampByte(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func buildSyntheticWaveform(durationSec int, energy float64, seed int) string {
	// 500ms interval -> 2 samples/sec.
	n := durationSec * 2
	peaks := make([]byte, n)
	for i := 0; i < n; i++ {
		sec := float64(i) * 0.5
		// Simulate song intro/break silence at chunk edges and a mid-song breakdown.
		env := 1.0
		if sec < 15 || sec > float64(durationSec)-15 {
			env = 0.12
		} else if sec > 135 && sec < 155 {
			env = 0.25
		}
		beat := 0.55 + 0.45*math.Abs(math.Sin(sec*1.7+float64(seed)*1.1))
		accent := 0.8 + 0.2*math.Sin(sec*0.23+float64(seed))
		val := energy * env * beat * accent * 245.0
		peaks[i] = byte(clampByte(val))
	}
	return base64.StdEncoding.EncodeToString(peaks)
}

func buildSampleMP4(ctx context.Context, tmpDir string) ([]byte, error) {
	framesDir := filepath.Join(tmpDir, "clipframes")
	if err := os.MkdirAll(framesDir, 0o755); err != nil {
		return nil, err
	}
	// Render 48 frames at 12fps = 4-second smooth looping neon rhythm clip.
	theme := songThemes[1]
	for i := 0; i < 48; i++ {
		img := renderRhythmFrame(1280, 720, theme, 1, i, 48)
		p := filepath.Join(framesDir, fmt.Sprintf("f_%03d.jpg", i+1))
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 85}); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, b.Bytes(), 0o644); err != nil {
			return nil, err
		}
	}
	outPath := filepath.Join(tmpDir, "sample.mp4")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-y", "-hide_banner", "-loglevel", "error",
		"-framerate", "12",
		"-i", filepath.Join(framesDir, "f_%03d.jpg"),
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-crf", "23",
		"-c:a", "aac", "-b:a", "96k",
		"-movflags", "+faststart",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg sample mp4: %w (%s)", err, string(out))
	}
	return os.ReadFile(outPath)
}
