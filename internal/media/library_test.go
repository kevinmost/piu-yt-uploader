package media

import "testing"

func TestIsVideoExt(t *testing.T) {
	tests := []struct {
		ext  string
		want bool
	}{
		{".mp4", true},
		{".MP4", true},
		{".mkv", true},
		{".Mkv", true},
		{".mov", true},
		{".webm", true},
		{".flv", true},
		{".ts", true},
		{".m4v", true},
		{".txt", false},
		{".jpg", false},
		{".mp3", false},
		{"mp4", false},
		{"", false},
	}

	for _, tc := range tests {
		if got := isVideoExt(tc.ext); got != tc.want {
			t.Errorf("isVideoExt(%q) = %v, want %v", tc.ext, got, tc.want)
		}
	}
}
