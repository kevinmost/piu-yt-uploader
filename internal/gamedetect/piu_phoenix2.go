package gamedetect

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// piuPhoenix2Detector detects active P1/P2 AMPass tags on Pump It Up Phoenix 2
// Song Select, Stage Result, and Play Result screens directly from the raw 16:9
// capture source, plus song title / chart / score on Stage Result screens.
type piuPhoenix2Detector struct{}

var piuPhoenix2Regions = struct {
	P1Banner     RegionSpec
	P1Tag        RegionSpec
	P1Hearts     RegionSpec
	P2Banner     RegionSpec
	P2Tag        RegionSpec
	P2Hearts     RegionSpec
	ResultMarker RegionSpec
	SongTitle    RegionSpec
	P1Chart      RegionSpec
	P1Score      RegionSpec
	P2Chart      RegionSpec
	P2Score      RegionSpec
}{
	P1Banner:     RegionSpec{Key: "p1_banner", Label: "P1 Title/Rival", X: 0.210, Y: 0.010, W: 0.255, H: 0.036},
	P1Tag:        RegionSpec{Key: "p1_tag", Label: "P1 AMPass", X: 0.210, Y: 0.045, W: 0.150, H: 0.032},
	P1Hearts:     RegionSpec{Key: "p1_hearts", Label: "P1 Hearts", X: 0.360, Y: 0.048, W: 0.105, H: 0.025},
	P2Banner:     RegionSpec{Key: "p2_banner", Label: "P2 Title/Rival", X: 0.535, Y: 0.010, W: 0.255, H: 0.036},
	P2Tag:        RegionSpec{Key: "p2_tag", Label: "P2 AMPass", X: 0.640, Y: 0.045, W: 0.150, H: 0.032},
	P2Hearts:     RegionSpec{Key: "p2_hearts", Label: "P2 Hearts", X: 0.535, Y: 0.048, W: 0.105, H: 0.025},
	ResultMarker: RegionSpec{Key: "result_marker", Label: "Result Marker (MAX COMBO)", X: 0.415, Y: 0.648, W: 0.170, H: 0.068},
	SongTitle:    RegionSpec{Key: "song_title", Label: "Song Title", X: 0.150, Y: 0.148, W: 0.700, H: 0.062},
	P1Chart:      RegionSpec{Key: "p1_chart", Label: "P1 Chart", X: 0.298, Y: 0.250, W: 0.086, H: 0.130},
	P1Score:      RegionSpec{Key: "p1_score", Label: "P1 Score", X: 0.080, Y: 0.378, W: 0.210, H: 0.058},
	P2Chart:      RegionSpec{Key: "p2_chart", Label: "P2 Chart", X: 0.616, Y: 0.250, W: 0.086, H: 0.130},
	P2Score:      RegionSpec{Key: "p2_score", Label: "P2 Score", X: 0.710, Y: 0.378, W: 0.210, H: 0.058},
}

const (
	p1TagCodeKey = "p1_tag_code"
	p2TagCodeKey = "p2_tag_code"
)

var chartLevelRe = regexp.MustCompile(`([0-9OILlZUSGBqg]{1,2})`)

func (piuPhoenix2Detector) ID() string          { return GamePIUPhoenix2 }
func (piuPhoenix2Detector) DisplayName() string { return "Pump It Up Phoenix 2" }

