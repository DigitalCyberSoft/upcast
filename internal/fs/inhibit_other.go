//go:build !linux && !darwin && !windows

package fs

import "github.com/DigitalCyberSoft/upcast/internal/log"

// inhibitState is a no-op on platforms without a supported sleep-inhibit
// mechanism (keeps the cross-platform build clean).
type inhibitState struct{}

func (st *inhibitState) engage(reason string) {
	log.Infof(inhibitNS, "stay-awake: no sleep-inhibit mechanism on this platform; the desktop may sleep during casting")
}

func (st *inhibitState) release() {}

func (st *inhibitState) close() {}
