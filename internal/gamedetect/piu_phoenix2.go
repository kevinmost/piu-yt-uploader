package gamedetect

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/jpeg"
	"sort"
	"strings"
	"unicode"
)

// piuPhoenix2Detector detects active P1/P2 AMPass tags on Pump It Up Phoenix 2
// Song Select and Play Result screens directly from the raw 16:9 capture source.
type piuPhoenix2Detector struct{}

var piuPhoenix2Regions = struct {
	P1Banner RegionSpec
	P1Tag    RegionSpec
	P1Hearts RegionSpec
	P2Banner RegionSpec
	P2Tag    RegionSpec
	P2Hearts RegionSpec
}{
	P1Banner: RegionSpec{Key: "p1_banner", Label: "P1 Title/Rival", X: 0.210, Y: 0.010, W: 0.255, H: 0.036},
	P1Tag:    RegionSpec{Key: "p1_tag", Label: "P1 AMPass", X: 0.210, Y: 0.045, W: 0.150, H: 0.032},
	P1Hearts: RegionSpec{Key: "p1_hearts", Label: "P1 Hearts", X: 0.360, Y: 0.048, W: 0.105, H: 0.025},
	P2Banner: RegionSpec{Key: "p2_banner", Label: "P2 Title/Rival", X: 0.535, Y: 0.010, W: 0.255, H: 0.036},
	P2Tag:    RegionSpec{Key: "p2_tag", Label: "P2 AMPass", X: 0.640, Y: 0.045, W: 0.150, H: 0.032},
	P2Hearts: RegionSpec{Key: "p2_hearts", Label: "P2 Hearts", X: 0.535, Y: 0.048, W: 0.105, H: 0.025},
}

func (piuPhoenix2Detector) ID() string          { return GamePIUPhoenix2 }
func (piuPhoenix2Detector) DisplayName() string { return "Pump It Up Phoenix 2" }

func (piuPhoenix2Detector) Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error) {
	if frame == nil || ocr == nil {
		return DetectionResult{}, nil
	}

	ocrSpecs := []struct {
		spec       RegionSpec
		autoInvert bool
	}{
		{spec: piuPhoenix2Regions.P1Banner, autoInvert: true},
		{spec: piuPhoenix2Regions.P1Tag, autoInvert: false},
		{spec: piuPhoenix2Regions.P2Banner, autoInvert: true},
		{spec: piuPhoenix2Regions.P2Tag, autoInvert: false},
	}

	rawCrops := make(map[string]image.Image, 6)
	ocrCrops := make(map[string]image.Image, len(ocrSpecs))
	for _, entry := range ocrSpecs {
		cropped := cropNormalized(frame, entry.spec)
		rawCrops[entry.spec.Key] = cropped
		ocrCrops[entry.spec.Key] = preprocessForOCR(cropped, entry.autoInvert)
	}
	rawCrops[piuPhoenix2Regions.P1Hearts.Key] = cropNormalized(frame, piuPhoenix2Regions.P1Hearts)
	rawCrops[piuPhoenix2Regions.P2Hearts.Key] = cropNormalized(frame, piuPhoenix2Regions.P2Hearts)

	texts, err := ocr.RecognizeBatch(ctx, ocrCrops)
	if err != nil {
		return DetectionResult{}, err
	}

	tagSet := make(map[string]struct{}, 2)
	rivalSet := make(map[string]struct{}, 2)
	bannerDebugNotes := make(map[string]string, 2)

	processSide := func(bannerKey, tagKey, heartsKey string) {
		bannerRaw := strings.TrimSpace(texts[bannerKey])
		tagText := strings.TrimSpace(texts[tagKey])
		tag := ExtractGameTag(tagText)
		ocrRival := isRivalBannerText(bannerRaw)
		visualRival := isVisualRivalBar(rawCrops[bannerKey], rawCrops[tagKey], rawCrops[heartsKey])
		if ocrRival || visualRival {
			if visualRival && !ocrRival {
				if bannerRaw == "" {
					bannerDebugNotes[bannerKey] = "[visual: RIVAL]"
				} else {
					bannerDebugNotes[bannerKey] = bannerRaw + " [visual: RIVAL]"
				}
			}
			if tag != "" {
				rivalSet[tag] = struct{}{}
			}
			return
		}
		if tag != "" {
			tagSet[tag] = struct{}{}
		}
	}

	processSide(piuPhoenix2Regions.P1Banner.Key, piuPhoenix2Regions.P1Tag.Key, piuPhoenix2Regions.P1Hearts.Key)
	processSide(piuPhoenix2Regions.P2Banner.Key, piuPhoenix2Regions.P2Tag.Key, piuPhoenix2Regions.P2Hearts.Key)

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
	if includeDebug {
		res.Regions = make([]DebugRegion, 0, len(ocrSpecs))
		for _, entry := range ocrSpecs {
			spec := entry.spec
			var dataURL string
			if img := rawCrops[spec.Key]; img != nil {
				var buf bytes.Buffer
				if encErr := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); encErr == nil {
					dataURL = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
				}
			}
			ocrText := strings.TrimSpace(texts[spec.Key])
			if note, ok := bannerDebugNotes[spec.Key]; ok {
				ocrText = note
			}
			res.Regions = append(res.Regions, DebugRegion{
				Key:          spec.Key,
				Label:        spec.Label,
				OCRText:      ocrText,
				ImageDataURL: dataURL,
			})
		}
	}
	return res, nil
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
// upscales 3x with bilinear interpolation, and adds a 16px white quiet-zone border.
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

	const scale = 3
	const pad = 16
	upW := sw * scale
	upH := sh * scale
	dst := image.NewGray(image.Rect(0, 0, upW+2*pad, upH+2*pad))
	for i := range dst.Pix {
		dst.Pix[i] = 255
	}
	for y := 0; y < upH; y++ {
		sy := (float64(y) + 0.5)/scale - 0.5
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
			sx := (float64(x) + 0.5)/scale - 0.5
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
