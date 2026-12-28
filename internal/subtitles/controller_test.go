package subtitles

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTracksManagerAddSelectRemove(t *testing.T) {
	m := NewTracksManager()
	var added, removed, selected []string
	m.SetTrackListeners(
		func(tr *Track) { added = append(added, tr.Identifier) },
		func(tr *Track) { removed = append(removed, tr.Identifier) },
		func(tr *Track) {
			if tr == nil {
				selected = append(selected, "<nil>")
			} else {
				selected = append(selected, tr.Identifier)
			}
		},
	)
	m.AddTrack("t1", &Track{Type: TrackTypeExternal, Language: "en", Format: "srt", Supported: true})
	m.AddTrack("t2", &Track{Type: TrackTypeInternal, Language: "fr", Format: "ass", Supported: true, Track: "subtitle:2"})
	if len(added) != 2 {
		t.Fatalf("added = %v", added)
	}
	if got := len(m.Tracks()); got != 2 {
		t.Fatalf("tracks = %d", got)
	}
	m.SelectTrack("t1")
	if got := m.SelectedTrack(); got == nil || got.Identifier != "t1" {
		t.Fatalf("selected = %v", got)
	}
	m.RemoveTrack("t2")
	if got := len(m.Tracks()); got != 1 {
		t.Fatalf("tracks after remove = %d", got)
	}
	if got := m.TrackByID("t2"); got != nil {
		t.Fatalf("t2 still present")
	}
	m.SelectTrack("")
	if got := m.SelectedTrack(); got != nil {
		t.Fatalf("selected after clear = %v", got)
	}
	if len(added) != 2 || len(removed) != 1 || len(selected) != 2 || selected[1] != "<nil>" {
		t.Fatalf("events: added=%v removed=%v selected=%v", added, removed, selected)
	}
	// Lock blocks mutations.
	m.Lock()
	m.AddTrack("t3", &Track{Type: TrackTypeExternal})
	if got := m.TrackByID("t3"); got != nil {
		t.Fatalf("locked manager accepted a track")
	}
	m.Unlock()
	m.AddTrack("t3", &Track{Type: TrackTypeExternal})
	if got := m.TrackByID("t3"); got == nil {
		t.Fatalf("unlocked manager rejected a track")
	}
}

func TestTracksManagerSetMediaSource(t *testing.T) {
	m := NewTracksManager()
	m.SetMediaSource([]InternalTrack{
		{Identifier: "s1", Language: "en", Format: "srt", Supported: true},
		{Identifier: "s2", Language: "fr", Format: "ass", Supported: false},
	})
	tracks := m.Tracks()
	if len(tracks) != 2 {
		t.Fatalf("tracks = %d", len(tracks))
	}
	if tracks[0].Type != TrackTypeInternal {
		t.Fatalf("type = %q", tracks[0].Type)
	}
	// Replacing the media source removes the old internal tracks.
	m.SetMediaSource([]InternalTrack{{Identifier: "s3", Language: "es", Format: "vtt", Supported: true}})
	if got := m.TrackByID("s1"); got != nil {
		t.Fatalf("stale internal track")
	}
	if got := m.TrackByID("s3"); got == nil {
		t.Fatalf("new internal track missing")
	}
}

