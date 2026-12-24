package gamedetect

import (
	"context"
	"image"
	"image/color"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type mockOCR struct {
	texts map[string]string
}

func (m mockOCR) RecognizeBatch(_ context.Context, _ map[string]image.Image) (map[string]string, error) {
	return m.texts, nil
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

func fillSpec(img *image.RGBA, spec RegionSpec, c color.RGBA) {
	b := img.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	fillRect(img, int(spec.X*w), int(spec.Y*h), int((spec.X+spec.W)*w), int((spec.Y+spec.H)*h), c)
}

func TestPIUPhoenix2DetectAndRivalFiltering(t *testing.T) {
	det, ok := ForGame(GamePIUPhoenix2)
	if !ok {
		t.Fatal("expected piu_phoenix_2 detector to be registered")
	}
	if !IsValidGameType("") || !IsValidGameType(GamePIUPhoenix2) || IsValidGameType("unknown_game") {
		t.Fatal("unexpected IsValidGameType results")
	}

	frame := image.NewRGBA(image.Rect(0, 0, 1280, 720))

	// Case 1: P1 is active, P2 is RIVAL -> only P1 tag should be returned.
	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "[LEGACY] EXPERT LV.5",
		"p1_tag":    "octane #5357",
		"p2_banner": "RIVAL",
		"p2_tag":    "CHARURUN #2868",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !slices.Equal(res.Tags, []string{"OCTANE#5357"}) {
		t.Fatalf("Tags = %v, want [OCTANE#5357]", res.Tags)
	}
	if !slices.Equal(res.IgnoredRivals, []string{"CHARURUN#2868"}) {
		t.Fatalf("IgnoredRivals = %v, want [CHARURUN#2868]", res.IgnoredRivals)
	}
	// 5 header/marker regions plus title, and chart, level and score for both sides.
	if len(res.Regions) != 12 || !strings.HasPrefix(res.FrameDataURL, "data:image/jpeg;base64,") {
		t.Fatalf("expected 12 debug regions and a JPEG frame, got %d regions", len(res.Regions))
	}

	// Case 2: 2P active -> both tags returned sorted.
	res2, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "ADVANCED LV.2",
		"p1_tag":    "NAXY #7510",
		"p2_banner": "EXPERT LV.1",
		"p2_tag":    "ALPHA #0420",
	}}, false)
	if err != nil {
		t.Fatalf("Detect 2P: %v", err)
	}
	if !slices.Equal(res2.Tags, []string{"ALPHA#0420", "NAXY#7510"}) {
		t.Fatalf("2P Tags = %v, want [ALPHA#0420 NAXY#7510]", res2.Tags)
	}
	if len(res2.Regions) != 0 {
		t.Fatalf("expected no debug regions when includeDebug=false, got %d", len(res2.Regions))
	}

	// Case 3: Guest/no discriminator HUD text ignored.
	res3, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "GUEST",
		"p1_tag":    "FREE PLAY",
		"p2_banner": "",
		"p2_tag":    "",
	}}, false)
	if err != nil {
		t.Fatalf("Detect guest: %v", err)
	}
	if len(res3.Tags) != 0 {
		t.Fatalf("expected no tags for guest text, got %v", res3.Tags)
	}
}

