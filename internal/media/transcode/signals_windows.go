//go:build windows

package transcode

// Windows has no such signals. These are never sent, see Module.signal; they are here for the package
// to build.

import "syscall"

var stopSignal = syscall.Signal(0)
var contSignal = syscall.Signal(0)
