package library

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// fakeTitleProvider resolves canned episode titles (issue #35); it is the
// stand-in for the TMDB provider so tests never touch the network.
type fakeTitleProvider struct {
	titles map[string]string // key: "series|season|episode"
	calls  int
}

func (f *fakeTitleProvider) Resolve(_ context.Context, series string, season, episode int) (string, bool) {
	f.calls++
	t, ok := f.titles[fmt.Sprintf("%s|%d|%d", series, season, episode)]
	return t, ok
}

// waitForTitle polls the stored doc until its title matches want (the
// enrichment is async by design) or the deadline expires.
func (f *scannerFixture) waitForTitle(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d, ok := f.findDoc(path)
		if ok && d.GetString("title") == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("doc %s title never became %q (got %q)", path, want, f.titleOf(path))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *scannerFixture) titleOf(path string) string {
	if d, ok := f.findDoc(path); ok {
		return d.GetString("title")
	}
	return "<missing>"
}

// The ATVP file imports with a SANITIZED (empty) title, then the provider
// enriches it to the real episode title; the enriched doc is journaled as a
// CREATED change so sync clients see it.
func TestEnrichmentResolvesSanitizedTitle(t *testing.T) {
	f := newScannerFixture(t)
	if err := f.store.Devices().AddDevice("test-device"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Devices().SetDeviceNeedsRefresh("test-device", false); err != nil {
		t.Fatal(err)
	}
	f.library.SetTitleProvider(&fakeTitleProvider{
		titles: map[string]string{"Severance|2|1": "Hello, Ms. Cobel"},
	})

	atvp := f.writeFile("Severance.S02E01.ATVP.WEB-DL.1080p.mkv")
	f.scan()

	// The doc lands sanitized (junk title stripped, never "Atvp"). Enrichment
	// is async and the fake provider answers instantly, so it may already
	// have filled the real title in by now: either is fine, junk is not.
	if d, ok := f.findDoc(atvp); !ok {
		t.Fatal("doc missing")
	} else if got := d.GetString("title"); got != "" && got != "Hello, Ms. Cobel" {
		t.Fatalf("imported doc title = %q, want empty (sanitized) or the enriched title", got)
	}

	// Enrichment (async) fills in the real title from the fake provider.
	f.waitForTitle(t, atvp, "Hello, Ms. Cobel")

	// The enriched doc reaches the change journal as a CREATED entry.
	found := false
	for _, chg := range f.journal() {
		doc, ok := chg.Document.(map[string]interface{})
		if !ok {
			continue
		}
		path, _ := doc["path"].(string)
		title, _ := doc["title"].(string)
		if path == atvp && title == "Hello, Ms. Cobel" {
			found = true
		}
	}
	if !found {
		t.Fatalf("journal has no CREATED entry with the enriched title: %+v", f.journal())
	}
}

// With no provider installed (the default), show docs keep their sanitized
// empty title - the library makes no resolution calls at all.
func TestNoProviderMeansNoEnrichment(t *testing.T) {
	f := newScannerFixture(t)
	atvp := f.writeFile("Ted.Lasso.S01E02.ATVP.WEB-DL.1080p.mkv")
	f.scan()
	if d, ok := f.findDoc(atvp); !ok {
		t.Fatal("doc missing")
	} else if d.GetString("title") != "" {
		t.Fatalf("doc title = %q, want empty (no provider configured)", d.GetString("title"))
	}
	// Give any (wrongly scheduled) async work a moment to run.
	time.Sleep(50 * time.Millisecond)
	if d, ok := f.findDoc(atvp); !ok || d.GetString("title") != "" {
		t.Fatalf("doc was enriched without a provider: %q", f.titleOf(atvp))
	}
}

// reSanitizeStoredTitles refreshes docs imported BEFORE the sanitizer
// existed: a stored "Atvp" title (old build) is stripped on boot.
func TestReSanitizeStoredTitlesStripsOldJunk(t *testing.T) {
	f := newScannerFixture(t)
	// Simulate a doc persisted by a pre-#35 build (junk title stored).
	atvp := f.writeFile("Foundation.S02E03.ATVP.WEB-DL.1080p.mkv")
	if err := f.store.Library().AddShow(store.Doc{
		"type":           docTypeShow,
		"normalizedName": normalizeName("Foundation"),
		"path":           atvp,
		"series":         "Foundation",
		"title":          "Atvp",
		"season":         "02",
		"episodes":       []interface{}{"03"},
		"dateAdded":      float64(time.Now().UnixMilli()),
		"dateModified":   float64(time.Now().UnixMilli()),
	}); err != nil {
		t.Fatal(err)
	}

	f.library.reSanitizeStoredTitles()

	if d, ok := f.findDoc(atvp); !ok {
		t.Fatal("doc missing")
	} else if d.GetString("title") != "" {
		t.Fatalf("stored junk title was not re-sanitized: %q", d.GetString("title"))
	}
}
