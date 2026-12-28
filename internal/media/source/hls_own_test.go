package source

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/media/mediatest"
)

// TestHLSPlaysAfterSeek: a live cast has segments after a seek, also once the run from before it is
// gone. Both runs used one folder, and the end of the old one deleted it.
func TestHLSPlaysAfterSeek(t *testing.T) {
	fx := mediatest.Ensure(t)
	hls := startHLS(t, fx.MKV)
	done := make(chan struct{})
	hls.SeekSeconds(2, func() { close(done) })
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("seek timed out")
	}
	time.Sleep(time.Second) // the old run ends by itself
	chunks, _, _ := hls.mod.GetChunkList()
	if len(chunks) == 0 {
		t.Fatal("no segments")
	}
	rec := hlsGET(t, hls, "dir="+hls.mod.OutputDir()+"&file="+chunks[len(chunks)-1].Name)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("segment after a seek: %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

// TestDirectPartsAtOnce: devices load several parts of a file at the same time.
func TestDirectPartsAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp4")
	const part, parts = 256 << 10, 16
	var data strings.Builder
	for i := range parts {
		data.WriteString(strings.Repeat(string(rune('a'+i)), part))
	}
	if err := os.WriteFile(path, []byte(data.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	src := &DirectMediaSource{sourceBase: sourceBase{info: newMediaInfo(path)}}
	src.Start(0, func(err error, _ string) {
		if err != nil {
			t.Fatal(err)
		}
	})
	defer src.Stop(nil)
	var wg sync.WaitGroup
	for i := range parts {
		wg.Go(func() {
			r := httptest.NewRequest("GET", "/media", nil)
			r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", i*part, (i+1)*part-1))
			rec := httptest.NewRecorder()
			src.HandleMediaRequest(rec, r)
			if got := rec.Body.String(); got != data.String()[i*part:(i+1)*part] {
				t.Errorf("part %d is mixed up with another", i)
			}
		})
	}
	wg.Wait()
}

// TestFontOutsideTheFolder: the name of a font comes from the network.
func TestFontOutsideTheFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	fonts := filepath.Join(dir, "fonts")
	if err := os.Mkdir(fonts, 0o755); err != nil {
		t.Fatal(err)
	}
	src := &TranscodeMediaSource{attachmentsDir: fonts}
	for _, name := range []string{"../secret", "/etc/hostname", filepath.Join(dir, "secret"), "", "a/../../secret"} {
		rec := httptest.NewRecorder()
		src.HandleFontRequest(name, rec)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%q: %d %q", name, rec.Code, rec.Body.String())
		}
	}
}

// TestVideoWithoutASize: ffprobe reports 0x0 for a broken picture, which must not end the server.
func TestVideoWithoutASize(t *testing.T) {
	if got := MaxRefFrames(0, 0, 32768); got != 16 {
		t.Errorf("0x0: %d", got)
	}
	if got := MaxRefFrames(1920, 1080, 32768); got != 4 {
		t.Errorf("1920x1080 at level 4: %d reference frames, the standard has 4", got)
	}
}
