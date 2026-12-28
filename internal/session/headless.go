package session

// headless.go: the server-as-desktop session. The mobile app's keystone
// flow (join-session / load-media) must work with NO browser UI connected:
// NewManager installs a DesktopSession over this stub at
// boot, so the keystone handlers run against the real cast machinery
// instead of the autoPairSession no-ops.

import "errors"

// errNoUI is returned by RPC/event calls: there is no browser to answer
// (the callers that need a UI answer already handle this - PairWithDevice
// auto-approves on error).
var errNoUI = errors.New("headless: no desktop UI connected")

// headlessSession is the client of a session without a browser. The
// session machinery (loader, cast controller, tracks) runs exactly as with a
// real UI; only UI-bound traffic is dropped.
type headlessSession struct{}

func (headlessSession) ID() string                                          { return "headless" }
func (headlessSession) Done() <-chan struct{}                               { return make(chan struct{}) }
func (headlessSession) SendEvent(name string, data ...interface{}) error    { return errNoUI }
func (headlessSession) SendEventRaw(name string, data ...interface{}) error { return errNoUI }
func (headlessSession) SendRPC(name string, args ...interface{}) (<-chan []interface{}, error) {
	return nil, errNoUI
}
