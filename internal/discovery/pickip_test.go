package discovery

import (
	"net"
	"testing"
)

func ipnet(s string) net.Addr {
	ip, n, _ := net.ParseCIDR(s)
	n.IP = ip
	return n
}

// A Tailscale address listed before the LAN one must not be advertised: a TV
// off the tailnet cannot reach it.
func TestPickLANIPv4PrefersPrivateOverTailscale(t *testing.T) {
	got := pickLANIPv4([]net.Addr{ipnet("127.0.0.1/8"), ipnet("100.64.5.44/32"), ipnet("192.168.1.51/24")})
	if got != "192.168.1.51" {
		t.Fatalf("picked %q, want 192.168.1.51", got)
	}
}

func TestPickLANIPv4FallsBackWhenNoPrivate(t *testing.T) {
	got := pickLANIPv4([]net.Addr{ipnet("127.0.0.1/8"), ipnet("169.254.3.4/16"), ipnet("100.64.5.44/32")})
	if got != "100.64.5.44" {
		t.Fatalf("picked %q, want the non-private fallback 100.64.5.44", got)
	}
}