func (piuPhoenix2Detector) Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error) {
	if frame == nil || ocr == nil {
		return DetectionResult{}, nil
	}

	ocrSpecs := []struct {
		spec       RegionSpec
		isTagPlate bool
		codeKey    string
	}{
		{spec: piuPhoenix2Regions.P1Banner},
		{spec: piuPhoenix2Regions.P1Tag, isTagPlate: true, codeKey: p1TagCodeKey},
		{spec: piuPhoenix2Regions.P2Banner},
		{spec: piuPhoenix2Regions.P2Tag, isTagPlate: true, codeKey: p2TagCodeKey},
	}

	rawCrops := make(map[string]image.Image, 12)
	ocrCrops := make(map[string]image.Image, 7)
	for _, entry := range ocrSpecs {
		cropped := cropNormalized(frame, entry.spec)
		rawCrops[entry.spec.Key] = cropped
		if entry.isTagPlate {
			plate, ok := isolateTagPlate(cropped)
			if ok {
				ocrCrops[entry.spec.Key] = enhanceGrayForOCR(plate, 3, 1.8, 24)
				if codeCrop := extractTagCodeCrop(plate); codeCrop != nil {
					ocrCrops[entry.codeKey] = enhanceGrayForOCR(codeCrop, 4, 1.6, 24)
				}
			} else {
				ocrCrops[entry.spec.Key] = preprocessForOCR(cropped, false)
			}
		} else {
			ocrCrops[entry.spec.Key] = preprocessForOCR(cropped, true)
		}
	}
	rawCrops[piuPhoenix2Regions.P1Hearts.Key] = cropNormalized(frame, piuPhoenix2Regions.P1Hearts)
	rawCrops[piuPhoenix2Regions.P2Hearts.Key] = cropNormalized(frame, piuPhoenix2Regions.P2Hearts)

	// Cheaply include the center MAX COMBO marker in the same OCR batch.
	resultMarkerCrop := cropNormalized(frame, piuPhoenix2Regions.ResultMarker)
	rawCrops[piuPhoenix2Regions.ResultMarker.Key] = resultMarkerCrop
	ocrCrops[piuPhoenix2Regions.ResultMarker.Key] = preprocessWhiteTextForOCR(resultMarkerCrop)

	texts, err := ocr.RecognizeBatch(ctx, ocrCrops)
	if err != nil {
		return DetectionResult{}, err
	}

	tagSet := make(map[string]struct{}, 2)
	rivalSet := make(map[string]struct{}, 2)
	regionDebugNotes := make(map[string]string, 4)

	processSide := func(bannerKey, tagKey, tagCodeKey, heartsKey string) (tag string, isRival bool) {
		bannerRaw := strings.TrimSpace(texts[bannerKey])
		tagRaw := strings.TrimSpace(texts[tagKey])
		codeRaw := strings.TrimSpace(texts[tagCodeKey])
		resolvedTag, usedCode := extractTagWithFallback(tagRaw, codeRaw)
		if usedCode && resolvedTag != "" {
			if tagRaw == "" {
				regionDebugNotes[tagKey] = "[code: " + codeRaw + "] → " + resolvedTag
			} else {
				regionDebugNotes[tagKey] = tagRaw + " [code: " + codeRaw + "] → " + resolvedTag
			}
		} else if resolvedTag == "" && codeRaw != "" {
			if tagRaw == "" {
				regionDebugNotes[tagKey] = "[code: " + codeRaw + "]"
			} else {
				regionDebugNotes[tagKey] = tagRaw + " [code: " + codeRaw + "]"
			}
		}
		ocrRival := isRivalBannerText(bannerRaw)
		visualRival := isVisualRivalBar(rawCrops[bannerKey], rawCrops[tagKey], rawCrops[heartsKey])
		if ocrRival || visualRival {
			if visualRival && !ocrRival {
				if bannerRaw == "" {
					regionDebugNotes[bannerKey] = "[visual: RIVAL]"
				} else {
					regionDebugNotes[bannerKey] = bannerRaw + " [visual: RIVAL]"
				}
			}
			if resolvedTag != "" {
				rivalSet[resolvedTag] = struct{}{}
			}
			return resolvedTag, true
		}
		if resolvedTag != "" {
			tagSet[resolvedTag] = struct{}{}
		}
		return resolvedTag, false
	}

	p1Tag, p1Rival := processSide(piuPhoenix2Regions.P1Banner.Key, piuPhoenix2Regions.P1Tag.Key, p1TagCodeKey, piuPhoenix2Regions.P1Hearts.Key)
	p2Tag, p2Rival := processSide(piuPhoenix2Regions.P2Banner.Key, piuPhoenix2Regions.P2Tag.Key, p2TagCodeKey, piuPhoenix2Regions.P2Hearts.Key)

	tags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	sort.Strings(tags)

	rivals := make([]string, 0, len(rivalSet))
	for tag := range rivalSet {
		rivals = append(rivals, tag)
	}
	sort.Strings(rivals)

	res := DetectionResult{
		Tags:          tags,
		IgnoredRivals: rivals,
	}
	if !p1Rival && p1Tag != "" {
		res.P1Tag = p1Tag
	}
	if !p2Rival && p2Tag != "" {
		res.P2Tag = p2Tag
	}

	isStageResult := isStageResultMarker(texts[piuPhoenix2Regions.ResultMarker.Key])
	var stageDebugSpecs []RegionSpec
	var stageTexts map[string]string
	res.IsStageResult = isStageResult
	// Test Detection reads the Stage Result regions on every frame so their positions
	// can be checked; only real Stage Results produce song metadata.
	if isStageResult || includeDebug {
		stageCrops := make(map[string]image.Image, 5)
		addStageCrop := func(spec RegionSpec, isChart bool) {
			c := cropNormalized(frame, spec)
			rawCrops[spec.Key] = c
			ocrInput := c
			if isChart {
				ocrInput = isolateChartLevelCrop(c)
			}
			stageCrops[spec.Key] = preprocessWhiteTextForOCR(ocrInput)
			stageDebugSpecs = append(stageDebugSpecs, spec)
		}
		addStageCrop(piuPhoenix2Regions.SongTitle, false)
		if !p1Rival || includeDebug {
			addStageCrop(piuPhoenix2Regions.P1Chart, true)
			addStageCrop(piuPhoenix2Regions.P1Score, false)
		}
		if !p2Rival || includeDebug {
			addStageCrop(piuPhoenix2Regions.P2Chart, true)
			addStageCrop(piuPhoenix2Regions.P2Score, false)
		}
		stageTexts, err = ocr.RecognizeBatch(ctx, stageCrops)
		if err != nil {
			return DetectionResult{}, err
		}

		// A rejected score is usually a dropped digit, so read it once more with a
		// hard-thresholded image.
		retryCrops := make(map[string]image.Image, 2)
		queueRetry := func(isRival bool, tag string, chartSpec, scoreSpec RegionSpec) {
			present := tag != "" || parsePIUChart(stageTexts[chartSpec.Key], rawCrops[chartSpec.Key]) != ""
			if isStageResult && !isRival && present && parsePIUScore(stageTexts[scoreSpec.Key]) == 0 {
				retryCrops[scoreSpec.Key] = thresholdWhiteTextForOCR(rawCrops[scoreSpec.Key])
			}
		}
		queueRetry(p1Rival, p1Tag, piuPhoenix2Regions.P1Chart, piuPhoenix2Regions.P1Score)
		queueRetry(p2Rival, p2Tag, piuPhoenix2Regions.P2Chart, piuPhoenix2Regions.P2Score)
		retryNotes := make(map[string]string, len(retryCrops))
		if len(retryCrops) > 0 {
			retryTexts, retryErr := ocr.RecognizeBatch(ctx, retryCrops)
			if retryErr != nil {
				return DetectionResult{}, retryErr
			}
			for key := range retryCrops {
				retryNotes[key] = strings.TrimSpace(stageTexts[key]) + " → retry: " + strings.TrimSpace(retryTexts[key])
				if parsePIUScore(retryTexts[key]) > 0 {
					stageTexts[key] = retryTexts[key]
				}
			}
		}

		title := cleanSongTitle(stageTexts[piuPhoenix2Regions.SongTitle.Key])
		var songPlayers []DetectedSongPlayer
		addPlayer := func(side int, rawTag string, isRival bool, chartSpec, scoreSpec RegionSpec) {
			if isRival {
				return
			}
			chart := parsePIUChart(stageTexts[chartSpec.Key], rawCrops[chartSpec.Key])
			score := parsePIUScore(stageTexts[scoreSpec.Key])
			if rawTag != "" || (chart != "" && score > 0) {
				songPlayers = append(songPlayers, DetectedSongPlayer{
					RawTag: rawTag,
					Side:   side,
					Chart:  chart,
					Score:  score,
				})
			}
		}
		addPlayer(1, p1Tag, p1Rival, piuPhoenix2Regions.P1Chart, piuPhoenix2Regions.P1Score)
		addPlayer(2, p2Tag, p2Rival, piuPhoenix2Regions.P2Chart, piuPhoenix2Regions.P2Score)

		if isStageResult && (title != "" || len(songPlayers) > 0) {
			res.Song = &DetectedSongResult{
				Title:   title,
				Players: songPlayers,
			}
		}
		for key, note := range retryNotes {
			stageTexts[key] = note
		}
	}

	if includeDebug {
		res.FrameDataURL = encodeDebugFrame(frame)
		res.Regions = make([]DebugRegion, 0, len(ocrSpecs)+3+len(stageDebugSpecs))
		appendRegion := func(spec RegionSpec, text string) {
			res.Regions = append(res.Regions, DebugRegion{
				Key:     spec.Key,
				Label:   spec.Label,
				OCRText: text,
				X:       spec.X,
				Y:       spec.Y,
				W:       spec.W,
				H:       spec.H,
			})
		}
		for _, entry := range ocrSpecs {
			spec := entry.spec
			ocrText := strings.TrimSpace(texts[spec.Key])
			if note, ok := regionDebugNotes[spec.Key]; ok {
				ocrText = note
			}
			appendRegion(spec, ocrText)
		}
		appendRegion(piuPhoenix2Regions.ResultMarker, strings.TrimSpace(texts[piuPhoenix2Regions.ResultMarker.Key]))
		for _, spec := range stageDebugSpecs {
			appendRegion(spec, strings.TrimSpace(stageTexts[spec.Key]))
			// Also outline the smaller part of the badge that is actually read for the level.
			if spec.Key == piuPhoenix2Regions.P1Chart.Key || spec.Key == piuPhoenix2Regions.P2Chart.Key {
				crop := rawCrops[spec.Key]
				inner := chartLevelRect(crop)
				cw, ch := float64(crop.Bounds().Dx()), float64(crop.Bounds().Dy())
				appendRegion(RegionSpec{
					Key:   spec.Key + "_level",
					Label: spec.Label + " (level digits)",
					X:     spec.X + spec.W*float64(inner.Min.X)/cw,
					Y:     spec.Y + spec.H*float64(inner.Min.Y)/ch,
					W:     spec.W * float64(inner.Dx()) / cw,
					H:     spec.H * float64(inner.Dy()) / ch,
				}, strings.TrimSpace(stageTexts[spec.Key]))
			}
		}
	}
	return res, nil
}

