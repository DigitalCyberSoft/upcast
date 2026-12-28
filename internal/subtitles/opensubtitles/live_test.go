package opensubtitles

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/subtitles"
)

// TestLiveXMLRPC exercises the real api.opensubtitles.org XML-RPC endpoint. It
// is SKIPPED unless UPCAST_OS_LIVE=1 so it never runs in `go test ./...` (the
// task's "keep any live call out of the unit tests" rule) - it exists to
// reproduce the 2026 verification: anonymous LogIn + SearchSubtitles return
// real results (moviehash match), while the anonymous download returns the
// "Become OpenSubtitles VIP member" placeholder (real content needs an account
// or the REST key). Run with:
//
//	UPCAST_OS_LIVE=1 go test -run TestLiveXMLRPC -v ./internal/subtitles/opensubtitles/
func TestLiveXMLRPC(t *testing.T) {
	if os.Getenv("UPCAST_OS_LIVE") != "1" {
		t.Skip("live OpenSubtitles test skipped (set UPCAST_OS_LIVE=1 to run)")
	}
	p := New(Config{Enabled: true, UserAgent: "upcast v1", Languages: []string{"en"}})

	// Canonical OpenSubtitles sample: breakdance.avi.
	results, err := p.Search(context.Background(), SearchRequest{
		MovieHash:     0x8e245d9679d31e12,
		MovieByteSize: 12909756,
		Query:         "breakdance.avi",
	})
	if err != nil {
		t.Fatalf("live Search failed (endpoint may be down): %v", err)
	}
	t.Logf("live search returned %d results", len(results))
	if len(results) == 0 {
		t.Fatal("live search returned no results")
	}
	var hashMatch bool
	for i, r := range results {
		if i < 3 {
			t.Logf("  #%d matchedBy=%s lang=%s downloads=%d file=%q", i, r.MatchedBy, r.Language, r.Downloads, r.Filename)
		}
		if r.HashMatch {
			hashMatch = true
		}
	}
	if !hashMatch {
		t.Error("no moviehash match in live results")
	}

	// Download the top result and report what the anonymous flow yields.
	data, format, err := p.Download(context.Background(), results[0].ID)
	if err != nil {
		t.Fatalf("live Download failed: %v", err)
	}
	vtt, _ := subtitles.Convert(string(data), subtitles.Format(format), nil, subtitles.DefaultFPS)
	t.Logf("live download: %d bytes, format=%s", len(data), format)
	t.Logf("WebVTT head:\n%s", string(vtt))
	if strings.Contains(string(data), "VIP") {
		t.Logf("NOTE: anonymous download returned the VIP placeholder (expected in 2026 - real content needs an account or the REST key)")
	}
}
