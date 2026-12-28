package library

import "testing"

// sanitizeEpisodeTitle table (issue #35): junk release/source/format/group
// tokens that the frozen filename scraper surfaces as titles must be stripped;
// genuine episode titles must be kept untouched.
func TestSanitizeEpisodeTitle(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		// Streaming-source tags reclassified as title (the ATVP case).
		{"Atvp", ""},
		{"ATVP", ""},
		{"Amzn", ""},
		{"Pmtp", ""},
		{"Dsnp", ""},
		{"Nf", ""},
		{"Hulu", ""},
		{"Max", ""},
		{"Ip", ""},
		{"Stan", ""},
		{"Hmax", ""},
		{"Roku", ""},
		{"Crav", ""},
		{"Hbo", ""},
		// Format / codec / quality tags.
		{"2160p", ""},
		{"4k", ""},
		{"Ddp5.1", ""},
		{"Ddp 5.1", ""},
		{"Hdr", ""},
		{"Hdr10", ""},
		{"Dv", ""},
		{"Web", ""},
		{"Web Rip", ""},
		{"X264", ""},
		// Release-group tokens.
		{"Edith", ""},
		{"EDITH", ""},
		{"Successfulcrab", ""},
		{"Tgx", ""},
		{"Eztvx To", ""}, // from "EZTVx.to"
		{"[TGx]", ""},
		{"[EZTVx.to]", ""},
		// Trailing release-group on a real title (dash-joined by the scraper).
		{"The Real Episode-Edith", "The Real Episode"},
		{"The Real Episode-EDITH", "The Real Episode"},
		{"The Real Episode-SuccessfulCrab", "The Real Episode"},
		{"The Real Episode-TGx", "The Real Episode"},
		{"The Real Episode-[TGx]", "The Real Episode"},
		// Real episode titles must survive.
		{"Pilot", "Pilot"},
		{"Felina", "Felina"},
		{"The Red Serpent", "The Red Serpent"},
		{"The One Where Monica Gets a Roommate", "The One Where Monica Gets a Roommate"},
		{"The Beginning", "The Beginning"},
		{"Middle Ground", "Middle Ground"},
		{"Cobra Kai", "Cobra Kai"},
		{"The End", "The End"},
		{"Series Finale", "Series Finale"},
		{"Part 2", "Part 2"},
		{"High Society", "High Society"},
		{"The X Files", "The X Files"},
		{"Show Me", "Show Me"},
		{"Episode 10", "Episode 10"},
		// Leading codec/resolution token = release-name fragment (issue #35):
		// the title-cased "X265-Elite" form that used to leak into the UI as
		// "Episode NN: X265-Elite" (the scraper title-cases "x265-ELiTE" before
		// sanitizing, hiding the release-group shape, so the leading tag is the
		// only tell).
		{"X265-Elite", ""},
		{"X264-Group", ""},
		{"H264-Edith", ""},
		{"H265-NTb", ""},
		{"Hevc-Group", ""},
		{"1080p WEB", ""},
		{"1080p-Elite", ""},
		{"720p-Group", ""},
		// ...but the leading check is limited to UNAMBIGUOUS codec/resolution
		// tokens, so real titles that merely start with a word must survive.
		{"HQ Trivia", "HQ Trivia"},
		{"Web of Lies", "Web of Lies"},
		{"Cobra-Kai", "Cobra-Kai"},
		{"Spider-Man", "Spider-Man"},
	}
	for _, tt := range tests {
		if got := sanitizeEpisodeTitle(tt.in); got != tt.want {
			t.Errorf("sanitizeEpisodeTitle(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// junkKey normalization spot-checks (the denylist keys).
func TestJunkKey(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Atvp", "atvp"},
		{"Eztvx To", "eztvx.to"},
		{"Ddp 5.1", "ddp.5.1"},
		{"WEB-DL", "web.dl"},
		{"2160p", "2160p"},
		{"The Red Serpent", "the.red.serpent"},
		{"--Max--", "max"},
	}
	for _, tt := range tests {
		if got := junkKey(tt.in); got != tt.want {
			t.Errorf("junkKey(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
