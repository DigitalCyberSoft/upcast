// Package encoder detects the host's ffmpeg encode capability (refs #47):
// which encoders and hardware-acceleration methods the ffmpeg build offers,
// and - critically - which of them actually work at runtime. Hardware
// encoders frequently LIST in `ffmpeg -encoders` but fail at encode time (no
// /dev/dri node, no driver, consumer NVENC session caps), so each candidate
// is functionally validated with a 0.1s lavfi smoke-encode before it is
// trusted.
//
// The result is a cached Capability record consumed by /status and the
// transcode pipeline: Tier ∈ {none, software, gpu} and a PreferredH264Encoder
// (h264_vaapi / h264_nvenc / h264_qsv / h264_videotoolbox, else libx264).
// The hardware-encode ARGS are not emitted by the pipeline yet - the record
// is the milestone-1 surface; wiring it into buildFFmpegArgs is deferred.
package encoder

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

const ns = "upcast:encoder"

// Tier classifies the host's usable encoding power.
type Tier string

const (
	// TierNone: no usable encoder (ffmpeg missing or no encoder works).
	TierNone Tier = "none"
	// TierSoftware: only libx264 validated.
	TierSoftware Tier = "software"
	// TierGPU: at least one hardware H.264 encoder smoke-validated.
	TierGPU Tier = "gpu"
)

// Capability is the detected host encode capability record.
type Capability struct {
	// Available is true when at least one H.264 encoder smoke-validated.
	Available bool `json:"available"`
	// FFmpegVersion is the ffmpeg version string ("" when undetectable).
	FFmpegVersion string `json:"ffmpegVersion,omitempty"`
	// VideoEncoders are the video encoders the build lists (names only).
	VideoEncoders []string `json:"videoEncoders,omitempty"`
	// AudioEncoders are the audio encoders the build lists (names only).
	AudioEncoders []string `json:"audioEncoders,omitempty"`
	// HWAccels are the hardware acceleration methods the build lists.
	HWAccels []string `json:"hwAccels,omitempty"`
	// PreferredH264Encoder is the validated encoder the transcode pipeline
	// should use (libx264 when no hardware encoder works).
	PreferredH264Encoder string `json:"preferredH264Encoder,omitempty"`
	// RenderNode is the VAAPI render node (/dev/dri/renderD*) whose smoke encode
	// validated, set only when PreferredH264Encoder is h264_vaapi (else ""). The
	// transcode pipeline passes it as -hwaccel_device / -vaapi_device.
	RenderNode string `json:"renderNode,omitempty"`
	// HEVCVAAPI is true when hevc_vaapi also smoke-validated on RenderNode. The
	// adaptive ladder of an HEVC source needs HEVC rungs (hls.js only switches
	// levels within one codec family), so it is offered only when this is set.
	HEVCVAAPI bool `json:"hevcVaapi,omitempty"`
	// Tier classifies the host (none | software | gpu).
	Tier Tier `json:"tier,omitempty"`
	// Error is a human-readable reason when detection failed entirely.
	Error string `json:"error,omitempty"`
}

// smokeTimeout bounds one smoke-encode invocation. A hardware encoder that
// hangs (hung driver) must not wedge startup.
const smokeTimeout = 15 * time.Second

// hwCandidates are the hardware H.264 encoders tried, best first, before the
// always-present software fallback. UPCAST_TRANSCODE_HWACCEL (an encoder
// name) moves that encoder to the front of the list.
var hwCandidates = []string{
	"h264_vaapi",
	"h264_nvenc",
	"h264_qsv",
	"h264_videotoolbox",
}

