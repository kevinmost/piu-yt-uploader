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

// DebugRegion holds diagnostic information for one HUD region during Test Detection.
// X, Y, W and H are fractions of the captured frame.
type DebugRegion struct {
	Key     string  `json:"key"`
	Label   string  `json:"label"`
	OCRText string  `json:"ocr_text"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"w"`
	H       float64 `json:"h"`
}

// DetectedSongPlayer holds one non-rival player's chart and score detected on a Stage Result screen.
type DetectedSongPlayer struct {
	RawTag string `json:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty"`
	Chart  string `json:"chart,omitempty"`
	Score  int    `json:"score,omitempty"`
}

// DetectedSongResult holds song metadata detected from a single Stage Result screen.
type DetectedSongResult struct {
	Title   string               `json:"title,omitempty"`
	Players []DetectedSongPlayer `json:"players,omitempty"`
}

// DetectionResult contains normalized player tags and optional Stage Result song metadata detected in a single frame.
type DetectionResult struct {
	Tags          []string            `json:"tags"`
	P1Tag         string              `json:"p1_tag,omitempty"`
	P2Tag         string              `json:"p2_tag,omitempty"`
	IgnoredRivals []string            `json:"ignored_rivals,omitempty"`
	IsStageResult bool                `json:"is_stage_result,omitempty"`
	Song          *DetectedSongResult `json:"song,omitempty"`
	Regions       []DebugRegion       `json:"regions,omitempty"`
	FrameDataURL  string              `json:"frame_data_url,omitempty"`
}

// Detector inspects a raw game capture frame and extracts active player tags.
type Detector interface {
	ID() string
	DisplayName() string
	Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error)
}

var (
	gameTagRe       = regexp.MustCompile(`(?i)([A-Z0-9][A-Z0-9_.-]{0,15})\s*#\s*([0-9OILSBZ]{3,5})`)
	gameTagNoHashRe = regexp.MustCompile(`(?i)^\s*([A-Z0-9][A-Z0-9_.-]{0,15})\s+([0-9OILSBZ]{4})\s*$`)
	tagNameTokenRe  = regexp.MustCompile(`(?i)([A-Z0-9][A-Z0-9_.-]{0,15})`)
	tagCodeHashRe   = regexp.MustCompile(`(?i)#\s*([0-9OILSBZ](?:\s*[0-9OILSBZ]){2,4})`)

	reservedTagWords = map[string]struct{}{
		"FREE": {}, "PLAY": {}, "GUEST": {}, "INSERT": {}, "COIN": {},
		"PRESS": {}, "START": {}, "STAGE": {}, "SELECT": {}, "SONG": {},
		"RESULT": {}, "RIVAL": {},
	}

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

// extractTagWithFallback resolves an AMPass tag from a full tag-plate OCR read and an
// optional isolated #NNNN discriminator crop OCR read (used when OCR reads the larger
// player name cleanly but drops the smaller gray #NNNN suffix).
func extractTagWithFallback(fullText, codeText string) (tag string, usedCode bool) {
	if t := ExtractGameTag(fullText); t != "" {
		return t, false
	}
	if m := gameTagNoHashRe.FindStringSubmatch(strings.TrimSpace(fullText)); len(m) == 3 {
		name := strings.ToUpper(m[1])
		if isValidTagName(name) {
			if digits := normalizeOCRDigits(m[2]); digits != "" {
				return name + "#" + digits, false
			}
		}
	}
	if name := extractTagName(fullText); name != "" {
		if disc := extractTagDiscriminator(codeText); disc != "" {
			return name + "#" + disc, true
		}
	}
	return "", false
}

func isValidTagName(name string) bool {
	if name == "" {
		return false
	}
	if _, reserved := reservedTagWords[name]; reserved {
		return false
	}
	hasLetter := false
	for _, r := range name {
		if r >= 'A' && r <= 'Z' {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

func extractTagName(raw string) string {
	for _, m := range tagNameTokenRe.FindAllString(strings.TrimSpace(raw), -1) {
		up := strings.ToUpper(m)
		if isValidTagName(up) {
			return up
		}
	}
	return ""
}

func extractTagDiscriminator(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := tagCodeHashRe.FindStringSubmatch(s); len(m) == 2 {
		compact := strings.ReplaceAll(strings.ReplaceAll(m[1], " ", ""), "\t", "")
		if digits := normalizeOCRDigits(compact); len(digits) >= 3 && len(digits) <= 5 {
			return digits
		}
	}
	// Strip whitespace when OCR drops '#' or reads it as a single leading symbol.
	var b strings.Builder
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		b.WriteRune(r)
	}
	compact := b.String()
	if len(compact) == 4 {
		if digits := normalizeOCRDigits(compact); len(digits) == 4 {
			return digits
		}
	}
	if len(compact) == 5 {
		switch compact[0] {
		case '#', '+', '*', 't', 'T', 'f', 'F', 'H', 'h', '/', '|', 'I', 'l', '-', ':':
			if digits := normalizeOCRDigits(compact[1:]); len(digits) == 4 {
				return digits
			}
		}
	}
	return ""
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