func isStageResultMarker(raw string) bool {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if upper == "" {
		return false
	}
	for _, kw := range []string{"COMBO", "KCAL", "PERFECT", "GREAT"} {
		if strings.Contains(upper, kw) {
			return true
		}
	}
	tokens := strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, tok := range tokens {
		if len(tok) >= 4 && len(tok) <= 6 && levenshtein(tok, "COMBO") <= 1 {
			return true
		}
		if len(tok) >= 6 && len(tok) <= 8 && levenshtein(tok, "PERFECT") <= 1 {
			return true
		}
		if len(tok) >= 4 && len(tok) <= 6 && levenshtein(tok, "GREAT") <= 1 {
			return true
		}
	}
	return false
}

func cleanSongTitle(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	title := strings.Join(fields, " ")
	runes := []rune(title)
	if len(runes) > 120 {
		title = string(runes[:120])
	}
	return title
}

// normalizePIUDigits maps OCR lookalikes from PIU's square display font into ASCII digits
// (including open-top '4' -> 'U', 'G' -> '6', and 'q'/'g' -> '9').
func normalizePIUDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			b.WriteRune(r)
		case 'O', 'o':
			b.WriteByte('0')
		case 'I', 'i', 'l', 'L':
			b.WriteByte('1')
		case 'Z', 'z':
			b.WriteByte('2')
		case 'U', 'u':
			b.WriteByte('4')
		case 'S', 's':
			b.WriteByte('5')
		case 'G':
			b.WriteByte('6')
		case 'B', 'b':
			b.WriteByte('8')
		case 'q', 'g':
			b.WriteByte('9')
		}
	}
	return b.String()
}

