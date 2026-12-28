//go:build windows

package fs

import (
	"runtime"
	"syscall"
)

// SetThreadExecutionState flags (WinBase.h). Loaded via the stdlib syscall
// package so no new dependency is needed (golang.org/x/sys is not required).
const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

var procSetThreadExecutionState = syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")

// inhibitState drives SetThreadExecutionState. That call is thread-affine - an
// ES_CONTINUOUS state is cleared only by a later call on the SAME OS thread -
// so all calls run on one dedicated, OS-thread-locked worker goroutine, letting
// release reliably clear exactly what engage set.
type inhibitState struct {
	reqs chan uint32
}

func (st *inhibitState) ensure() {
	if st.reqs != nil {
		return
	}
	st.reqs = make(chan uint32, 1)
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		close(ready)
		for flags := range st.reqs {
			_, _, _ = procSetThreadExecutionState.Call(uintptr(flags))
		}
	}()
	<-ready
}

// engage sets a standing "system required" request: ES_CONTINUOUS makes it
// persist until cleared, ES_SYSTEM_REQUIRED forbids automatic sleep.
// (ES_DISPLAY_REQUIRED is intentionally omitted - casting needs the machine
// awake, not this desktop's own screen kept on.)
func (st *inhibitState) engage(reason string) {
	st.ensure()
	st.reqs <- (esContinuous | esSystemRequired)
}

// release clears the standing requirement (ES_CONTINUOUS alone), letting the
// system sleep again.
func (st *inhibitState) release() {
	if st.reqs == nil {
		return
	}
	st.reqs <- esContinuous
}

func (st *inhibitState) close() {
	if st.reqs == nil {
		return
	}
	close(st.reqs)
	st.reqs = nil
}
