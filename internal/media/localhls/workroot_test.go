package localhls

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// useCache points the user cache dir at cache for the test.
func useCache(t *testing.T, cache string) {
	t.Helper()
	t.Cleanup(func() { userCacheDir = os.UserCacheDir })
	userCacheDir = func() (string, error) { return cache, nil }
}

// useTemp points os.TempDir at dir for the test. TMPDIR is what Unix reads;
// Windows reads TMP, then TEMP (then USERPROFILE), and ignores TMPDIR.
func useTemp(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	if got := os.TempDir(); got != dir {
		t.Fatalf("os.TempDir() = %q after pointing it at %q", got, dir)
	}
}

// fillTemp makes the temp dir look full (and the cache dir roomy) for the test.
func fillTemp(t *testing.T) (tmp, cache string) {
	t.Helper()
	tmp, cache = t.TempDir(), t.TempDir()
	useTemp(t, tmp)
	useCache(t, cache)
	t.Cleanup(func() { freeSpace = freeBytes })
	freeSpace = func(p string) (int64, bool) {
		if strings.HasPrefix(p, tmp) {
			return 10 << 20, true
		}
		return 100 << 30, true
	}
	return tmp, cache
}

// A full temp dir sends new segments to the cache dir on disk instead of failing
// them.
func TestFullTempMovesSegmentsToDisk(t *testing.T) {
	_, cache := fillTemp(t)
	if got, want := pickWorkParent(), filepath.Join(cache, "upcast", "localhls"); got != want {
		t.Fatalf("pickWorkParent = %q, want %q", got, want)
	}
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, Reencode)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	defer plan.Close()
	var b bytes.Buffer
	if err := plan.WriteSegment(context.Background(), &b, 0); err != nil || b.Len() == 0 {
		t.Fatalf("WriteSegment with a full temp dir: %d bytes, %v", b.Len(), err)
	}
	if !strings.HasPrefix(plan.workRoot, cache) {
		t.Fatalf("segments went to %s, want under %s", plan.workRoot, cache)
	}
}

// A plan already writing to the temp dir moves its next session once that
// filesystem fills, and Close removes both roots.
func TestFillingTempMovesTheNextSession(t *testing.T) {
	tmp, cache := t.TempDir(), t.TempDir()
	useTemp(t, tmp)
	useCache(t, cache)
	if _, err := exec.LookPath(FFmpegPath); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	fx := mediatest.Ensure(t)
	if fx.HEVC == "" {
		t.Skip("no HEVC fixture (libx265 unavailable)")
	}
	plan, err := buildPlan(fx.HEVC, DefaultSegmentSeconds, 0, Reencode)
	if err != nil {
		t.Fatalf("buildPlan: %v", err)
	}
	var b bytes.Buffer
	if err := plan.WriteSegment(context.Background(), &b, 0); err != nil {
		t.Fatal(err)
	}
	first := plan.workRoot
	if !strings.HasPrefix(first, tmp) {
		t.Fatalf("first root %s, want under the temp dir %s", first, tmp)
	}
	t.Cleanup(func() { freeSpace = freeBytes })
	freeSpace = func(p string) (int64, bool) {
		if strings.HasPrefix(p, tmp) {
			return 10 << 20, true
		}
		return 100 << 30, true
	}
	plan.segMu.Lock()
	s, err := plan.startSessionLocked(plan.AudioStream, 1, "x", 0)
	plan.segMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	defer s.kill()
	if !strings.HasPrefix(plan.workRoot, cache) {
		t.Fatalf("after the temp dir filled, the next session went to %s, want under %s", plan.workRoot, cache)
	}
	plan.Close()
	for _, r := range []string{first} {
		if _, err := os.Stat(r); !os.IsNotExist(err) {
			t.Errorf("Close left %s behind", r)
		}
	}
}
