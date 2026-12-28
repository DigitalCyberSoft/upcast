//go:build !windows

package localhls

// Pause/resume signals for the consumption-gated forward-buffer control
// (segmentSession.throttle). SIGSTOP/SIGCONT pause and resume the ffmpeg encode
// so the forward buffer stays bounded without pacing the encode below playback
// speed. The windows no-op values live in signals_windows.go; this file is
// build-tagged !windows, mirroring internal/media/transcode.
import "syscall"

var stopSignal = syscall.SIGSTOP
var contSignal = syscall.SIGCONT
