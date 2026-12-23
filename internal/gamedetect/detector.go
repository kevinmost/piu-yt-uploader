// Package gamedetect provides a pluggable framework for detecting active players
// (and future game metadata) directly from raw OBS capture source frames.
package gamedetect

import (
	"context"
	"errors"
	"image"
	"regexp"
	"sort"
	"strings"
)

// GamePIUPhoenix2 is the canonical game profile ID for Pump It Up Phoenix 2.
const GamePIUPhoenix2 = "piu_phoenix_2"

// ErrOCRUnavailable is returned when no local OCR backend is available on the host OS.
var ErrOCRUnavailable = errors.New("local OCR engine is not available on this platform")

// GameProfile describes a selectable game detection profile exposed to arcade admins.
type GameProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RegionSpec defines a normalized [0,1] rectangular crop box inside a capture source frame.
type RegionSpec struct {
	Key   string
	Label string
	X     float64
	Y     float64
	W     float64
	H     float64
}

// OCREngine extracts text from a batch of cropped images keyed by region identifier.
type OCREngine interface {
	RecognizeBatch(ctx context.Context, images map[string]image.Image) (map[string]string, error)
}

// DebugRegion holds diagnostic information for one cropped HUD region during Test Detection.
type DebugRegion struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	OCRText      string `json:"ocr_text"`
	ImageDataURL string `json:"image_data_url,omitempty"`
}

// DetectionResult contains normalized player tags detected in a single frame.
type DetectionResult struct {
	Tags          []string      `json:"tags"`
	IgnoredRivals []string      `json:"ignored_rivals,omitempty"`
	Regions       []DebugRegion `json:"regions,omitempty"`
}

// Detector inspects a raw game capture frame and extracts active player tags.
type Detector interface {
	ID() string
	DisplayName() string
	Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error)
}

var (
	gameTagRe = regexp.MustCompile(`(?i)([A-Z0-9][A-Z0-9_.-]{0,15})\s*#\s*([0-9OILSBZ]{3,5})`)

	registeredDetectors = map[string]Detector{
		GamePIUPhoenix2: piuPhoenix2Detector{},
	}
)

// SupportedGames returns the list of registered game detection profiles sorted by display name.
func SupportedGames() []GameProfile {
	out := make([]GameProfile, 0, len(registeredDetectors))
	for _, det := range registeredDetectors {
		out = append(out, GameProfile{ID: det.ID(), Name: det.DisplayName()})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// IsValidGameType reports whether id is empty (disabled) or matches a registered detector.
func IsValidGameType(id string) bool {
	s := strings.TrimSpace(strings.ToLower(id))
	if s == "" {
		return true
	}
	_, ok := registeredDetectors[s]
	return ok
}

// ForGame returns the detector registered for gameType.
func ForGame(gameType string) (Detector, bool) {
	det, ok := registeredDetectors[strings.TrimSpace(strings.ToLower(gameType))]
	return det, ok
}

// ExtractGameTag finds and normalizes the first AMPass-style tag (NAME#NNNN) in OCR text.
// Common OCR lookalikes in the numeric discriminator (O->0, I/l->1, Z->2, S->5, B->8)
// are corrected. Returns "" if no tag with a valid numeric discriminator is present.
func ExtractGameTag(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	m := gameTagRe.FindStringSubmatch(cleaned)
	if len(m) != 3 {
		return ""
	}
	digits := normalizeOCRDigits(m[2])
	if digits == "" {
		return ""
	}
	return strings.ToUpper(m[1]) + "#" + digits
}

func normalizeOCRDigits(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			b.WriteRune(r)
		case 'O', 'o':
			b.WriteByte('0')
		case 'I', 'i', 'l':
			b.WriteByte('1')
		case 'Z', 'z':
			b.WriteByte('2')
		case 'S', 's':
			b.WriteByte('5')
		case 'B', 'b':
			b.WriteByte('8')
		default:
			return ""
		}
	}
	return b.String()
}

// NormalizeGameTag trims and normalizes an admin-configured game tag.
// If it contains a #NNNN discriminator it is normalized to NAME#NNNN;
// otherwise the trimmed uppercase name is returned without spaces.
func NormalizeGameTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if extracted := ExtractGameTag(s); extracted != "" {
		return extracted
	}
	return strings.ToUpper(strings.ReplaceAll(s, " ", ""))
}

// TagsMatch reports whether an admin-configured game tag matches a detected tag.
// Matching is case-insensitive and ignores whitespace around '#'. If the configured
// tag omits '#NNNN', it matches the NAME prefix of the detected tag.
func TagsMatch(configured, detected string) bool {
	cfg := NormalizeGameTag(configured)
	det := NormalizeGameTag(detected)
	if cfg == "" || det == "" {
		return false
	}
	if cfg == det {
		return true
	}
	if !strings.Contains(cfg, "#") {
		if name, _, ok := strings.Cut(det, "#"); ok {
			return cfg == name
		}
	}
	return false
}
