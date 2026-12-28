package probe

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestKeyframeCache: with KeyframeCacheDir set, a settled file's keyframe list is
// stored after the first probe and served from disk afterwards (proved by
// pointing ffprobe at a binary that does not exist), a change to the file misses
// the cache, and a file modified moments ago (a download still growing) is never
// cached.
func TestKeyframeCache(t *testing.T) {
	if _, err := exec.LookPath(FFprobePath); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	src, err := os.ReadFile(filepath.Join("..", "testdata", "sample.mkv"))
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	dir := t.TempDir()
	media := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(media, src, 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(media, old, old); err != nil {
		t.Fatal(err)
	}
	origDir, origBin := KeyframeCacheDir(), FFprobePath
	defer func() { SetKeyframeCacheDir(origDir); FFprobePath = origBin }()
	SetKeyframeCacheDir(filepath.Join(dir, "kfcache"))

	first, err := KeyframePTS(media, 0, 30*time.Second)
	if err != nil || len(first) == 0 {
		t.Fatalf("first probe: %v (%d keyframes)", err, len(first))
	}
	FFprobePath = filepath.Join(dir, "no-such-ffprobe")
	cached, err := KeyframePTS(media, 0, 30*time.Second)
	if err != nil {
		t.Fatalf("second call ran ffprobe instead of reading the cache: %v", err)
	}
	if len(cached) != len(first) || cached[len(cached)-1] != first[len(first)-1] {
		t.Fatalf("cached list %v differs from probed %v", cached, first)
	}

	// A modified file (new mtime) is a different cache key: it must be probed again.
	if err := os.Chtimes(media, old.Add(time.Minute), old.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := KeyframePTS(media, 0, 30*time.Second); err == nil {
		t.Fatal("a changed file was served from the stale cache entry")
	}

	// A file written moments ago is probed but not cached.
	FFprobePath = origBin
	fresh := filepath.Join(dir, "downloading.mkv")
	if err := os.WriteFile(fresh, src, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := KeyframePTS(fresh, 0, 30*time.Second); err != nil {
		t.Fatalf("probe fresh file: %v", err)
	}
	if f, settled := keyframeCacheFile(fresh, 0); settled {
		t.Fatal("a just-written file reported as settled")
	} else if _, err := os.Stat(f); err == nil {
		t.Error("a just-written file was cached")
	}
}

// Packet rows come in decode order: the rows after a keyframe that are presented
// before it are its leading pictures (an open-GOP keyframe), and its lead is how
// far before it the earliest of them is shown. Rows are the real x265 CRA at
// 4955.409 (four leading pictures) and a closed keyframe after it.
func TestParseKeyframesLeads(t *testing.T) {
	rows := "4955.409000,K__,\n4955.325000,___,\n4955.242000,___,\n4955.284000,___,\n4955.367000,___,\n4955.617000,___,\n" +
		"4965.419000,K__,\n4965.627000,___,\n4965.544000,___,\n" +
		"4965.419000,K__,\n" + // a duplicate flag row
		"N/A,___,\n"
	kfs := parseKeyframes(rows)
	if len(kfs) != 2 {
		t.Fatalf("keyframes %+v, want 2", kfs)
	}
	if kfs[0].PTS != 4955.409 || math.Abs(kfs[0].Lead-0.167) > 1e-9 {
		t.Errorf("open CRA %+v, want pts 4955.409 lead 0.167", kfs[0])
	}
	if kfs[1].PTS != 4965.419 || kfs[1].Lead != 0 {
		t.Errorf("closed keyframe %+v, want lead 0", kfs[1])
	}
}