func parsePIUScore(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	// Strip anything after a newline or personal-best delta marker (+/-) so "+722,270" never leaks in.
	if idx := strings.IndexAny(s, "\r\n+-"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	digits := normalizePIUDigits(s)
	if digits == "" {
		return 0
	}
	if len(digits) > 7 {
		digits = digits[:7]
	}
	val, err := strconv.Atoi(digits)
	// Fewer than 6 significant digits almost always means OCR dropped one (985400
	// read as 95400), so report no score rather than a wrong one.
	if err != nil || val < 100_000 || val > 1_000_000 {
		return 0
	}
	return val
}

// maxDebugFrameBytes keeps the Test Detection result under the server's 500 KiB limit.
const maxDebugFrameBytes = 440 << 10

// encodeDebugFrame returns the frame as a JPEG data URL, lowering quality until it fits.
func encodeDebugFrame(frame image.Image) string {
	for quality := 90; quality >= 20; quality -= 10 {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, frame, &jpeg.Options{Quality: quality}); err != nil {
			return ""
		}
		dataURL := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
		if len(dataURL) <= maxDebugFrameBytes {
			return dataURL
		}
	}
	return ""
}

// thresholdWhiteTextForOCR keeps only bright neutral pixels as black ink on white.
func thresholdWhiteTextForOCR(src image.Image) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewGray(image.Rect(0, 0, 1, 1))
	}
	gray := make([]uint8, sw*sh)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			if min(r, g, bl)>>8 < 160 {
				gray[y*sw+x] = 255
			}
		}
	}
	return bilinearUpscaleWithBorder(gray, sw, sh, 3, 28)
}

// parsePIUChart parses a PIU Phoenix 2 chart badge OCR string (e.g. "SINGLE 21", "DOUBLE 18", "1U", "1 4")
// into compact form ("S21", "D18", "CO-OP"). If the mode word is missed, it falls back to the badge hue
// (red = S, green = D, yellow/amber = CO-OP).
func parsePIUChart(raw string, badgeCrop image.Image) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	mode := ""
	switch {
	case strings.Contains(upper, "CO-OP") || strings.Contains(upper, "COOP") || strings.Contains(upper, "CO OP"):
		mode = "CO-OP"
	case strings.Contains(upper, "DOUBLE") || strings.Contains(upper, "DBL"):
		mode = "D"
	case strings.Contains(upper, "SINGLE") || strings.Contains(upper, "SGL"):
		mode = "S"
	}

	level := 0
	// Strip mode words and whitespace so spaced digits like "1 4" parse cleanly as "14".
	levelSrc := upper
	for _, word := range []string{"SINGLE", "DOUBLE", "CO-OP", "COOP", "CO OP", "DBL", "SGL"} {
		levelSrc = strings.ReplaceAll(levelSrc, word, " ")
	}
	levelSrc = strings.Join(strings.Fields(levelSrc), "")
	for _, m := range chartLevelRe.FindAllString(levelSrc, -1) {
		norm := normalizePIUDigits(m)
		if len(norm) == 0 || len(norm) != len(m) {
			continue
		}
		if v, err := strconv.Atoi(norm); err == nil && v >= 1 && v <= 28 {
			level = v
			break
		}
	}

	if mode == "" && badgeCrop != nil {
		mode = detectChartBadgeColorMode(badgeCrop)
	}
	if mode == "CO-OP" {
		return "CO-OP"
	}
	if mode != "" && level > 0 {
		return mode + strconv.Itoa(level)
	}
	return ""
}

