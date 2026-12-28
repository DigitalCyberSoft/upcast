// Package probetest is the test harness for the LAN probe responder
// (internal/discovery): a probe client paired with the reply source address
// the responder must advertise for its unicast reply to reach that client.
//
// The responder replies FROM a fixed advertise address TO the probe's source
// address. A test must therefore choose the advertise address to match the
// path its probe takes, or the reply is unroutable on strict-host stacks:
// Windows refuses 127.0.0.1 -> <LAN IP> ("attempted to an unreachable
// network"), which is what a 127.0.0.1 advertise plus a default-route
// multicast probe produced. NewClient picks one of two paths:
//
//   - route: the probe leaves on the interface the OS routes the group to
//     (what the mobile app does), so its source is that interface's address;
//     the advertise address is that same address (reply to self).
//   - loopback: when the group is not routable (GitHub's macOS runners:
//     sendto returns EHOSTUNREACH), the probe is multicast out the loopback
//     interface from 127.0.0.1 (IP_MULTICAST_IF), and the advertise address
//     is 127.0.0.1. The responder joins the group on every up,
//     multicast-capable interface, which includes the loopback on
//     macOS/Windows.
//
// Only when neither path can send does the test skip, naming the errors.
package probetest

import (
	"fmt"
	"net"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

// Probe is the app's discovery probe datagram.
const Probe = "{\"event\":\"probe\"}\n"

// Client is a probe client socket plus the advertise address that makes the
// responder's reply reach it.
type Client struct {
	// Conn is unconnected (a connected socket would filter out the reply,
	// which comes FROM the advertise address, not the group).
	Conn *net.UDPConn
	// AdvertiseIP is the reply source address to configure on the
	// responder (ProbeConfig.AdvertiseIP / config ProbeAdvertiseIP).
	AdvertiseIP string
	// Path is "route" or "loopback" (see the package doc).
	Path string
}

// NewClient returns a client for probing group, choosing the route path when
// the group is routable and the loopback path otherwise; it skips t when
// neither can send to the group. The socket is closed on t's cleanup.
func NewClient(t testing.TB, group string) *Client {
	t.Helper()
	gip := net.ParseIP(group)
	if gip == nil || gip.To4() == nil || !gip.IsMulticast() {
		t.Fatalf("probetest: %q is not an IPv4 multicast group", group)
	}
	src, routeErr := routeSource(gip)
	if routeErr == nil {
		c, err := net.ListenUDP("udp4", nil)
		if err != nil {
			t.Fatalf("probetest: client socket: %v", err)
		}
		t.Cleanup(func() { c.Close() })
		return &Client{Conn: c, AdvertiseIP: src.String(), Path: "route"}
	}
	c, loopErr := newLoopbackClient(gip)
	if loopErr != nil {
		t.Skipf("multicast unavailable in this environment: group %s not routable (%v) and loopback multicast unusable (%v)", group, routeErr, loopErr)
	}
	t.Cleanup(func() { c.Conn.Close() })
	t.Logf("probetest: group %s not routable (%v); probing over loopback multicast", group, routeErr)
	return c
}

// routeSource returns the source address the OS would use to send to gip
// (a UDP connect performs the route lookup without sending anything).
func routeSource(gip net.IP) (net.IP, error) {
	d, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: gip, Port: 9})
	if err != nil {
		return nil, err
	}
	defer d.Close()
	src := d.LocalAddr().(*net.UDPAddr).IP
	if src == nil || src.IsUnspecified() {
		return nil, fmt.Errorf("no source address for %s", gip)
	}
	// Trial send (empty datagram to the discard port, never the responder's
	// port): some stacks accept the connect and only fail the sendto.
	if _, err := d.Write(nil); err != nil {
		return nil, err
	}
	return src, nil
}

// newLoopbackClient binds 127.0.0.1 and pins outgoing multicast to the
// loopback interface, verified with a trial send.
func newLoopbackClient(gip net.IP) (*Client, error) {
	lo, err := loopbackMulticastInterface()
	if err != nil {
		return nil, err
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(c)
	if err := pc.SetMulticastInterface(lo); err != nil {
		c.Close()
		return nil, fmt.Errorf("IP_MULTICAST_IF %s: %w", lo.Name, err)
	}
	_ = pc.SetMulticastLoopback(true)
	if _, err := c.WriteToUDP(nil, &net.UDPAddr{IP: gip, Port: 9}); err != nil {
		c.Close()
		return nil, fmt.Errorf("send via %s: %w", lo.Name, err)
	}
	return &Client{Conn: c, AdvertiseIP: "127.0.0.1", Path: "loopback"}, nil
}

func loopbackMulticastInterface() (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for i := range ifaces {
		f := ifaces[i].Flags
		if f&net.FlagLoopback != 0 && f&net.FlagUp != 0 && f&net.FlagMulticast != 0 {
			return &ifaces[i], nil
		}
	}
	return nil, fmt.Errorf("no up, multicast-capable loopback interface")
}

// Send writes payload to group:port. A failure is fatal: NewClient already
// proved the path can send.
func (c *Client) Send(t testing.TB, group string, port int, payload string) {
	t.Helper()
	if _, err := c.Conn.WriteToUDP([]byte(payload), &net.UDPAddr{IP: net.ParseIP(group), Port: port}); err != nil {
		t.Fatalf("probetest: send to %s:%d via %s path: %v", group, port, c.Path, err)
	}
}

// Read returns one datagram and its source, or a nil source on timeout or
// error (the caller decides whether silence is the expectation).
func (c *Client) Read(t testing.TB, d time.Duration) ([]byte, *net.UDPAddr) {
	t.Helper()
	if err := c.Conn.SetReadDeadline(time.Now().Add(d)); err != nil {
		t.Fatalf("probetest: set read deadline: %v", err)
	}
	buf := make([]byte, 2048)
	n, from, err := c.Conn.ReadFromUDP(buf)
	if err != nil {
		return nil, nil
	}
	return buf[:n], from
}
