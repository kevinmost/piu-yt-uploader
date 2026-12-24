package gamedetect

import "fmt"

// FormatScoreShort renders a positive score for titles: thousands rounded down
// ("950k"), or "PG" for a perfect game.
func FormatScoreShort(score int) string {
	if score >= 1_000_000 {
		return "PG"
	}
	return fmt.Sprintf("%dk", score/1000)
}