func classifyBadgePixel(r8, g8, b8 int) (isRed, isGreen, isYellow bool) {
	if r8 > 130 && g8 < 95 && b8 < 95 && r8-g8 > 50 {
		return true, false, false
	}
	if g8 > 110 && r8 < 115 && b8 < 115 && g8-r8 > 28 && g8-b8 > 22 {
		return false, true, false
	}
	if r8 > 155 && g8 > 135 && b8 < 85 {
		return false, false, true
	}
	return false, false, false
}

// isolateChartLevelCrop locates the colored badge circle (red/green/yellow) and crops
// strictly the bold inner level digits, avoiding the metallic rim and curved mode text.
func isolateChartLevelCrop(badgeCrop image.Image) image.Image {
	if badgeCrop == nil {
		return nil
	}
	b := badgeCrop.Bounds()
	r := chartLevelRect(badgeCrop)
	if r.Dx() == b.Dx() && r.Dy() == b.Dy() {
		return badgeCrop
	}
	out := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			out.Set(x-r.Min.X, y-r.Min.Y, badgeCrop.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return out
}

// chartLevelRect returns the level-digit area relative to the badge crop's origin,
// or the whole crop when no colored badge is found.
func chartLevelRect(badgeCrop image.Image) image.Rectangle {
	b := badgeCrop.Bounds()
	w := b.Dx()
	h := b.Dy()
	whole := image.Rect(0, 0, w, h)
	if w < 16 || h < 16 {
		return whole
	}
	bx0, by0 := w, h
	bx1, by1 := -1, -1
	count := 0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, _ := badgeCrop.At(b.Min.X+x, b.Min.Y+y).RGBA()
			isR, isG, isY := classifyBadgePixel(int(r>>8), int(g>>8), int(bl>>8))
			if isR || isG || isY {
				count++
				if x < bx0 {
					bx0 = x
				}
				if x > bx1 {
					bx1 = x
				}
				if y < by0 {
					by0 = y
				}
				if y > by1 {
					by1 = y
				}
			}
		}
	}
	if count < 12 || bx1 <= bx0 || by1 <= by0 {
		return whole
	}
	bw := float64(bx1 - bx0 + 1)
	bh := float64(by1 - by0 + 1)
	cx0 := max(0, bx0+int(bw*0.14))
	cx1 := min(w, bx0+int(bw*0.88))
	cy0 := max(0, by0+int(bh*0.30))
	cy1 := min(h, by0+int(bh*0.82))
	if cx1-cx0 < 12 || cy1-cy0 < 12 {
		return whole
	}
	return image.Rect(cx0, cy0, cx1, cy1)
}

func detectChartBadgeColorMode(img image.Image) string {
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return ""
	}
	var red, green, yellow int
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			isR, isG, isY := classifyBadgePixel(int(r>>8), int(g>>8), int(bl>>8))
			if isR {
				red++
			} else if isG {
				green++
			} else if isY {
				yellow++
			}
		}
	}
	total := b.Dx() * b.Dy()
	minPixels := max(8, total/12)
	if red >= green && red >= yellow && red >= minPixels {
		return "S"
	}
	if green >= red && green >= yellow && green >= minPixels {
		return "D"
	}
	if yellow >= red && yellow >= green && yellow >= minPixels {
		return "CO-OP"
	}
	return ""
}

// isRivalBannerText matches "RIVAL" and single-edit OCR confusions such as R1VAL, RIUAL, RNAL, RIVAI, RIVA1.
func isRivalBannerText(raw string) bool {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if upper == "" {
		return false
	}
	if strings.Contains(upper, "RIVAL") {
		return true
	}
	tokens := strings.FieldsFunc(upper, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, tok := range tokens {
		if len(tok) < 4 || len(tok) > 6 {
			continue
		}
		if tok == "RNAL" || levenshtein(tok, "RIVAL") <= 1 {
			return true
		}
	}
	return false
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			ins := curr[j-1] + 1
			del := prev[j] + 1
			sub := prev[j-1] + cost
			m := ins
			if del < m {
				m = del
			}
			if sub < m {
				m = sub
			}
			curr[j] = m
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

// isVisualRivalBar detects the PIU Phoenix 2 RIVAL bar visually as a fallback when OCR
// misses the italicized white-on-black "RIVAL" label. It requires a white name plate
// so blank/all-black frames never trigger a false positive.
func isVisualRivalBar(bannerCrop, tagCrop, heartsCrop image.Image) bool {
	if bannerCrop == nil || tagCrop == nil || heartsCrop == nil {
		return false
	}
	_, tagBright, _ := regionColorStats(tagCrop, 0, 180)
	if tagBright < 0.25 {
		return false
	}
	bannerDark, _, _ := regionColorStats(bannerCrop, 30, 256)
	if bannerDark < 0.65 {
		return false
	}
	heartsDark, _, heartsRed := regionColorStats(heartsCrop, 40, 256)
	return heartsDark >= 0.80 && heartsRed < 0.01
}

func regionColorStats(img image.Image, darkMaxLuma, brightMinLuma int) (darkFrac, brightFrac, redFrac float64) {
	b := img.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, 0
	}
	total := w * h
	var dark, bright, red int
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			r8 := int(r >> 8)
			g8 := int(g >> 8)
			b8 := int(bl >> 8)
			luma := (299*r8 + 587*g8 + 114*b8) / 1000
			if luma < darkMaxLuma {
				dark++
			}
			if luma > brightMinLuma {
				bright++
			}
			if r8 > 140 && g8 < 60 && b8 < 60 {
				red++
			}
		}
	}
	inv := 1.0 / float64(total)
	return float64(dark) * inv, float64(bright) * inv, float64(red) * inv
}

