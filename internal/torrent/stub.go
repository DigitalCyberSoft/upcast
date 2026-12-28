//go:build !torrent

package torrent

import (
	"errors"

	"github.com/DigitalCyberSoft/upcast/internal/config"
)

// New is the core-build entry point: the engine is compiled only under the
// `torrent` build tag, so a default build cannot construct a Manager.
// Disabled config returns nil with no error (the feature is off, routes
// stay unmounted); enabled-but-not-compiled returns an explanatory error
// the session manager logs. There is deliberately no stub Manager instance:
// the core build carries no engine code, symbols or listener.
//
// The variadic persist parameter (issue #42 milestone 2) is the optional
// cross-restart persistence store; the core build ignores it. It is variadic
// so the milestone-1 unit tests that call New(cfg) keep compiling unchanged.
func New(cfg config.Config, persist ...*Store) (Manager, error) {
	if !cfg.TorrentEnabled {
		return nil, nil
	}
	return nil, errors.New("torrent support is not compiled into this build (rebuild with -tags torrent)")
}
