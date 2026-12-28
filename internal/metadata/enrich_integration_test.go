package metadata

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/library"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// enrich_integration_test.go - issue #37 milestone wiring end-to-end
// (mirrors the library package's scannerFixture): with the enrichment hook
// installed, scanned library docs carry token-stripped / provider-resolved
// names and a confidence/source stamp, while a nil hook leaves the plain
// BuildMediaDoc output unchanged. Lives in this package (not library) so
// there is no import cycle: library defines the hook, metadata implements
// it.

// enrichFixture wires a real store + scanner + media library over a scratch
// tree (the scanner excludes /tmp by design, so the root lives under the
// home dir like the library package's fixture).
type enrichFixture struct {
	t       *testing.T
	store   *store.Store
	scanner *library.FileScanner
	library *library.MediaLibrary
	root    string
	docs    []store.Doc
}

func newEnrichFixture(t *testing.T) *enrichFixture {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	dirs, files := st.ScannerCollections()
	scanner := library.NewFileScanner(dirs, files, st.Settings())
	// Stub files, not real media: never shell out to ffprobe.
	scanner.SetDurationProber(func(string) float64 { return 36000 })
	t.Cleanup(scanner.Close)

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(home, ".upcast-metadata-test-"+fmt.Sprintf("%d", time.Now().UnixNano()))
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })

	ml := library.NewMediaLibrary(scanner, st.Library(), st.Devices())
	t.Cleanup(ml.Close)
	f := &enrichFixture{t: t, store: st, scanner: scanner, library: ml, root: root}
	ml.OnMediaAdded(func(doc store.Doc) { f.docs = append(f.docs, doc) })
	ml.OnReady(func() {})
	// The constructor schedules an immediate auto-scan; wait for quiescence.
	deadline := time.Now().Add(10 * time.Second)
	for scanner.IsBusy() {
		if time.Now().After(deadline) {
			t.Fatal("scanner never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return f
}

func (f *enrichFixture) writeFile(rel string) string {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("stub media"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// scan watches the fixture root like the library package's fixture (the
// scanner defers the walk when a scan is already running, so AddDirectory is
// safe here) and waits for quiescence.
func (f *enrichFixture) scan() {
	f.t.Helper()
	if err := f.library.AddDirectory(f.root); err != nil {
		f.t.Fatal(err)
	}
	f.waitReady()
}

// rescanAll re-walks every tracked directory (full-priority scan).
func (f *enrichFixture) rescanAll() {
	f.t.Helper()
	// A watcher-triggered scan can start between waitReady and this call;
	// the scanner then refuses with BUSY by design. Wait it out and retry.
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := f.library.ScanByPriority("")
		if err == nil {
			break
		}
		if err != library.ErrBusy || time.Now().After(deadline) {
			f.t.Fatal(err)
		}
		f.waitReady()
	}
	f.waitReady()
}

func (f *enrichFixture) waitReady() {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for f.scanner.IsBusy() {
		if time.Now().After(deadline) {
			f.t.Fatal("scanner never became ready")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *enrichFixture) findDoc(path string) (store.Doc, bool) {
	docs, err := f.store.Library().GetLibraryList()
	if err != nil {
		f.t.Fatal(err)
	}
	for _, d := range docs {
		if d.GetString("path") == path {
			return d, true
		}
	}
	return nil, false
}

// enrichFixtureProvider is a deterministic Provider (sync path) counting
// lookups to prove cache-first behavior.
type enrichFixtureProvider struct {
	epCalls int32
}

func (e *enrichFixtureProvider) Name() string  { return "testprov" }
func (e *enrichFixtureProvider) Network() bool { return false }
func (e *enrichFixtureProvider) MovieHash(string) (string, error) {
	return "", ErrNoMatch
}
func (e *enrichFixtureProvider) MatchMovie(MovieQuery) (MovieMatch, error) {
	return MovieMatch{}, ErrNoMatch
}
func (e *enrichFixtureProvider) MatchEpisode(q EpisodeQuery) (EpisodeMatch, error) {
	atomic.AddInt32(&e.epCalls, 1)
	if q.Series == "South Park" && q.Season == "27" && q.Episode == "11" {
		return EpisodeMatch{
			Series: "South Park", Season: "27", Episode: "11",
			EpisodeTitle: "Japanese Toilet", ID: "12345",
		}, nil
	}
	return EpisodeMatch{}, ErrNoMatch
}

// TestScannerEnrichmentTokensNeverSurface - a token-laden filename scans
// into a doc whose title carries no release tokens.
func TestScannerEnrichmentTokensNeverSurface(t *testing.T) {
	f := newEnrichFixture(t)
	resolver := NewResolver(f.store.Collection(store.CollResolvedMeta), NullProvider{})
	f.library.SetEnricher(NewEnrichmentResolver(resolver))

	path := f.writeFile("Movies/South.Park.S27E11.720p.ATVP.WEBRip.DDP5.1.x264-[EDITH].mkv")
	f.scan()

	doc, ok := f.findDoc(path)
	if !ok {
		t.Fatal("doc not imported")
	}
	if got := doc.GetString("series"); got != "South Park" {
		t.Fatalf("series = %q, want %q", got, "South Park")
	}
	for _, leak := range []string{"ATVP", "AMZN", "DDP5.1", "EDITH", "x264", "WEBRip", "720p"} {
		if strings.Contains(doc.GetString("title")+" "+doc.GetString("series")+" "+doc.GetString("subtitle"), leak) {
			t.Fatalf("token %q leaked into doc: %+v", leak, doc)
		}
	}
	if got := doc.GetString("confidence"); got != ConfidenceLow {
		t.Fatalf("confidence = %q, want %q", got, ConfidenceLow)
	}
	if got := doc.GetString("source"); got != SourceParse {
		t.Fatalf("source = %q, want %q", got, SourceParse)
	}
}

// TestScannerEnrichmentProviderEpisodeTitle - with a provider, the scanned
// doc carries the resolved episode title and HIGH confidence; a rescan with
// unchanged files does not re-hit the provider.
func TestScannerEnrichmentProviderEpisodeTitle(t *testing.T) {
	f := newEnrichFixture(t)
	fp := &enrichFixtureProvider{}
	resolver := NewResolver(f.store.Collection(store.CollResolvedMeta), fp)
	f.library.SetEnricher(NewEnrichmentResolver(resolver))

	path := f.writeFile("Movies/South.Park.S27E11.720p.ATVP.WEBRip.DDP5.1.x264-[EDITH].mkv")
	f.scan()

	doc, ok := f.findDoc(path)
	if !ok {
		t.Fatal("doc not imported")
	}
	if got := doc.GetString("title"); got != "Japanese Toilet" {
		t.Fatalf("title = %q, want provider episode title", got)
	}
	if got := doc.GetString("episodeTitle"); got != "Japanese Toilet" {
		t.Fatalf("episodeTitle = %q", got)
	}
	if got := doc.GetString("confidence"); got != ConfidenceHigh {
		t.Fatalf("confidence = %q, want HIGH", got)
	}
	if got := doc.GetString("source"); got != SourceProvider {
		t.Fatalf("source = %q, want provider", got)
	}
	if got := doc.GetString("provider"); got != "testprov" {
		t.Fatalf("provider = %q", got)
	}

	// Rescan: unchanged file → valid cache → no provider hit.
	f.rescanAll()
	if got := atomic.LoadInt32(&fp.epCalls); got != 1 {
		t.Fatalf("provider episode lookups = %d, want 1 (cache-first)", got)
	}
}

// TestScannerNoEnricherUnchanged - without the hook the scanned doc is the
// plain BuildMediaDoc output (no confidence/source fields at all).
func TestScannerNoEnricherUnchanged(t *testing.T) {
	f := newEnrichFixture(t)
	path := f.writeFile("Movies/South.Park.S27E11.720p.ATVP.WEBRip.DDP5.1.x264-[EDITH].mkv")
	f.scan()

	doc, ok := f.findDoc(path)
	if !ok {
		t.Fatal("doc not imported")
	}
	for _, field := range []string{"confidence", "source", "episodeTitle"} {
		if _, has := doc[field]; has {
			t.Fatalf("unexpected %s field without the enricher", field)
		}
	}
}

// TestScannerEnricherMovieDoc - movie docs get the clean title and year.
func TestScannerEnricherMovieDoc(t *testing.T) {
	f := newEnrichFixture(t)
	resolver := NewResolver(f.store.Collection(store.CollResolvedMeta), NullProvider{})
	f.library.SetEnricher(NewEnrichmentResolver(resolver))

	path := f.writeFile("Movies/Dune.Part.Two.2024.2160p.ATVP.WEB-DL.DDP5.1.Atmos.HDR.HEVC-SuccessfulCrab.mkv")
	f.scan()

	doc, ok := f.findDoc(path)
	if !ok {
		t.Fatal("doc not imported")
	}
	if got := doc.GetString("title"); got != "Dune" {
		t.Fatalf("movie title = %q, want %q", got, "Dune")
	}
	if got := doc.GetString("year"); got != "2024" {
		t.Fatalf("year = %q, want 2024", got)
	}
	if got := doc.GetString("confidence"); got != ConfidenceLow {
		t.Fatalf("confidence = %q", got)
	}
}