func isNeutralWhitePixel(c color.Color) bool {
	r, g, b, _ := c.RGBA()
	r8 := int(r >> 8)
	g8 := int(g >> 8)
	b8 := int(b >> 8)
	if r8 <= 205 || g8 <= 205 || b8 <= 205 {
		return false
	}
	hi := max(r8, max(g8, b8))
	lo := min(r8, min(g8, b8))
	return (hi - lo) < 25
}

// isolateTagPlate trims the colored top banner border and dark angled side borders
// around the PIU Phoenix 2 white AMPass name plate, returning a clean grayscale image.
func isolateTagPlate(src image.Image) (*image.Gray, bool) {
	b := src.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w < 12 || h < 8 {
		return nil, false
	}

	whiteRowMin := -1
	whiteRowMax := -1
	for y := 0; y < h; y++ {
		white := 0
		for x := 0; x < w; x++ {
			if isNeutralWhitePixel(src.At(b.Min.X+x, b.Min.Y+y)) {
				white++
			}
		}
		if float64(white) > float64(w)*0.45 {
			if whiteRowMin < 0 {
				whiteRowMin = y
			}
			whiteRowMax = y
		}
	}
	if whiteRowMin < 0 || whiteRowMax-whiteRowMin+1 < 6 {
		return nil, false
	}

	ry0, ry1 := whiteRowMin, whiteRowMax
	nonWhiteRow := func(y int) bool {
		bad := 0
		for x := 0; x < w; x++ {
			if !isNeutralWhitePixel(src.At(b.Min.X+x, b.Min.Y+y)) {
				bad++
			}
		}
		return float64(bad) > float64(w)*0.40
	}
	for ry0 < ry1 && nonWhiteRow(ry0) {
		ry0++
	}
	for ry1 > ry0 && nonWhiteRow(ry1) {
		ry1--
	}
	if ry1-ry0+1 >= 16 {
		ry0++
		ry1--
	}
	if ry1-ry0+1 < 6 {
		return nil, false
	}

	rowSpan := ry1 - ry0 + 1
	isEdgeCol := func(x int) bool {
		white := 0
		for y := ry0; y <= ry1; y++ {
			if isNeutralWhitePixel(src.At(b.Min.X+x, b.Min.Y+y)) {
				white++
			}
		}
		return float64(white) < math.Max(1, float64(rowSpan)*0.45)
	}
	rx0 := 0
	for rx0 < w && isEdgeCol(rx0) {
		rx0++
	}
	rx1 := w - 1
	for rx1 > rx0 && isEdgeCol(rx1) {
		rx1--
	}
	cw := rx1 - rx0 + 1
	ch := ry1 - ry0 + 1
	if cw < 12 || ch < 6 {
		return nil, false
	}

	out := image.NewGray(image.Rect(0, 0, cw, ch))
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			r, g, bl, _ := src.At(b.Min.X+rx0+x, b.Min.Y+ry0+y).RGBA()
			luma := uint8((299*(r>>8) + 587*(g>>8) + 114*(bl>>8)) / 1000)
			out.SetGray(x, y, color.Gray{Y: luma})
		}
	}

	// Clear tiny outer border slivers touching the far left/right edges.
	edgePad := min(4, cw/8)
	for y := 0; y < ch; y++ {
		for x := 0; x < edgePad; x++ {
			out.SetGray(x, y, color.Gray{Y: 255})
			out.SetGray(cw-1-x, y, color.Gray{Y: 255})
		}
	}
	return out, true
}

