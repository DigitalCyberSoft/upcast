package media

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// FFmpegPath and FFprobePath are the programs that are run. The server sets them from its
// configuration (config.FFmpegPath, config.FFprobePath).
var (
	FFmpegPath  = resolveTool("UPCAST_FFMPEG", "ffmpeg")
	FFprobePath = resolveTool("UPCAST_FFPROBE", "ffprobe")
)

// resolveTool finds a program: the one the environment names, or the one in the PATH. When there is
// none yet it stays the bare name, so that one installed later is found.
func resolveTool(env, name string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

// ScreenshotOptions says which picture of a film is wanted, and how large.
type ScreenshotOptions struct {
	Width  int // 0 goes by the other side; when both are 0 it is 500 wide
	Height int
	Format string // an ffmpeg encoder, mjpeg when empty

	Percentage    float64 // how far into the film, 0 to 1; a fifth unless HasPercentage
	HasPercentage bool
	// Seconds is an absolute offset into the file. When HasSeconds is set the
	// duration ffprobe is skipped entirely (the caller already knows where to
	// seek), turning a two-process screenshot into one - the scrub-preview path
	// sends this so each preview is a single ffmpeg spawn. HasSeconds wins over
	// Percentage when both are given.
	Seconds    float64
	HasSeconds bool
}

// ScreenshotTimeout is how long a picture may take.
const ScreenshotTimeout = 60 * time.Second

// Screenshot takes a picture out of a film.
func Screenshot(path string, opts ScreenshotOptions) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ScreenshotTimeout)
	defer cancel()
	at := max(0, opts.Seconds)
	if !opts.HasSeconds {
		out, err := output(ctx, FFprobePath, "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path)
		if err != nil {
			return nil, err
		}
		length, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
		if err != nil {
			return nil, fmt.Errorf("screenshot: %s has no duration", path)
		}
		part := 0.2
		if opts.HasPercentage {
			part = opts.Percentage
		}
		at = length * part
	}
	// To ffmpeg, -1 is the side that keeps the shape.
	side := func(n int) string {
		if n == 0 {
			n = -1
		}
		return strconv.Itoa(n)
	}
	if opts.Width == 0 && opts.Height == 0 {
		opts.Width = 500
	}
	if opts.Format == "" {
		opts.Format = "mjpeg"
	}
	return output(ctx, FFmpegPath, "-v", "error", "-ss", strconv.FormatFloat(at, 'f', -1, 64), "-i", path,
		"-frames:v", "1", "-vf", "scale="+side(opts.Width)+":"+side(opts.Height), "-c:v", opts.Format, "-q:v", "2", "-f", "image2", "-")
}

// output runs a program and returns what it writes; its error says what went wrong.
func output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("screenshot: %w: %s", err, strings.TrimSpace(said.String()))
	}
	return out.Bytes(), nil
}