func TestPIUPhoenix2VisualRivalFallback(t *testing.T) {
	det, ok := ForGame(GamePIUPhoenix2)
	if !ok {
		t.Fatal("expected piu_phoenix_2 detector to be registered")
	}

	// Paint a realistic 1280x720 frame: P1 has gold banner + white tag + red hearts;
	// P2 has pure black banner + white tag + empty black hearts (no red).
	frame := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	fillSpec(frame, piuPhoenix2Regions.P1Banner, color.RGBA{220, 185, 60, 255})
	fillSpec(frame, piuPhoenix2Regions.P1Tag, color.RGBA{245, 245, 245, 255})
	fillSpec(frame, piuPhoenix2Regions.P1Hearts, color.RGBA{20, 20, 20, 255})
	fillRect(frame, 525, 37, 576, 49, color.RGBA{220, 25, 25, 255})

	fillSpec(frame, piuPhoenix2Regions.P2Banner, color.RGBA{5, 5, 5, 255})
	fillSpec(frame, piuPhoenix2Regions.P2Tag, color.RGBA{245, 245, 245, 255})
	fillSpec(frame, piuPhoenix2Regions.P2Hearts, color.RGBA{5, 5, 5, 255})

	// OCR completely missed "RIVAL" on P2 banner.
	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner": "[LEGACY] EXPERT LV.5",
		"p1_tag":    "OCTANE #S357",
		"p2_banner": "",
		"p2_tag":    "CHARURUN #2868",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !slices.Equal(res.Tags, []string{"OCTANE#5357"}) {
		t.Fatalf("Tags = %v, want [OCTANE#5357]", res.Tags)
	}
	if !slices.Equal(res.IgnoredRivals, []string{"CHARURUN#2868"}) {
		t.Fatalf("IgnoredRivals = %v, want [CHARURUN#2868]", res.IgnoredRivals)
	}
	var sawVisualNote bool
	for _, r := range res.Regions {
		if r.Key == "p2_banner" && strings.Contains(r.OCRText, "[visual: RIVAL]") {
			sawVisualNote = true
		}
	}
	if !sawVisualNote {
		t.Fatalf("expected p2_banner debug note to mention [visual: RIVAL], got %+v", res.Regions)
	}
}