// smokeArgs returns the smoke-encode argument tail for an encoder name. The
// encode is 1 frame of lavfi testsrc2 into the null muxer - enough to force
// encoder+hwcontext init without touching disk.
//
// The picture must not be smaller than what encoders take: at 128x128 the AMD
// one refused HEVC, which it takes from 130x128 on, and so no HEVC film had an
// adaptive ladder.
func smokeArgs(name string, renderNode string) []string {
	base := []string{
		"-hide_banner", "-loglevel", "error", "-nostats",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=0.1",
		"-frames:v", "1",
	}
	switch name {
	case "h264_vaapi", "hevc_vaapi":
		if renderNode == "" {
			return nil // no render node to try
		}
		return append(base, "-vaapi_device", renderNode,
			"-vf", "format=nv12,hwupload",
			"-c:v", name, "-f", "null", "-")
	case "h264_nvenc":
		// Modern ffmpeg auto-initialises the CUDA context; a missing
		// driver makes the whole encode fail, which is exactly what we
		// want to detect.
		return append(base, "-c:v", "h264_nvenc", "-f", "null", "-")
	case "h264_qsv":
		return append(base,
			"-init_hw_device", "qsv=hw", "-filter_hw_device", "hw",
			"-vf", "format=nv12",
			"-c:v", "h264_qsv", "-f", "null", "-")
	case "h264_videotoolbox":
		return append(base, "-c:v", "h264_videotoolbox", "-f", "null", "-")
	default: // libx264 and any unknown name
		return append(base, "-c:v", name, "-f", "null", "-")
	}
}

// renderNodes lists candidate VAAPI render nodes (the first two device
// numbers plus anything else present in /dev/dri).
func renderNodes() []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range []string{"/dev/dri/renderD128", "/dev/dri/renderD129"} {
		if _, err := os.Stat(n); err == nil {
			seen[n] = true
			out = append(out, n)
		}
	}
	if entries, err := os.ReadDir("/dev/dri"); err == nil {
		for _, e := range entries {
			p := "/dev/dri/" + e.Name()
			if strings.HasPrefix(e.Name(), "renderD") && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

// validateSmokeEncoder runs the smoke encode; true when ffmpeg exited 0.
func validateSmokeEncoder(ffmpegPath, name string) bool {
	args := smokeArgs(name, "")
	if args == nil {
		// h264_vaapi with no render node: try each node, any success wins.
		for _, node := range renderNodes() {
			if validateSmokeEncoderArgs(ffmpegPath, name, smokeArgs(name, node)) {
				return true
			}
		}
		return false
	}
	return validateSmokeEncoderArgs(ffmpegPath, name, args)
}

// validateSmokeEncoderArgs runs one smoke-encode argument set.
func validateSmokeEncoderArgs(ffmpegPath, name string, args []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		log.Debugf(ns, "smoke-encode %s: %v: %s", name, err, strings.TrimSpace(out.String()))
		return false
	}
	return true
}

// selectPreferred picks the first usable encoder: the first candidate the
// build lists AND that functionally validates (GPU tier), else libx264 when
// it validates (software tier), else none. has reports whether the build
// lists the encoder; validate runs the smoke encode. Separate so the
// selection policy is unit-testable without ffmpeg.
func selectPreferred(has, validate func(name string) bool, order []string) (string, Tier) {
	for _, name := range order {
		if has(name) && validate(name) {
			return name, TierGPU
		}
	}
	if has("libx264") && validate("libx264") {
		return "libx264", TierSoftware
	}
	return "", TierNone
}

// runList runs ffmpeg with the given list command and returns stdout.
func runList(ffmpegPath string, args ...string) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), smokeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		log.Debugf(ns, "%s %v: %v: %s", ffmpegPath, args, err, msg)
		return nil
	}
	return stdout.Bytes()
}

// parseEncoders parses `ffmpeg -encoders` output into encoder names. Lines
// look like " V....D libx264   libx264 H.264 / AVC ...": the first flag
// column char is the type (V/A/S), the second whitespace field the name.
// Legend lines (" V..... = Video") are skipped.
func parseEncoders(out []byte) []string {
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, " ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		flags := fields[0]
		if len(flags) == 0 || flags[0] != 'V' && flags[0] != 'A' && flags[0] != 'S' {
			continue
		}
		if fields[1] == "=" {
			continue // legend line
		}
		names = append(names, fields[1])
	}
	return names
}

// parseHWAccels parses `ffmpeg -hwaccels` output (one method name per line).
func parseHWAccels(out []byte) []string {
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Hardware") {
			continue
		}
		names = append(names, line)
	}
	return names
}

