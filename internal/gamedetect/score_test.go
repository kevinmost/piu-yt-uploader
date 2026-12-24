package gamedetect

import "testing"

func TestFormatScoreShort(t *testing.T) {
	for score, want := range map[int]string{950904: "950k", 999940: "999k", 999999: "999k", 1000000: "PG"} {
		if got := FormatScoreShort(score); got != want {
			t.Errorf("FormatScoreShort(%d) = %q, want %q", score, got, want)
		}
	}
}