func TestExtractGameTagLookalikesAndFuzzyRival(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"OCTANE #S357", "OCTANE#5357"},
		{"NAXY #75lO", "NAXY#7510"},
		{"CHARURUN #2B68", "CHARURUN#2868"},
		{"PLAYER #IZOB", "PLAYER#1208"},
		{"FREE PLAY", ""},
		{"FOO #12X4", ""},
	}
	for _, tc := range cases {
		if got := ExtractGameTag(tc.raw); got != tc.want {
			t.Errorf("ExtractGameTag(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	rivals := []string{"RIVAL", "rival", "R1VAL", "RIUAL", "RNAL", "RIVAI", "RIVA1"}
	for _, s := range rivals {
		if !isRivalBannerText(s) {
			t.Errorf("isRivalBannerText(%q) = false, want true", s)
		}
	}
	notRivals := []string{"", "EXPERT", "LEGACY", "ADVANCED", "[LEGACY] EXPERT LV.5"}
	for _, s := range notRivals {
		if isRivalBannerText(s) {
			t.Errorf("isRivalBannerText(%q) = true, want false", s)
		}
	}
}

func TestExtractTagWithFallbackAndCodeSplit(t *testing.T) {
	cases := []struct {
		full     string
		code     string
		wantTag  string
		wantCode bool
	}{
		{"NAXY #7510", "", "NAXY#7510", false},
		{"NAXY 7510", "", "NAXY#7510", false},
		{"NAXY", "#7510", "NAXY#7510", true},
		{"NAXY", "7510", "NAXY#7510", true},
		{"NAXY", "t75lO", "NAXY#7510", true},
		{"NAXY", "# 75 10", "NAXY#7510", true},
		{"FREE PLAY", "7510", "", false},
		{"GUEST", "#1234", "", false},
		{"NAXY", "ab", "", false},
	}
	for _, tc := range cases {
		got, usedCode := extractTagWithFallback(tc.full, tc.code)
		if got != tc.wantTag || usedCode != tc.wantCode {
			t.Errorf("extractTagWithFallback(%q, %q) = (%q, %v), want (%q, %v)",
				tc.full, tc.code, got, usedCode, tc.wantTag, tc.wantCode)
		}
	}

	// Build a synthetic 288x35 P1 AMPass crop matching 1080p PIU Phoenix 2:
	// yellow-green top bar, dark right edge, tall "NAME" glyphs, shorter "#NNNN" glyphs.
	tagImg := image.NewRGBA(image.Rect(0, 0, 288, 35))
	fillRect(tagImg, 0, 0, 288, 35, color.RGBA{248, 248, 248, 255})
	fillRect(tagImg, 0, 0, 288, 6, color.RGBA{185, 225, 45, 255})   // yellow-green top bar
	fillRect(tagImg, 278, 0, 288, 35, color.RGBA{10, 10, 10, 255})  // dark right border
	fillRect(tagImg, 80, 10, 140, 30, color.RGBA{25, 25, 25, 255})  // tall "NAXY" (h=20)
	fillRect(tagImg, 148, 16, 198, 30, color.RGBA{95, 95, 95, 255}) // shorter gray "#7510" (h=14)

	plate, ok := isolateTagPlate(tagImg)
	if !ok {
		t.Fatal("expected isolateTagPlate to isolate the white plate")
	}
	codeCrop := extractTagCodeCrop(plate)
	if codeCrop == nil {
		t.Fatal("expected extractTagCodeCrop to isolate the #NNNN suffix")
	}
	if codeCrop.Bounds().Dx() < 40 || codeCrop.Bounds().Dx() > 70 {
		t.Fatalf("unexpected codeCrop width: %d", codeCrop.Bounds().Dx())
	}

	// Verify full Detect stitches p1_tag ("NAXY") + p1_tag_code ("#7510").
	frame := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	fillSpec(frame, piuPhoenix2Regions.P1Banner, color.RGBA{200, 200, 200, 255})
	fillSpec(frame, piuPhoenix2Regions.P1Tag, color.RGBA{248, 248, 248, 255})
	res, err := (piuPhoenix2Detector{}).Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner":   "[LEGACY] ADVANCED LV.2",
		"p1_tag":      "NAXY",
		"p1_tag_code": "#7510",
		"p2_banner":   "",
		"p2_tag":      "",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !slices.Equal(res.Tags, []string{"NAXY#7510"}) {
		t.Fatalf("Tags = %v, want [NAXY#7510]", res.Tags)
	}
	var sawCodeNote bool
	for _, r := range res.Regions {
		if r.Key == "p1_tag" && strings.Contains(r.OCRText, "[code: #7510]") && strings.Contains(r.OCRText, "NAXY#7510") {
			sawCodeNote = true
		}
	}
	if !sawCodeNote {
		t.Fatalf("expected p1_tag debug note to show code stitch, got %+v", res.Regions)
	}
}

func TestTagsMatch(t *testing.T) {
	cases := []struct {
		cfg  string
		det  string
		want bool
	}{
		{"octane #5357", "OCTANE#5357", true},
		{"OCTANE#5357", "octane #5357", true},
		{"OCTANE", "OCTANE#5357", true},
		{"OCTANE#9999", "OCTANE#5357", false},
		{"CHARURUN", "OCTANE#5357", false},
		{"", "OCTANE#5357", false},
	}
	for _, tc := range cases {
		if got := TagsMatch(tc.cfg, tc.det); got != tc.want {
			t.Errorf("TagsMatch(%q, %q) = %v, want %v", tc.cfg, tc.det, got, tc.want)
		}
	}
}

func TestAnnotationTrackerBridgeAndPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "annotations.json")
	tr := NewAnnotationTracker(path)

	t0 := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	if !tr.Record(t0, []string{"naxy #7510"}) {
		t.Fatal("expected first Record to return true")
	}
	// 6m30s later (Gargoyle Full Song!) -> bridges into same span.
	t1 := t0.Add(6*time.Minute + 30*time.Second)
	if !tr.Record(t1, []string{"NAXY#7510"}) {
		t.Fatal("expected bridge extend to return true")
	}
	// Different player immediately starts a new span.
	t2 := t1.Add(30 * time.Second)
	tr.Record(t2, []string{"OCTANE#5357"})
	// Same player after > 8 minutes starts a new span.
	t3 := t2.Add(9 * time.Minute)
	tr.Record(t3, []string{"OCTANE#5357"})

	spans := tr.Snapshot()
	if len(spans) != 3 {
		t.Fatalf("got %d spans, want 3: %+v", len(spans), spans)
	}
	if !spans[0].StartTime.Equal(t0) || !spans[0].EndTime.Equal(t1) {
		t.Fatalf("span 0 = [%v, %v], want [%v, %v]", spans[0].StartTime, spans[0].EndTime, t0, t1)
	}

	// Reload from disk.
	tr2 := NewAnnotationTracker(path)
	if len(tr2.Snapshot()) != 3 {
		t.Fatalf("reloaded spans = %d, want 3", len(tr2.Snapshot()))
	}

	// Prune older spans.
	tr2.Prune(t2)
	after := tr2.Snapshot()
	if len(after) != 2 || !after[0].StartTime.Equal(t2) {
		t.Fatalf("after Prune = %+v, want 2 spans starting at t2", after)
	}
}

