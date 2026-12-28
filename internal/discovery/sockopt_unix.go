//go:build !windows

package discovery

import "syscall"

// setReuseAddr enables SO_REUSEADDR on the reply socket so it can co-bind
// <advertise>:<port> while the multicast receive socket holds 0.0.0.0:<port>
// (identical to the validated tests/proberespond rig tool).
func setReuseAddr(network, address string, c syscall.RawConn) error {
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	}); err != nil {
		return err
	}
	return serr
}
