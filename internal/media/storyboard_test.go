package media

import "testing"

func TestComputeStoryboardGrid(t *testing.T) {
	tests := []struct {
		name       string
		duration   float64
		wantFrames int
		wantCols   int
		wantRows   int
	}{
		{"zero duration", 0, 1, SpriteCols, 1},
		{"negative duration", -30, 1, SpriteCols, 1},
		{"very short", 2.4, 1, SpriteCols, 1},
		{"partial second row", 51, 11, SpriteCols, 2},
		{"exact 5 minutes", 300, 60, SpriteCols, 6},
		{"exact 15 minutes", 900, 180, SpriteCols, 18},
		{"over 15 minutes capped", 1500, 180, SpriteCols, 18},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			frames, cols, rows := ComputeStoryboardGrid(tc.duration)
			if frames != tc.wantFrames || cols != tc.wantCols || rows != tc.wantRows {
				t.Fatalf("ComputeStoryboardGrid(%.1f) = (%d, %d, %d), want (%d, %d, %d)",
					tc.duration, frames, cols, rows, tc.wantFrames, tc.wantCols, tc.wantRows)
			}
		})
	}
}