func TestPIUPhoenix2StageResultAndSongTracking(t *testing.T) {
	det, ok := ForGame(GamePIUPhoenix2)
	if !ok {
		t.Fatal("expected piu_phoenix_2 detector to be registered")
	}

	// Score parsing handles leading zeros & OCR digit lookalikes.
	if got := parsePIUScore("0853216"); got != 853216 {
		t.Fatalf("parsePIUScore(0853216) = %d, want 853216", got)
	}
	if got := parsePIUScore("O66S429"); got != 665429 {
		t.Fatalf("parsePIUScore(O66S429) = %d, want 665429", got)
	}
	if got := parsePIUScore("0000000"); got != 0 {
		t.Fatalf("parsePIUScore(0000000) = %d, want 0", got)
	}

	// Case 1: 2P Stage Result returns song title + both players' charts & scores.
	frame := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	fillSpec(frame, piuPhoenix2Regions.P1Chart, color.RGBA{200, 25, 25, 255}) // red = Single
	fillSpec(frame, piuPhoenix2Regions.P2Chart, color.RGBA{25, 190, 45, 255}) // green = Double

	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner":     "[S] ADVANCED LV.5",
		"p1_tag":        "ANNA #5713",
		"p2_banner":     "[LEGACY] ADVANCED LV.2",
		"p2_tag":        "NAXY #7510",
		"result_marker": "PERFECT",
		"song_title":    "Gargoyle - FULL SONG -",
		"p1_chart":      "SINGLE 21",
		"p1_score":      "0665429",
		"p2_chart":      "21", // test green badge color fallback -> D21
		"p2_score":      "0853216",
	}}, true)
	if err != nil {
		t.Fatalf("Detect 2P Stage Result: %v", err)
	}
	if !res.IsStageResult || res.Song == nil {
		t.Fatalf("expected IsStageResult=true with Song, got %+v", res)
	}
	if res.Song.Title != "Gargoyle - FULL SONG -" {
		t.Fatalf("Song.Title = %q, want Gargoyle - FULL SONG -", res.Song.Title)
	}
	if len(res.Song.Players) != 2 {
		t.Fatalf("len(Song.Players) = %d, want 2: %+v", len(res.Song.Players), res.Song.Players)
	}
	if res.Song.Players[0].Chart != "S21" || res.Song.Players[0].Score != 665429 || res.Song.Players[0].RawTag != "ANNA#5713" {
		t.Fatalf("unexpected P1 song player: %+v", res.Song.Players[0])
	}
	if res.Song.Players[1].Chart != "D21" || res.Song.Players[1].Score != 853216 || res.Song.Players[1].RawTag != "NAXY#7510" {
		t.Fatalf("unexpected P2 song player: %+v", res.Song.Players[1])
	}

	// Case 2: 1P with RIVAL on P2 -> P2's chart & score MUST be completely ignored.
	resRival, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p1_banner":     "[LEGACY] EXPERT LV.5",
		"p1_tag":        "OCTANE #5357",
		"p2_banner":     "RIVAL",
		"p2_tag":        "CHARURUN #2868",
		"result_marker": "GREAT",
		"song_title":    "Onslaught",
		"p1_chart":      "SINGLE 21",
		"p1_score":      "0912345",
		"p2_chart":      "SINGLE 21",
		"p2_score":      "0999999",
	}}, false)
	if err != nil {
		t.Fatalf("Detect Rival Stage Result: %v", err)
	}
	if resRival.Song == nil || len(resRival.Song.Players) != 1 || resRival.Song.Players[0].RawTag != "OCTANE#5357" || resRival.Song.Players[0].Score != 912345 {
		t.Fatalf("expected only OCTANE#5357 (rival ignored), got %+v", resRival.Song)
	}

	// Verify RecordFrame stitches Song Select -> gameplay -> Stage Result and merges consecutive result frames.
	path := filepath.Join(t.TempDir(), "state.json")
	tr := NewAnnotationTracker(path)
	t0 := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	tr.RecordFrame(t0, DetectionResult{Tags: []string{"OCTANE#5357"}}) // Song Select
	t1 := t0.Add(2*time.Minute + 30*time.Second)                       // Stage Result frame 1 (score missed)
	tr.RecordFrame(t1, DetectionResult{
		Tags:          []string{"OCTANE#5357"},
		IsStageResult: true,
		Song: &DetectedSongResult{
			Title:   "Onslaught",
			Players: []DetectedSongPlayer{{RawTag: "OCTANE#5357", Side: 1, Chart: "S21", Score: 0}},
		},
	})
	t2 := t1.Add(6 * time.Second) // Stage Result frame 2 (score present)
	tr.RecordFrame(t2, DetectionResult{
		Tags:          []string{"OCTANE#5357"},
		IsStageResult: true,
		Song: &DetectedSongResult{
			Title:   "Onslaught",
			Players: []DetectedSongPlayer{{RawTag: "OCTANE#5357", Side: 1, Chart: "S21", Score: 912345}},
		},
	})
	songs := tr.SnapshotSongs()
	if len(songs) != 1 {
		t.Fatalf("got %d songs, want 1: %+v", len(songs), songs)
	}
	if !songs[0].StartTime.Equal(t0) || !songs[0].EndTime.Equal(t2) {
		t.Fatalf("song span = [%v, %v], want [%v, %v]", songs[0].StartTime, songs[0].EndTime, t0, t2)
	}
	if songs[0].Players[0].Score != 912345 || songs[0].Players[0].Chart != "S21" {
		t.Fatalf("expected merged song player score=912345 chart=S21, got %+v", songs[0].Players[0])
	}

	// Reload from disk and verify songs persisted.
	trReload := NewAnnotationTracker(path)
	if len(trReload.SnapshotSongs()) != 1 || trReload.SnapshotSongs()[0].Title != "Onslaught" {
		t.Fatalf("reloaded songs = %+v", trReload.SnapshotSongs())
	}
	// Prune drops old song spans.
	trReload.Prune(t2.Add(time.Minute))
	if len(trReload.SnapshotSongs()) != 0 {
		t.Fatalf("expected songs pruned, got %+v", trReload.SnapshotSongs())
	}
}

