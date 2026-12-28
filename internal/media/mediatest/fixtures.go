// Package mediatest generates ffmpeg fixture media for the internal/media
// test suites: an mp4 (h264+aac), an mkv (h264 + two audio streams +
// embedded subtitles), a webm (vp9+opus, forces HLS), an hevc mkv (best-
// effort: needs libx265) and - when a system TrueType font is available -
// an mkv with an attached font.
package mediatest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// Fixtures holds the generated media paths.
type Fixtures struct {
	Dir     string
	MP4     string // h264 + aac, mp4 container
	MKV     string // h264 + aac stereo + ac3 5.1 + srt subtitle
	WebM    string // vp9 + opus (forces HLS)
	HEVC    string // hevc + aac, mkv container ("" when libx265 is unavailable)
	FontMKV string // mkv with an attached TrueType font ("" when no system font)
	TTF     string // the attached font itself ("" when unavailable)
}

var (
	once   sync.Once
	fix    *Fixtures
	fixErr error
)

// Ensure generates (or reuses) the fixture set. Generation is idempotent:
// files already present with the expected size are reused.
func Ensure(t testing.TB) *Fixtures {
	t.Helper()
	once.Do(func() {
		fix, fixErr = generate()
	})
	if fixErr != nil {
		t.Fatalf("mediatest: cannot generate fixtures: %v", fixErr)
	}
	return fix
}

func generate() (*Fixtures, error) {
	dir, err := filepath.Abs(filepath.Join("..", "testdata"))
	if err != nil {
		return nil, err
	}
	// When run from the package dir, testdata is a sibling of mediatest.
	if _, err := os.Stat(dir); err != nil {
		dir = filepath.Join(".", "testdata")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f := &Fixtures{
		Dir:  dir,
		MP4:  filepath.Join(dir, "sample.mp4"),
		MKV:  filepath.Join(dir, "sample.mkv"),
		WebM: filepath.Join(dir, "sample.webm"),
	}

	if !exists(f.MP4) {
		if err := genMP4(f.MP4); err != nil {
			return nil, fmt.Errorf("mp4: %w", err)
		}
	}
	if !exists(f.MKV) {
		if err := genMKV(f.MKV); err != nil {
			return nil, fmt.Errorf("mkv: %w", err)
		}
	}
	if !exists(f.WebM) {
		if err := genWebM(f.WebM); err != nil {
			return nil, fmt.Errorf("webm: %w", err)
		}
	}

	// HEVC fixture: best-effort (needs libx265 - a build may lack it).
	f.HEVC = filepath.Join(dir, "sample-hevc.mkv")
	if !exists(f.HEVC) {
		if hasLibx265() {
			if err := genHEVC(f.HEVC); err != nil {
				return nil, fmt.Errorf("hevc: %w", err)
			}
		} else {
			f.HEVC = ""
		}
	}

	// Font fixture (best-effort).
	f.TTF = findSystemFont()
	if f.TTF != "" {
		f.FontMKV = filepath.Join(dir, "sample-font.mkv")
		if !exists(f.FontMKV) {
			if err := genFontMKV(f.TTF, f.MKV, f.FontMKV); err != nil {
				return nil, fmt.Errorf("font mkv: %w", err)
			}
		}
	}
	return f, nil
}

func exists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Size() > 0
}

func ffmpeg(args ...string) error {
	cmd := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg %v: %v: %s", args, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// genMP4 builds a 6s 640x360 h264 (high, yuv420p) + aac 48kHz stereo file.
func genMP4(path string) error {
	return ffmpeg(
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "6",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-profile:v", "high", "-pix_fmt", "yuv420p", "-b:v", "800k",
		"-c:a", "aac", "-b:a", "128k", "-ar", "48000", "-ac", "2",
		"-shortest",
		path,
	)
}

// genMKV builds a 6s mkv: h264 + aac stereo + ac3 5.1 + embedded srt.
func genMKV(path string) error {
	tmp := path + ".tmp.mkv"
	if err := ffmpeg(
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000",
		"-t", "6",
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-profile:v", "high", "-pix_fmt", "yuv420p", "-b:v", "800k",
		"-c:a:0", "aac", "-b:a:0", "128k", "-ar:a:0", "48000", "-ac:a:0", "2",
		"-c:a:1", "ac3", "-b:a:1", "256k", "-ar:a:1", "48000", "-ac:a:1", "6",
		"-shortest",
		tmp,
	); err != nil {
		return err
	}
	defer os.Remove(tmp)
	srt := path + ".srt"
	sub := "1\n00:00:00,500 --> 00:00:02,000\nHello from the upcast tests\n"
	if err := os.WriteFile(srt, []byte(sub), 0o644); err != nil {
		return err
	}
	defer os.Remove(srt)
	return ffmpeg(
		"-i", tmp, "-i", srt,
		"-map", "0", "-map", "1",
		"-c", "copy", "-c:s", "srt",
		"-metadata:s:s:0", "language=eng",
		path,
	)
}

// genWebM builds a 6s vp9 + opus webm (forces an HLS transcode).
func genWebM(path string) error {
	return ffmpeg(
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "6",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libvpx-vp9", "-b:v", "600k",
		"-c:a", "libopus",
		"-shortest",
		path,
	)
}

// genHEVC builds a 6s hevc (main, yuv420p) + aac mkv - the shape of the
// Mutiny-type file in refs #47 (x265 HEVC that Chrome-on-Linux cannot
// decode but a Google TV plays natively).
func genHEVC(path string) error {
	return ffmpeg(
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "6",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx265", "-profile:v", "main", "-pix_fmt", "yuv420p", "-x265-params", "log-level=error", "-b:v", "500k",
		"-c:a", "aac", "-b:a", "128k", "-ar", "48000", "-ac", "2",
		"-shortest",
		path,
	)
}

// hasLibx265 reports whether the ffmpeg build can encode HEVC (the fixture
// generator probes it once per process).
func hasLibx265() bool {
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "libx265")
}

// genFontMKV attaches a TrueType font to the mkv.
func genFontMKV(font, in, out string) error {
	return ffmpeg(
		"-i", in,
		"-attach", font,
		"-metadata:s:t", "mimetype=application/x-truetype-font",
		"-metadata:s:t", "filename="+filepath.Base(font),
		"-c", "copy",
		out,
	)
}

// findSystemFont locates a .ttf on the system (best-effort).
func findSystemFont() string {
	roots := []string{"/usr/share/fonts", "/usr/local/share/fonts"}
	for _, root := range roots {
		var fonts []string
		filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() &&
				strings.EqualFold(filepath.Ext(path), ".ttf") {
				fonts = append(fonts, path)
			}
			return nil
		})
		if len(fonts) > 0 {
			sort.Strings(fonts)
			return fonts[0]
		}
	}
	return ""
}
