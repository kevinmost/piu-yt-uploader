package gamedetect

import (
	"image"
	"sort"
	"strings"
)

// PIU's score and level digits are solid white, square, seven-segment style glyphs,
// so they are decoded from their strokes instead of being sent to general OCR.

// digitWhiteMin is the minimum of R, G and B for a pixel to count as digit ink. It
// excludes the dim leading zeros, colored backgrounds and the yellow score delta.
const digitWhiteMin = 170

// Segment bits: top, upper right, lower right, bottom, lower left, upper left, middle.
const (
	segA = 1 << iota
	segB
	segC
	segD
	segE
	segF
	segG
)

var segmentDigits = map[int]byte{
	segA | segB | segC | segD | segE | segF: '0',
	segA | segB | segD | segE | segG:        '2',
	segA | segB | segC | segD | segG:        '3',
	segB | segC | segF | segG:               '4',
	segA | segC | segD | segF | segG:        '5',
	segA | segC | segD | segE | segF | segG: '6',
	segC | segD | segE | segF | segG:        '6',
	// The "7" stem slants from the upper right down to the bottom center.
	segA | segB | segD:                             '7',
	segA | segB | segD | segG:                      '7',
	segA | segB | segC | segD | segE | segF | segG: '8',
	segA | segB | segC | segD | segF | segG:        '9',
	segA | segB | segC | segF | segG:               '9',
}

// segmentZones are the areas sampled for each segment, as fractions of a glyph's bounds,
// in the same order as the segment bits.
var segmentZones = [7][4]float64{
	{0.38, 0.00, 0.62, 0.14},
	{0.82, 0.20, 1.00, 0.36},
	{0.82, 0.64, 1.00, 0.80},
	{0.38, 0.86, 0.62, 1.00},
	{0.00, 0.64, 0.18, 0.80},
	{0.00, 0.20, 0.18, 0.36},
	{0.38, 0.43, 0.62, 0.57},
}

type glyph struct {
	bounds image.Rectangle
	pixels []image.Point
}

// readPIUDigits returns the digits in img from left to right. It returns "" if any
// digit-sized shape cannot be decoded, rather than returning a partial number.
func readPIUDigits(img image.Image) string {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return ""
	}
	ink := make([]bool, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			ink[y*w+x] = min(r, g, bl)>>8 >= digitWhiteMin
		}
	}

	seen := make([]bool, w*h)
	var glyphs []glyph
	tallest := 0
	for start := range ink {
		if !ink[start] || seen[start] {
			continue
		}
		seen[start] = true
		g := glyph{bounds: image.Rect(start%w, start/w, start%w+1, start/w+1)}
		stack := []int{start}
		for len(stack) > 0 {
			i := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			x, y := i%w, i/w
			g.pixels = append(g.pixels, image.Pt(x, y))
			g.bounds = g.bounds.Union(image.Rect(x, y, x+1, y+1))
			for _, n := range [4]image.Point{{x - 1, y}, {x + 1, y}, {x, y - 1}, {x, y + 1}} {
				j := n.Y*w + n.X
				if n.X >= 0 && n.X < w && n.Y >= 0 && n.Y < h && ink[j] && !seen[j] {
					seen[j] = true
					stack = append(stack, j)
				}
			}
		}
		// Anything much shorter than the box is noise or a label.
		if float64(g.bounds.Dy()) >= 0.55*float64(h) {
			glyphs = append(glyphs, g)
			tallest = max(tallest, g.bounds.Dy())
		}
	}
	sort.Slice(glyphs, func(i, j int) bool { return glyphs[i].bounds.Min.X < glyphs[j].bounds.Min.X })

	var out strings.Builder
	for _, g := range glyphs {
		if float64(g.bounds.Dy()) < 0.85*float64(tallest) {
			return ""
		}
		d, ok := decodeGlyph(g)
		if !ok {
			return ""
		}
		out.WriteByte(d)
	}
	return out.String()
}

func decodeGlyph(g glyph) (byte, bool) {
	gw, gh := g.bounds.Dx(), g.bounds.Dy()
	ratio := float64(gw) / float64(gh)
	// A "1" is much narrower than the other digits and mostly solid.
	if ratio < 0.6 {
		return '1', ratio >= 0.2 && float64(len(g.pixels)) >= 0.5*float64(gw*gh)
	}
	if ratio > 1.3 {
		return 0, false
	}
	set := make(map[image.Point]bool, len(g.pixels))
	for _, p := range g.pixels {
		set[p.Sub(g.bounds.Min)] = true
	}
	mask := 0
	for i, z := range segmentZones {
		var on, total int
		for y := int(z[1] * float64(gh)); y < int(z[3]*float64(gh)+0.5); y++ {
			for x := int(z[0] * float64(gw)); x < int(z[2]*float64(gw)+0.5); x++ {
				total++
				if set[image.Pt(x, y)] {
					on++
				}
			}
		}
		if total > 0 && on*2 > total {
			mask |= 1 << i
		}
	}
	d, ok := segmentDigits[mask]
	return d, ok
}