func TestStageResultMarkerWhiteTextAndIndependentSides(t *testing.T) {
	for _, s := range []string{"MAX COMBO", "C0MBO", "KCAL", "PERFECT", "GREAT"} {
		if !isStageResultMarker(s) {
			t.Errorf("isStageResultMarker(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "FREE PLAY", "SONG SELECT"} {
		if isStageResultMarker(s) {
			t.Errorf("isStageResultMarker(%q) = true, want false", s)
		}
	}

	// White text on bright glowing green bar must become dark ink (<40) on bright white (>220).
	greenBar := image.NewRGBA(image.Rect(0, 0, 40, 20))
	fillRect(greenBar, 0, 0, 40, 20, color.RGBA{20, 210, 30, 255})
	fillRect(greenBar, 15, 6, 25, 14, color.RGBA{250, 250, 250, 255})
	proc := preprocessWhiteTextForOCR(greenBar).(*image.Gray)
	bg := proc.GrayAt(24+2, 24+2).Y
	ink := proc.GrayAt(24+20*3, 24+10*3).Y
	if bg <= 220 || ink >= 40 {
		t.Fatalf("preprocessWhiteTextForOCR got bg=%d ink=%d, want bg>220 ink<40", bg, ink)
	}

	// Independent P1/P2 tracking: P2 joining mid-set must NOT split P1's span,
	// and consecutive songs with skipped Song Select must NOT overlap.
	tr := NewAnnotationTracker("")
	t0 := time.Date(2026, 12, 23, 21, 0, 0, 0, time.UTC)
	tr.RecordFrame(t0, DetectionResult{Tags: []string{"NAXY#7510"}, P1Tag: "NAXY#7510"})
	t1 := t0.Add(2 * time.Minute)
	tr.RecordFrame(t1, DetectionResult{
		Tags:          []string{"NAXY#7510", "SASHA#4880"},
		P1Tag:         "NAXY#7510",
		P2Tag:         "SASHA#4880",
		IsStageResult: true,
		Song: &DetectedSongResult{
			Title: "Yeo rae a",
			Players: []DetectedSongPlayer{
				{RawTag: "NAXY#7510", Side: 1, Chart: "S13", Score: 910164},
				{RawTag: "SASHA#4880", Side: 2, Chart: "S13", Score: 989269},
			},
		},
	})
	t2 := t1.Add(60 * time.Second) // Song Select skipped; next Stage Result arrives 60s later
	tr.RecordFrame(t2, DetectionResult{
		Tags:          []string{"NAXY#7510", "SASHA#4880"},
		P1Tag:         "NAXY#7510",
		P2Tag:         "SASHA#4880",
		IsStageResult: true,
		Song: &DetectedSongResult{
			Title: "Next Song",
			Players: []DetectedSongPlayer{
				{RawTag: "NAXY#7510", Side: 1, Chart: "S15", Score: 880000},
			},
		},
	})

	spans := tr.Snapshot()
	if len(spans) != 2 {
		t.Fatalf("expected 2 independent spans (P1, P2), got %+v", spans)
	}
	if spans[0].Side != 1 || spans[0].RawTags[0] != "NAXY#7510" || !spans[0].StartTime.Equal(t0) || !spans[0].EndTime.Equal(t2) {
		t.Fatalf("unexpected P1 span: %+v", spans[0])
	}
	if spans[1].Side != 2 || spans[1].RawTags[0] != "SASHA#4880" || !spans[1].StartTime.Equal(t1) || !spans[1].EndTime.Equal(t2) {
		t.Fatalf("unexpected P2 span: %+v", spans[1])
	}

	songs := tr.SnapshotSongs()
	if len(songs) != 2 {
		t.Fatalf("expected 2 songs, got %+v", songs)
	}
	if songs[1].StartTime.Before(songs[0].EndTime) {
		t.Fatalf("song 2 start (%v) overlapped song 1 end (%v)", songs[1].StartTime, songs[0].EndTime)
	}
}

func TestPIUScoreDeltaChartLookalikesAndScoreVoting(t *testing.T) {
	// Score parsing strips +delta suffixes and normalizes lookalikes.
	if got := parsePIUScore("0960820\n+722,270"); got != 960820 {
		t.Fatalf("parsePIUScore(multiline delta) = %d, want 960820", got)
	}
	if got := parsePIUScore("0960820 +722,270"); got != 960820 {
		t.Fatalf("parsePIUScore(inline delta) = %d, want 960820", got)
	}
	if got := parsePIUScore("096082O"); got != 960820 {
		t.Fatalf("parsePIUScore(O lookalike) = %d, want 960820", got)
	}

	// Chart parsing handles PIU square open-top '4' ('U'), spaced digits ("1 4"), and badge color fallback.
	greenBadge := image.NewRGBA(image.Rect(0, 0, 80, 80))
	fillRect(greenBadge, 10, 10, 70, 70, color.RGBA{55, 145, 55, 255})
	redBadge := image.NewRGBA(image.Rect(0, 0, 80, 80))
	fillRect(redBadge, 10, 10, 70, 70, color.RGBA{200, 30, 30, 255})

	if got := parsePIUChart("1U", greenBadge); got != "D14" {
		t.Fatalf("parsePIUChart(1U, green) = %q, want D14", got)
	}
	if got := parsePIUChart("1 4", greenBadge); got != "D14" {
		t.Fatalf("parsePIUChart(1 4, green) = %q, want D14", got)
	}
	if got := parsePIUChart("14", redBadge); got != "S14" {
		t.Fatalf("parsePIUChart(14, red) = %q, want S14", got)
	}

	// Majority-vote score settling: mid-roll-up 55123 -> settled 960820 x2 -> glitch 999111 => 960820.
	tr := NewAnnotationTracker("")
	t0 := time.Date(2026, 12, 23, 22, 0, 0, 0, time.UTC)
	for i, sc := range []int{55123, 960820, 960820, 999111} {
		tr.RecordFrame(t0.Add(time.Duration(i*3)*time.Second), DetectionResult{
			Tags:          []string{"SASHA#4880"},
			P1Tag:         "SASHA#4880",
			IsStageResult: true,
			Song: &DetectedSongResult{
				Title:   "I DONT CARE",
				Players: []DetectedSongPlayer{{RawTag: "SASHA#4880", Side: 1, Chart: "D14", Score: sc}},
			},
		})
	}
	songs := tr.SnapshotSongs()
	if len(songs) != 1 || len(songs[0].Players) != 1 {
		t.Fatalf("unexpected songs: %+v", songs)
	}
	if songs[0].Players[0].Score != 960820 || songs[0].Players[0].Chart != "D14" {
		t.Fatalf("got score=%d chart=%q, want 960820 D14", songs[0].Players[0].Score, songs[0].Players[0].Chart)
	}
}

type sequenceOCR struct {
	calls *[]map[string]string
}

func (s sequenceOCR) RecognizeBatch(_ context.Context, _ map[string]image.Image) (map[string]string, error) {
	next := (*s.calls)[0]
	*s.calls = (*s.calls)[1:]
	return next, nil
}

func TestPIUScoreRejectsDroppedDigitsAndRetries(t *testing.T) {
	for raw, want := range map[string]int{"95400": 0, "095400": 0, "§85400": 0, "985400": 985400, "0985400": 985400, "1000000": 1000000} {
		if got := parsePIUScore(raw); got != want {
			t.Errorf("parsePIUScore(%q) = %d, want %d", raw, got, want)
		}
	}

	det, _ := ForGame(GamePIUPhoenix2)
	calls := []map[string]string{
		{"p1_tag": "ANNA #5713", "result_marker": "PERFECT"},
		{"p1_chart": "DOUBLE 18", "p1_score": "095400"},
		{"p1_score": "985400"},
	}
	res, err := det.Detect(context.Background(), image.NewRGBA(image.Rect(0, 0, 1920, 1080)), sequenceOCR{&calls}, false)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if res.Song == nil || len(res.Song.Players) != 1 || res.Song.Players[0].Score != 985400 {
		t.Fatalf("expected retried score 985400, got %+v", res.Song)
	}
}

func TestPIUDebugFrameAndRegionsOnNonResultScreen(t *testing.T) {
	det, _ := ForGame(GamePIUPhoenix2)
	res, err := det.Detect(context.Background(), image.NewRGBA(image.Rect(0, 0, 1920, 1080)), mockOCR{texts: map[string]string{
		"song_title": "Shinonome",
	}}, true)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if res.IsStageResult || res.Song != nil {
		t.Fatalf("debug reads must not create a song, got %+v", res)
	}
	if !strings.HasPrefix(res.FrameDataURL, "data:image/jpeg;base64,") {
		t.Fatal("expected a JPEG frame data URL")
	}
	keys := make([]string, 0, len(res.Regions))
	for _, r := range res.Regions {
		keys = append(keys, r.Key)
	}
	for _, key := range []string{"song_title", "p1_chart", "p1_chart_level", "p1_score", "p2_chart", "p2_chart_level", "p2_score"} {
		if !slices.Contains(keys, key) {
			t.Errorf("missing region %q in %v", key, keys)
		}
	}
}