// extractTagCodeCrop isolates the shorter right-hand #NNNN discriminator suffix
// inside a cleaned white AMPass tag plate so OCR can read it without the taller
// player name competing on the same line.
func extractTagCodeCrop(plate *image.Gray) *image.Gray {
	if plate == nil {
		return nil
	}
	b := plate.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w < 24 || h < 8 {
		return nil
	}

	type inkRun struct {
		x0, x1 int
		y0, y1 int
		h      int
	}
	const inkThresh = 210
	inkCols := make([]bool, w)
	for x := 0; x < w; x++ {
		dark := 0
		for y := 0; y < h; y++ {
			if plate.GrayAt(b.Min.X+x, b.Min.Y+y).Y < inkThresh {
				dark++
			}
		}
		inkCols[x] = dark >= 2
	}

	var runs []inkRun
	for i := 0; i < w; {
		if !inkCols[i] {
			i++
			continue
		}
		s := i
		for i < w && inkCols[i] {
			i++
		}
		minY, maxY := h, -1
		for x := s; x < i; x++ {
			for y := 0; y < h; y++ {
				if plate.GrayAt(b.Min.X+x, b.Min.Y+y).Y < inkThresh {
					if y < minY {
						minY = y
					}
					if y > maxY {
						maxY = y
					}
				}
			}
		}
		if maxY >= minY && (maxY-minY+1) >= 3 {
			runs = append(runs, inkRun{x0: s, x1: i, y0: minY, y1: maxY, h: maxY - minY + 1})
		}
	}
	if len(runs) < 2 {
		return nil
	}

	maxH := 0
	for _, r := range runs {
		if r.h > maxH {
			maxH = r.h
		}
	}
	split := len(runs)
	for idx := len(runs) - 1; idx >= 0; idx-- {
		if float64(runs[idx].h) <= float64(maxH)*0.84 {
			split = idx
		} else {
			break
		}
	}
	if split <= 0 || split >= len(runs) {
		return nil
	}

	cs := max(0, runs[split].x0-2)
	ce := min(w, runs[len(runs)-1].x1+2)
	cty := h
	cby := 0
	for _, r := range runs[split:] {
		if r.y0 < cty {
			cty = r.y0
		}
		if r.y1 > cby {
			cby = r.y1
		}
	}
	cty = max(0, cty-2)
	cby = min(h, cby+2)
	if ce-cs < 12 || cby-cty < 6 {
		return nil
	}

	out := image.NewGray(image.Rect(0, 0, ce-cs, cby-cty))
	for y := cty; y < cby; y++ {
		for x := cs; x < ce; x++ {
			out.SetGray(x-cs, y-cty, plate.GrayAt(b.Min.X+x, b.Min.Y+y))
		}
	}
	return out
}

// enhanceGrayForOCR stretches contrast between the darkest ink and the 88th-percentile
// white background, applies a gentle gamma curve to darken thin gray characters without
// clipping anti-aliased loops, upscales with bilinear interpolation, and adds a white border.
func enhanceGrayForOCR(src *image.Gray, scale int, gamma float64, pad int) image.Image {
	b := src.Bounds()
	sw := b.Dx()
	sh := b.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewGray(image.Rect(0, 0, 1, 1))
	}
	vals := make([]uint8, 0, sw*sh)
	raw := make([]uint8, sw*sh)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			v := src.GrayAt(b.Min.X+x, b.Min.Y+y).Y
			raw[y*sw+x] = v
			vals = append(vals, v)
		}
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	lo := float64(vals[0])
	hiIdx := int(float64(len(vals)-1) * 0.88)
	hi := float64(vals[hiIdx])
	if hi <= lo+10 {
		lo = 0
		hi = 255
	}

	gray := make([]uint8, sw*sh)
	invSpan := 1.0 / (hi - lo)
	for i, v := range raw {
		norm := (float64(v) - lo) * invSpan
		if norm < 0 {
			norm = 0
		} else if norm > 1 {
			norm = 1
		}
		if gamma > 0 && gamma != 1 {
			norm = math.Pow(norm, gamma)
		}
		gray[i] = uint8(norm*255.0 + 0.5)
	}
	return bilinearUpscaleWithBorder(gray, sw, sh, scale, pad)
}

func cropNormalized(src image.Image, spec RegionSpec) image.Image {
	b := src.Bounds()
	w := b.Dx()
	h := b.Dy()
	if w <= 0 || h <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 1, 1))
	}
	x0 := b.Min.X + int(spec.X*float64(w))
	y0 := b.Min.Y + int(spec.Y*float64(h))
	x1 := b.Min.X + int((spec.X+spec.W)*float64(w))
	y1 := b.Min.Y + int((spec.Y+spec.H)*float64(h))
	if x0 < b.Min.X {
		x0 = b.Min.X
	}
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if x1 > b.Max.X {
		x1 = b.Max.X
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	if x1 <= x0 {
		x1 = min(b.Max.X, x0+1)
	}
	if y1 <= y0 {
		y1 = min(b.Max.Y, y0+1)
	}
	out := image.NewRGBA(image.Rect(0, 0, x1-x0, y1-y0))
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			out.Set(x-x0, y-y0, src.At(x, y))
		}
	}
	return out
}

