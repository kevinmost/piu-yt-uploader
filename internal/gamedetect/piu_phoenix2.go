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
)

// piuPhoenix2Detector detects active P1/P2 AMPass tags on Pump It Up Phoenix 2
// Song Select and Play Result screens directly from the raw 16:9 capture source.
type piuPhoenix2Detector struct{}

var piuPhoenix2Regions = struct {
	P1Banner RegionSpec
	P1Tag    RegionSpec
	P2Banner RegionSpec
	P2Tag    RegionSpec
}{
	P1Banner: RegionSpec{Key: "p1_banner", Label: "P1 Title/Rival", X: 0.21, Y: 0.008, W: 0.255, H: 0.035},
	P1Tag:    RegionSpec{Key: "p1_tag", Label: "P1 AMPass", X: 0.21, Y: 0.041, W: 0.255, H: 0.033},
	P2Banner: RegionSpec{Key: "p2_banner", Label: "P2 Title/Rival", X: 0.535, Y: 0.008, W: 0.255, H: 0.035},
	P2Tag:    RegionSpec{Key: "p2_tag", Label: "P2 AMPass", X: 0.535, Y: 0.041, W: 0.255, H: 0.033},
}

func (piuPhoenix2Detector) ID() string          { return GamePIUPhoenix2 }
func (piuPhoenix2Detector) DisplayName() string { return "Pump It Up Phoenix 2" }

func (piuPhoenix2Detector) Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error) {
	if frame == nil || ocr == nil {
		return DetectionResult{}, nil
	}

	specs := []RegionSpec{
		piuPhoenix2Regions.P1Banner,
		piuPhoenix2Regions.P1Tag,
		piuPhoenix2Regions.P2Banner,
		piuPhoenix2Regions.P2Tag,
	}

	rawCrops := make(map[string]image.Image, len(specs))
	ocrCrops := make(map[string]image.Image, len(specs))
	for _, spec := range specs {
		cropped := cropNormalized(frame, spec)
		rawCrops[spec.Key] = cropped
		ocrCrops[spec.Key] = preprocessForOCR(cropped)
	}

	texts, err := ocr.RecognizeBatch(ctx, ocrCrops)
	if err != nil {
		return DetectionResult{}, err
	}

	tagSet := make(map[string]struct{}, 2)
	rivalSet := make(map[string]struct{}, 2)

	processSide := func(bannerKey, tagKey string) {
		bannerText := strings.ToUpper(strings.TrimSpace(texts[bannerKey]))
		tagText := strings.TrimSpace(texts[tagKey])
		tag := ExtractGameTag(tagText)
		if strings.Contains(bannerText, "RIVAL") {
			if tag != "" {
				rivalSet[tag] = struct{}{}
			}
			return
		}
		if tag != "" {
			tagSet[tag] = struct{}{}
		}
	}

	processSide(piuPhoenix2Regions.P1Banner.Key, piuPhoenix2Regions.P1Tag.Key)
	processSide(piuPhoenix2Regions.P2Banner.Key, piuPhoenix2Regions.P2Tag.Key)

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
		res.Regions = make([]DebugRegion, 0, len(specs))
		for _, spec := range specs {
			var dataURL string
			if img := rawCrops[spec.Key]; img != nil {
				var buf bytes.Buffer
				if encErr := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); encErr == nil {
					dataURL = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
				}
			}
			res.Regions = append(res.Regions, DebugRegion{
				Key:          spec.Key,
				Label:        spec.Label,
				OCRText:      strings.TrimSpace(texts[spec.Key]),
				ImageDataURL: dataURL,
			})
		}
	}
	return res, nil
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

// preprocessForOCR applies 2x nearest/bilinear-free upscale, grayscale conversion,
// and min/max contrast stretching to sharpen small HUD text for OCR.
func preprocessForOCR(src image.Image) image.Image {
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

	const scale = 2
	dst := image.NewGray(image.Rect(0, 0, sw*scale, sh*scale))
	for y := 0; y < sh*scale; y++ {
		sy := y / scale
		for x := 0; x < sw*scale; x++ {
			sx := x / scale
			dst.SetGray(x, y, color.Gray{Y: gray[sy*sw+sx]})
		}
	}
	return dst
}
