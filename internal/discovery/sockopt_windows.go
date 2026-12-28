//go:build windows

package discovery

import "syscall"

// setReuseAddr enables SO_REUSEADDR on the reply socket. On Windows the
// fd is a syscall.Handle rather than an int; the multicast receive socket
// may also need its own reuse to share the port, so if the co-bind fails
// the responder fails closed (Start returns the error; the host logs and
// continues - discovery is never a boot blocker).
func setReuseAddr(network, address string, c syscall.RawConn) error {
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	}); err != nil {
		return err
	}
	return serr
}