// preprocessForOCR converts to BT.601 grayscale with contrast stretching, optionally
// inverts predominantly dark banners so white-on-black text becomes black-on-white,
// upscales 3x with bilinear interpolation, and adds a 24px white quiet-zone border.
func preprocessForOCR(src image.Image, autoInvertDarkBG bool) image.Image {
	b := src.Bounds()
	sw := b.Dx()
	sh := b.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewGray(image.Rect(0, 0, 1, 1))
	}
	gray := make([]uint8, sw*sh)
	minV := uint8(255)
	maxV := uint8(0)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			// BT.601 luma in 0..255
			luma := uint8((299*(r>>8) + 587*(g>>8) + 114*(bl>>8)) / 1000)
			gray[y*sw+x] = luma
			if luma < minV {
				minV = luma
			}
			if luma > maxV {
				maxV = luma
			}
		}
	}
	span := float64(maxV - minV)
	if span > 1 {
		for i, v := range gray {
			scaled := (float64(v-minV) / span) * 255.0
			if scaled < 0 {
				scaled = 0
			} else if scaled > 255 {
				scaled = 255
			}
			gray[i] = uint8(scaled)
		}
	}

	if autoInvertDarkBG {
		var darkCount int
		for _, v := range gray {
			if v < 90 {
				darkCount++
			}
		}
		if darkCount*10 > len(gray)*6 {
			for i, v := range gray {
				gray[i] = 255 - v
			}
		}
	}

	return bilinearUpscaleWithBorder(gray, sw, sh, 3, 24)
}

// preprocessWhiteTextForOCR isolates white HUD text over dark or strongly colored
// backgrounds (such as glowing green Stage Result bars or red/green chart badges)
// by taking min(R,G,B), anchoring the background at the 50th percentile, and
// inverting so text becomes crisp dark ink on a pure white background.
func preprocessWhiteTextForOCR(src image.Image) image.Image {
	b := src.Bounds()
	sw := b.Dx()
	sh := b.Dy()
	if sw <= 0 || sh <= 0 {
		return image.NewGray(image.Rect(0, 0, 1, 1))
	}
	n := sw * sh
	raw := make([]uint8, n)
	sortedVals := make([]uint8, n)
	maxV := uint8(0)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			r8 := uint8(r >> 8)
			g8 := uint8(g >> 8)
			b8 := uint8(bl >> 8)
			w := r8
			if g8 < w {
				w = g8
			}
			if b8 < w {
				w = b8
			}
			idx := y*sw + x
			raw[idx] = w
			sortedVals[idx] = w
			if w > maxV {
				maxV = w
			}
		}
	}
	sort.Slice(sortedVals, func(i, j int) bool { return sortedVals[i] < sortedVals[j] })
	lo := float64(sortedVals[n/2])
	hi := float64(maxV)
	if hi < 180 {
		hi = 180
	}
	if hi <= lo+15 {
		lo = 0
		hi = 255
	}
	invSpan := 1.0 / (hi - lo)
	inv := make([]uint8, n)
	for i, v := range raw {
		t := (float64(v) - lo) * invSpan
		if t < 0 {
			t = 0
		} else if t > 1 {
			t = 1
		}
		inv[i] = uint8((1.0-t)*255.0 + 0.5)
	}
	scale := 3
	if sh >= 36 {
		scale = 2
	}
	return bilinearUpscaleWithBorder(inv, sw, sh, scale, 28)
}

func bilinearUpscaleWithBorder(gray []uint8, sw, sh, scale, pad int) image.Image {
	upW := sw * scale
	upH := sh * scale
	dst := image.NewGray(image.Rect(0, 0, upW+2*pad, upH+2*pad))
	for i := range dst.Pix {
		dst.Pix[i] = 255
	}
	fScale := float64(scale)
	for y := 0; y < upH; y++ {
		sy := (float64(y)+0.5)/fScale - 0.5
		if sy < 0 {
			sy = 0
		} else if sy > float64(sh-1) {
			sy = float64(sh - 1)
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		for x := 0; x < upW; x++ {
			sx := (float64(x)+0.5)/fScale - 0.5
			if sx < 0 {
				sx = 0
			} else if sx > float64(sw-1) {
				sx = float64(sw - 1)
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)

			p00 := float64(gray[y0*sw+x0])
			p10 := float64(gray[y0*sw+x1])
			p01 := float64(gray[y1*sw+x0])
			p11 := float64(gray[y1*sw+x1])
			top := p00 + (p10-p00)*fx
			bot := p01 + (p11-p01)*fx
			val := top + (bot-top)*fy
			if val < 0 {
				val = 0
			} else if val > 255 {
				val = 255
			}
			dst.SetGray(x+pad, y+pad, color.Gray{Y: uint8(val + 0.5)})
		}
	}
	return dst
}