// parseVersion extracts the version token from `ffmpeg -version` output
// ("ffmpeg version 7.1.4 Copyright ..." → "7.1.4").
func parseVersion(out []byte) string {
	fields := strings.Fields(string(out))
	for i, f := range fields {
		if f == "version" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// Detect probes ffmpegPath: parses -version/-encoders/-hwaccels, then
// smoke-validates the hardware candidates in priority order and finally
// libx264. Detection is best-effort: every failure just narrows the
// capability (TierNone is a valid, honest result - the pipeline's direct
// path and the UI's cast fallback keep working).
func Detect(ffmpegPath string) Capability {
	ver := parseVersion(runList(ffmpegPath, "-hide_banner", "-version"))
	enc := parseEncoders(runList(ffmpegPath, "-hide_banner", "-encoders"))
	hw := parseHWAccels(runList(ffmpegPath, "-hide_banner", "-hwaccels"))

	has := func(name string) bool {
		for _, e := range enc {
			if e == name {
				return true
			}
		}
		return false
	}

	cap := Capability{
		FFmpegVersion: ver,
		VideoEncoders: enc,
		HWAccels:      hw,
		Error:         "ffmpeg not available or produced no encoder list",
	}

	// The env override moves one encoder to the front of the candidate
	// list (it still must validate - an override never fabricates a
	// capability).
	order := append([]string{}, hwCandidates...)
	if ov := os.Getenv("UPCAST_TRANSCODE_HWACCEL"); ov != "" {
		order = append([]string{ov}, order...)
	}

	validated := func(name string) bool {
		if !has(name) {
			return false
		}
		return validateSmokeEncoder(ffmpegPath, name)
	}

	preferred, tier := selectPreferred(has, validated, order)
	if preferred == "" {
		// Honest failure: report what the build offers so the UI can
		// explain the gap (no encoder usable, or ffmpeg itself missing).
		if len(enc) == 0 {
			cap.Error = fmt.Sprintf("no usable ffmpeg (%s): install ffmpeg to enable transcoding", ffmpegPath)
		} else {
			cap.Error = "ffmpeg is present but no H.264 encoder could be smoke-validated"
		}
		return cap
	}

	cap.Available = true
	cap.PreferredH264Encoder = preferred
	cap.Tier = tier
	cap.Error = ""
	// Record which render node validated so the pipeline can target it directly
	// (selectPreferred only validated that SOME node works; find the first here).
	if preferred == "h264_vaapi" {
		for _, node := range renderNodes() {
			if validateSmokeEncoderArgs(ffmpegPath, "h264_vaapi", smokeArgs("h264_vaapi", node)) {
				cap.RenderNode = node
				break
			}
		}
		// The same GPU usually encodes HEVC too; the adaptive ladder of an HEVC
		// source is only offered when it does (see HEVCVAAPI).
		if cap.RenderNode != "" && has("hevc_vaapi") {
			cap.HEVCVAAPI = validateSmokeEncoderArgs(ffmpegPath, "hevc_vaapi", smokeArgs("hevc_vaapi", cap.RenderNode))
		}
	}
	return cap
}

var (
	cacheMu    sync.Mutex
	cachePath  string // ffmpeg path the cache was built for
	cached     Capability
	detectOnce sync.Once
	ffmpegPath = resolveFFmpegPath()
)

// resolveFFmpegPath locates ffmpeg: UPCAST_FFMPEG env override wins (the
// config default), then exec.LookPath, else the bare name - mirroring the
// probe package's resolution so the same binary is used everywhere.
func resolveFFmpegPath() string {
	if v := os.Getenv("UPCAST_FFMPEG"); v != "" {
		return v
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return "ffmpeg"
}

// SetFFmpegPath pins the ffmpeg binary DetectCached will use (startup wiring
// from config.FFmpegPath). Calling it after the first Cached() is a no-op.
func SetFFmpegPath(path string) {
	if path == "" {
		return
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	ffmpegPath = path
}

// Cached returns the process-wide detection result, running Detect once on
// first call (startup wiring calls it eagerly so the first transcode/status
// is never delayed by detection).
func Cached() Capability {
	cacheMu.Lock()
	path := ffmpegPath
	cacheMu.Unlock()
	detectOnce.Do(func() {
		c := Detect(path)
		cacheMu.Lock()
		cached = c
		cachePath = path
		cacheMu.Unlock()
	})
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if cachePath != path {
		// A SetFFmpegPath raced the first Cached(); re-detect under the
		// new path (rare, only affects tests that pin a fixture binary).
		c := Detect(path)
		cached = c
		cachePath = path
	}
	return cached
}
