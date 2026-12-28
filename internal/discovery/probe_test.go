package discovery

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/discovery/probetest"
)

// TestStartDisabled asserts the default-off contract: a disabled responder
// never touches the network.
func TestStartDisabled(t *testing.T) {
	r, err := Start(context.Background(), ProbeConfig{})
	if err != nil {
		t.Fatalf("Start(disabled): %v", err)
	}
	if r != nil {
		r.Close()
		t.Fatalf("Start(disabled) returned a responder; want nil")
	}
}

// TestStartInvalidGroup asserts a malformed group is rejected before any
// socket is bound.
func TestStartInvalidGroup(t *testing.T) {
	_, err := Start(context.Background(), ProbeConfig{Enabled: true, Group: "not-an-ip"})
	if err == nil {
		t.Fatalf("Start(invalid group) succeeded; want error")
	}
}

// TestProbeResponseBytes locks the exact probeResponse wire shape the app's
// MulticastDiscovery parses: {"event":"probeResponse","name":"<name>"} with
// a trailing newline (same as the validated tests/proberespond tool).
func TestProbeResponseBytes(t *testing.T) {
	r := &ProbeResponder{cfg: ProbeConfig{Name: "living-room"}}
	want := "{\"event\":\"probeResponse\",\"name\":\"living-room\"}\n"
	if got := string(r.reply()); got != want {
		t.Fatalf("reply = %q; want %q", got, want)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(r.reply()))), &m); err != nil {
		t.Fatalf("reply is not JSON: %v", err)
	}
	if m["event"] != "probeResponse" {
		t.Fatalf("reply event = %q; want probeResponse", m["event"])
	}
	if m["name"] != "living-room" {
		t.Fatalf("reply name = %q; want living-room", m["name"])
	}
}

// TestIsProbe documents the probe matcher's tolerance: the app sends
// {"event":"probe"}\n (trailing newline included) and the matcher is the
// same loose containment check the validated rig tool used.
func TestIsProbe(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"{\"event\":\"probe\"}\n", true},
		{"{\"event\":\"probe\"}", true},
		{"{\"event\":\"probe\"}\r\n", true},
		{"hello", false},
		{"", false},
		{"{\"event\":\"somethingElse\"}\n", false},
	}
	for _, c := range cases {
		if got := isProbe(c.msg); got != c.want {
			t.Errorf("isProbe(%q) = %v; want %v", c.msg, got, c.want)
		}
	}
}

// startResponder starts an enabled responder on OS-assigned ports (never the
// live 5557/5556) replying FROM advertise, and returns it with its probe
// (receive) port and reply-socket address.
func startResponder(t *testing.T, name, advertise string) (*ProbeResponder, int, *net.UDPAddr) {
	t.Helper()
	cfg := DefaultProbeConfig()
	cfg.Enabled = true
	cfg.Port = 0 // OS-assigned (ephemeral; test-only)
	cfg.Name = name
	cfg.AdvertiseIP = advertise
	r, err := Start(context.Background(), cfg)
	if err != nil {
		t.Skipf("multicast unavailable in this environment: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	port := r.recv.LocalAddr().(*net.UDPAddr).Port
	if port == 0 {
		t.Fatal("responder bound no port")
	}
	from := r.send.LocalAddr().(*net.UDPAddr)
	if from.Port == 0 {
		t.Fatal("reply socket bound no port")
	}
	return r, port, from
}

// assertReply checks the probeResponse bytes and that it came FROM the
// advertise socket - the exact invariant the app depends on (it takes the
// reply's source IP for /status and cast LOAD URLs) - not from the
// multicast socket.
func assertReply(t *testing.T, got []byte, src, wantFrom *net.UDPAddr, name string) {
	t.Helper()
	if src == nil {
		t.Fatalf("no probeResponse within the deadline (reply socket %s)", wantFrom)
	}
	want := "{\"event\":\"probeResponse\",\"name\":\"" + name + "\"}\n"
	if string(got) != want {
		t.Fatalf("reply = %q; want %q", got, want)
	}
	if !src.IP.Equal(wantFrom.IP) || src.Port != wantFrom.Port {
		t.Fatalf("reply source = %v; want %s (the advertise socket)", src, wantFrom)
	}
}

// TestProbeResponderLoop runs the full multicast discovery round trip: a
// probe sent to the group is answered with the probeResponse JSON, FROM the
// advertise address. The advertise address is the one probetest pairs with
// the probe's path (the routed interface's address, or 127.0.0.1 over
// loopback multicast), so the unicast reply is routable on every OS.
func TestProbeResponderLoop(t *testing.T) {
	group := DefaultProbeGroup
	client := probetest.NewClient(t, group)
	_, port, wantFrom := startResponder(t, "loop-test", client.AdvertiseIP)

	client.Send(t, group, port, probetest.Probe)
	got, src := client.Read(t, 5*time.Second)
	assertReply(t, got, src, wantFrom, "loop-test")
}

// TestProbeResponderIgnoresUnrelated asserts only probe-shaped datagrams
// are answered: an unrelated datagram to the group gets no reply, while a
// probe from the same socket does (so the silence is not vacuous - a wrong
// reply would have been routable to, and read by, this socket).
func TestProbeResponderIgnoresUnrelated(t *testing.T) {
	group := DefaultProbeGroup
	client := probetest.NewClient(t, group)
	_, port, wantFrom := startResponder(t, "ignore-test", client.AdvertiseIP)

	client.Send(t, group, port, "hello there\n")
	if got, src := client.Read(t, 500*time.Millisecond); src != nil {
		t.Fatalf("unrelated datagram was answered (%q from %v); want no reply", got, src)
	}

	client.Send(t, group, port, probetest.Probe)
	got, src := client.Read(t, 5*time.Second)
	assertReply(t, got, src, wantFrom, "ignore-test")
}

// TestProbeResponderUnicastLoopback exercises the receive/match/reply logic
// without depending on the host's multicast support, so it runs (never
// skips) on every OS: the receive socket is bound 0.0.0.0:<port> and so also
// accepts a unicast datagram to 127.0.0.1:<port>; the reply must come from
// the 127.0.0.1 advertise socket. Unrelated datagrams are ignored here too.
func TestProbeResponderUnicastLoopback(t *testing.T) {
	_, port, wantFrom := startResponder(t, "unicast-test", "127.0.0.1")
	if !wantFrom.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("reply socket bound %v; want 127.0.0.1 (the advertise address)", wantFrom)
	}

	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("client socket: %v", err)
	}
	defer c.Close()
	client := &probetest.Client{Conn: c, AdvertiseIP: "127.0.0.1", Path: "unicast"}

	client.Send(t, "127.0.0.1", port, "hello there\n")
	if got, src := client.Read(t, 500*time.Millisecond); src != nil {
		t.Fatalf("unrelated datagram was answered (%q from %v); want no reply", got, src)
	}
	client.Send(t, "127.0.0.1", port, probetest.Probe)
	got, src := client.Read(t, 5*time.Second)
	assertReply(t, got, src, wantFrom, "unicast-test")
}

// TestFirstLANIPv4 asserts the advertise-address default is sane: empty
// (no LAN interface) or a non-loopback IPv4 literal.
func TestFirstLANIPv4(t *testing.T) {
	ip := firstLANIPv4()
	if ip == "" {
		t.Skip("no LAN IPv4 on this machine")
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() == nil {
		t.Fatalf("firstLANIPv4() = %q; want an IPv4 literal", ip)
	}
	if parsed.IsLoopback() {
		t.Fatalf("firstLANIPv4() = %q; want a non-loopback address", ip)
	}
}
