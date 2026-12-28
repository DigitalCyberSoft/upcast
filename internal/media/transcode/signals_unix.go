//go:build !windows

package transcode

// What holds ffmpeg and lets it go on.

import "syscall"

var stopSignal = syscall.SIGSTOP
var contSignal = syscall.SIGCONT