func TestTracksManagerExternalAndRemote(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.en.srt")
	if err := os.WriteFile(path, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n\n2\n00:00:03,000 --> 00:00:04,000\nBye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewTracksManager()
	id, err := m.AddExternalSubtitleFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tr := m.TrackByID(id)
	if tr == nil || tr.Type != TrackTypeExternal || tr.Language != "en" || tr.Format != "srt" {
		t.Fatalf("external track = %+v", tr)
	}
	if tr.Description != "movie.en.srt" {
		t.Fatalf("description = %q", tr.Description)
	}
	m.AddRemoteTracks([]RemoteSubtitle{{
		VideoName: "Show", VideoType: "episode", Season: "1", Episode: "2",
		Language: "en", Format: "srt", MatchedBy: "tag", URL: "http://x/y.zip",
	}})
	found := false
	for _, tr := range m.Tracks() {
		if tr.Type == TrackTypeRemote {
			found = true
			if tr.Description != "Show S1 E2" {
				t.Fatalf("remote description = %q", tr.Description)
			}
		}
	}
	if !found {
		t.Fatalf("remote track missing")
	}
}

func TestCastTracks(t *testing.T) {
	m := NewTracksManager()
	m.SetMediaSource([]InternalTrack{
		{Identifier: "s1", Language: "en", Format: "srt", Supported: true},
		{Identifier: "s2", Language: "fr", Format: "ass", Supported: true},
		{Identifier: "s3", Language: "de", Format: "srt", Supported: false}, // unsupported
	})
	m.AddTrack("e1", &Track{Type: TrackTypeExternal, Language: "es", Format: "srt", Supported: true})
	tracks := m.CastTracks(func(t *Track) string {
		return "http://127.0.0.1:5557/sess/subtitles?identifier=" + t.Identifier
	})
	if len(tracks) != 3 {
		t.Fatalf("cast tracks = %d", len(tracks))
	}
	for i, ct := range tracks {
		if ct.TrackID != i+1 || ct.Type != "TEXT" || ct.Subtype != "subtitles" ||
			ct.TrackContentType != "text/vtt" || ct.Language == "" {
			t.Fatalf("cast track %d = %+v", i, ct)
		}
	}
	// A track without a content ID is skipped.
	tracks = m.CastTracks(func(t *Track) string { return "" })
	if len(tracks) != 0 {
		t.Fatalf("cast tracks without urls = %d", len(tracks))
	}
}

func TestRenderTrack(t *testing.T) {
	m := NewTracksManager()
	m.AddTrack("x", &Track{Type: TrackTypeExternal, Format: "srt", Supported: true})
	tr := m.TrackByID("x")
	out, err := RenderTrack(tr, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n\n2\n00:00:03,000 --> 00:00:04,000\nBye\n"), DefaultEncoding, nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "WEBVTT\n\n\n00:00:01.000 --> 00:00:03.000\nHi\n\n\n00:00:03.000 --> 00:00:04.000\nBye\n\n" {
		t.Fatalf("render = %q", out)
	}
	// Offset shifts the cue.
	out, err = RenderTrack(tr, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n\n2\n00:00:03,000 --> 00:00:04,000\nBye\n"), DefaultEncoding, nil, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "WEBVTT\n\n\n00:00:02.000 --> 00:00:04.000\nHi\n\n\n00:00:04.000 --> 00:00:05.000\nBye\n\n" {
		t.Fatalf("render offset = %q", out)
	}
	// Unknown track renders the empty WebVTT fallback.
	out, err = RenderTrack(nil, nil, DefaultEncoding, nil, 0, 0)
	if err != nil || string(out) != "WEBVTT\n\n" {
		t.Fatalf("nil render = %q, %v", out, err)
	}
}

func TestRenderTrackFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub.en.ass")
	if err := os.WriteFile(path, []byte("[Script Info]\nPlayResX: 640\nPlayResY: 480\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := RenderTrackFile(path, DefaultEncoding, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "WEBVTT\n\n\n0:00:01.000 --> 0:00:02.000 align:middle position:50% line:98%\nHi\n\n"
	if string(out) != want {
		t.Fatalf("render file = %q, want %q", out, want)
	}
}

func TestGetLanguagesPaths(t *testing.T) {
	langs, err := GetLanguages("/tmp/movie.es.srt")
	if err != nil {
		t.Fatal(err)
	}
	if len(langs) != 1 || langs[0] != "es" {
		t.Fatalf("langs = %v", langs)
	}
	// SAMI content detection.
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.smi")
	in := "<SAMI>\n<HEAD><STYLE TYPE=\"text/css\">\nP.ENCC { name: ENCC; lang: en-US; sami_type: CC; }\n</STYLE></HEAD>\n<BODY>\n<SYNC Start=1000><P Class=ENCC>English</P></SYNC>\n</BODY>\n</SAMI>\n"
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	langs, err = GetLanguages(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(langs) != 1 || langs[0] != "en" {
		t.Fatalf("sami langs = %v", langs)
	}
}

// TestAutoSelectPreferredLanguage: the auto-subtitle pick at load (refs #4).
// With an en and an es sidecar attached, SelectFirst(preferred) must pick the
// preferred-language supported track, and both files must attach as one
// supported external track each.
func TestAutoSelectPreferredLanguage(t *testing.T) {
	dir := t.TempDir()
	en := filepath.Join(dir, "Movie.en.srt")
	es := filepath.Join(dir, "Movie.es.srt")
	for _, p := range []string{en, es} {
		if err := os.WriteFile(p, []byte("1\n00:00:01,000 --> 00:00:03,000\nHi\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := NewTracksManager()
	idEn, err := m.AddExternalSubtitleFile(en)
	if err != nil {
		t.Fatal(err)
	}
	idEs, err := m.AddExternalSubtitleFile(es)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{idEn, idEs} {
		tr := m.TrackByID(id)
		if tr == nil || tr.Type != TrackTypeExternal || !tr.Supported {
			t.Fatalf("track %s = %+v, want supported external", id, tr)
		}
	}
	m.SelectFirst("en")
	if got := m.SelectedTrack(); got == nil || got.Identifier != idEn {
		t.Fatalf("SelectFirst(en) selected %+v, want the en track", got)
	}
	m.SelectTrack(idEs) // manual switch, then a new SelectFirst must respect it
	m.SelectFirst("en")
	if got := m.SelectedTrack(); got == nil || got.Identifier != idEs {
		t.Fatalf("SelectFirst must not override a manual selection, got %+v", got)
	}
}

// TestSelectFirstMatchesAcrossISOForms: the preferred-language auto-pick must
// tolerate the ISO 639-1/639-2 split. Embedded tracks report a 3-letter code
// ("eng"/"spa") from ffprobe, while the preferred-language default is 2-letter
// ("en"). SelectFirst("en") must still pick the English track over the Spanish
// one - without the language-table normalisation the raw compare misses and the
// pick would fall to whichever track map iteration happened to yield first.
func TestSelectFirstMatchesAcrossISOForms(t *testing.T) {
	m := NewTracksManager()
	m.SetMediaSource([]InternalTrack{
		{Identifier: "spa", Language: "spa", Format: "srt", Supported: true},
		{Identifier: "eng", Language: "eng", Format: "srt", Supported: true},
	})
	m.SelectFirst("en")
	if got := m.SelectedTrack(); got == nil || got.Language != "eng" {
		t.Fatalf("SelectFirst(en) selected %+v, want the eng (English) track", got)
	}
}

// TestSameLanguage covers the ISO-form-tolerant comparison used by SelectFirst:
// 2-letter vs 3-letter of the same language match (including the 639-2 B/T
// variants like fre/fra), different languages do not, and codes outside the
// table fall back to a direct case-insensitive comparison.
func TestSameLanguage(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"en", "eng", true},
		{"eng", "en", true},
		{"en", "EN", true},
		{"fr", "fre", true},
		{"fre", "fra", true}, // both French, 639-2/B vs 639-2/T
		{"en", "spa", false},
		{"eng", "spa", false},
		{"", "en", false},
		{"zz", "en", false}, // unknown code, no table match
		{"zz", "zz", true},  // unknown but identical -> raw EqualFold
	}
	for _, c := range cases {
		if got := sameLanguage(c.a, c.b); got != c.want {
			t.Errorf("sameLanguage(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
