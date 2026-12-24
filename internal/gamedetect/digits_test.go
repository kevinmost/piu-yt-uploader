package gamedetect

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"testing"
)

// paintDigits draws white seven-segment digits inside area (fractions of spec).
func paintDigits(img *image.RGBA, spec RegionSpec, area [4]float64, digits string) {
	b := cropNormalized(img, spec).Bounds()
	x0 := int(spec.X*1920) + int(area[0]*float64(b.Dx())) + 2
	y0 := int(spec.Y*1080) + int(area[1]*float64(b.Dy())) + 3
	h := int((area[3] - area[1]) * float64(b.Dy()) * 0.8)
	w := h * 4 / 5
	t := max(3, h/5)
	white := color.RGBA{255, 255, 255, 255}
	for _, d := range digits {
		if d == '1' {
			fillRect(img, x0, y0, x0+h/3, y0+h, white)
			x0 += h/3 + 4
			continue
		}
		var mask int
		for m, c := range segmentDigits {
			if c == byte(d) {
				mask = max(mask, m)
			}
		}
		for i, r := range []image.Rectangle{
			image.Rect(0, 0, w, t),
			image.Rect(w-t, 0, w, h/2+t/2),
			image.Rect(w-t, h/2-t/2, w, h),
			image.Rect(0, h-t, w, h),
			image.Rect(0, h/2-t/2, t, h),
			image.Rect(0, 0, t, h/2+t/2),
			image.Rect(0, h/2-t/2, w, h/2-t/2+t),
		} {
			if mask&(1<<i) != 0 {
				fillRect(img, x0+r.Min.X, y0+r.Min.Y, x0+r.Max.X, y0+r.Max.Y, white)
			}
		}
		x0 += w + 4
	}
}

func paintChart(img *image.RGBA, spec RegionSpec, c color.RGBA, level string) {
	fillSpec(img, spec, c)
	paintDigits(img, spec, chartLevelArea, level)
}

func TestReadPIUDigitsAllShapes(t *testing.T) {
	spec := RegionSpec{X: 0.1, Y: 0.1, W: 0.4, H: 0.06}
	for _, want := range []string{"123456", "89012", "1000000"} {
		img := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
		paintDigits(img, spec, [4]float64{0, 0, 1, 1}, want)
		if got := readPIUDigits(cropNormalized(img, spec)); got != want {
			t.Errorf("readPIUDigits = %q, want %q", got, want)
		}
	}
}

func TestParsePIUScoreRejectsPartialReads(t *testing.T) {
	for raw, want := range map[string]int{"": 0, "95400": 0, "095400": 0, "985400": 985400, "1000000": 1000000, "9081185": 0} {
		if got := parsePIUScore(raw); got != want {
			t.Errorf("parsePIUScore(%q) = %d, want %d", raw, got, want)
		}
	}
}

// Real level digits cut from the chart lists on captured Song Select frames.
func TestReadPIUDigitsRealLevels(t *testing.T) {
	for _, want := range []string{"09", "13", "17", "18", "21", "26"} {
		f, err := os.Open("testdata/level_" + want + ".png")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := readPIUDigits(img); got != want {
			t.Errorf("readPIUDigits = %q, want %q", got, want)
		}
	}
}

// Real pixels cut from a captured Stage Result frame.
func TestPIUStageResultRealDigits(t *testing.T) {
	load := func(path string) image.Image {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	frame := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
	paste := func(path string, x, y int) {
		img := load(path)
		draw.Draw(frame, img.Bounds().Add(image.Pt(x, y)), img, image.Point{}, draw.Src)
	}
	paste("testdata/badge_s24.png", 1182, 270)
	paste("testdata/score_908485.png", 1363, 408)

	det, _ := ForGame(GamePIUPhoenix2)
	res, err := det.Detect(context.Background(), frame, mockOCR{texts: map[string]string{
		"p2_tag":        "CHIVES #3632",
		"result_marker": "MAX COMBO",
	}}, false)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if res.Song == nil || len(res.Song.Players) != 1 {
		t.Fatalf("expected one song player, got %+v", res.Song)
	}
	if p := res.Song.Players[0]; p.Chart != "S24" || p.Score != 908485 {
		t.Fatalf("got chart=%q score=%d, want S24 908485", p.Chart, p.Score)
	}
}
