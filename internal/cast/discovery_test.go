package cast

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/vishen/go-chromecast/dns"
)

// TestDiscovery maps mDNS entries to Devices: name fallback, UUID dedupe,
// capabilities, address/port mapping.
func TestDiscovery(t *testing.T) {
	src := func(ctx context.Context, iface *net.Interface) (<-chan dns.CastEntry, error) {
		ch := make(chan dns.CastEntry, 3)
		go func() {
			ch <- dns.CastEntry{
				AddrV4:     net.ParseIP("10.0.0.5"),
				Port:       8009,
				Name:       "host-1.local",
				Host:       "host-1.local",
				DeviceName: "Living Room TV",
				UUID:       "uuid-abc",
				Device:     "Google TV Streamer",
				Status:     "1",
				InfoFields: map[string]string{
					"fn": "Living Room TV",
					"ca": "5",
					"md": "Google TV Streamer",
					"st": "1",
				},
			}
			// second entry: no friendly name -> falls back to host
			ch <- dns.CastEntry{
				AddrV4:     net.ParseIP("10.0.0.6"),
				Port:       8009,
				Name:       "host-2.local",
				Host:       "host-2.local",
				UUID:       "uuid-def",
				InfoFields: map[string]string{},
			}
			// duplicate UUID of the first entry -> deduped
			ch <- dns.CastEntry{
				AddrV4:     net.ParseIP("10.0.0.5"),
				Port:       8009,
				Name:       "host-1.local",
				Host:       "host-1.local",
				DeviceName: "Living Room TV",
				UUID:       "uuid-abc",
			}
			close(ch)
		}()
		return ch, nil
	}

	devs, err := discover(context.Background(), src)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(devs) != 2 {
		t.Fatalf("expected 2 devices after dedupe, got %d: %+v", len(devs), devs)
	}

	d := devs[0]
	if d.Name != "Living Room TV" || d.Host != "host-1.local" {
		t.Errorf("name mapping wrong: %+v", d)
	}
	if d.Addr != "10.0.0.5" || d.Port != 8009 {
		t.Errorf("address mapping wrong: %+v", d)
	}
	if d.UUID != "uuid-abc" || d.DeviceType != "Google TV Streamer" {
		t.Errorf("uuid/device type wrong: %+v", d)
	}
	if d.Address() != "10.0.0.5:8009" {
		t.Errorf("Address() = %q", d.Address())
	}
	caps := d.Capabilities()
	if len(caps) != 4 || caps[0] != "ca=5" || caps[3] != "st=1" {
		t.Errorf("Capabilities() = %v (want sorted key=value list)", caps)
	}

	if devs[1].Name != "host-2.local" || devs[1].Addr != "10.0.0.6" {
		t.Errorf("name fallback wrong: %+v", devs[1])
	}
}

// TestDiscoverySourceError propagates mDNS setup failures.
func TestDiscoverySourceError(t *testing.T) {
	src := func(ctx context.Context, iface *net.Interface) (<-chan dns.CastEntry, error) {
		return nil, errFake("mdns setup failed")
	}
	if _, err := discover(context.Background(), src); err == nil {
		t.Fatal("expected error from discovery source")
	}
}

// TestDeviceFromAddr covers the explicit-address fallback used by tests and
// pre-configured setups.
func TestDeviceFromAddr(t *testing.T) {
	d, err := DeviceFromAddr("192.168.1.114:8009")
	if err != nil {
		t.Fatalf("DeviceFromAddr: %v", err)
	}
	if d.Addr != "192.168.1.114" || d.Port != 8009 {
		t.Errorf("got %+v", d)
	}

	d, err = DeviceFromAddr("192.168.1.114") // no port -> default 8009
	if err != nil {
		t.Fatalf("DeviceFromAddr (no port): %v", err)
	}
	if d.Port != DefaultCastPort {
		t.Errorf("default port: got %d", d.Port)
	}

	if _, err = DeviceFromAddr("192.168.1.114:notaport"); err == nil {
		t.Error("expected error for invalid port")
	}
	if _, err = DeviceFromAddr(":8009"); err == nil {
		t.Error("expected error for empty host")
	}
}

// TestLocalIP returns something that parses as an IP (127.0.0.1 when no
// route is available, which is fine for a fallback).
func TestLocalIP(t *testing.T) {
	ip := LocalIP("")
	if net.ParseIP(ip) == nil {
		t.Fatalf("LocalIP() = %q is not an IP", ip)
	}
	if strings.Contains(ip, " ") {
		t.Fatalf("LocalIP() = %q contains whitespace", ip)
	}
}

func errFake(msg string) error { return &fakeErr{msg} }

type fakeErr struct{ msg string }

func (e *fakeErr) Error() string { return e.msg }

// TestHasVideoOutput: the "ca" bitmask gates AC3 passthrough - only
// video-capable devices (0x01 video out) get the AC3-capable profile, while
// audio-only speakers (0x02 audio out) never do. Missing "ca" is treated as
// video-capable (the capabilitiesString fallback).
func TestHasVideoOutput(t *testing.T) {
	cases := []struct {
		name string
		info map[string]string
		want bool
	}{
		{"video+audio (chromecast)", map[string]string{"ca": "5"}, true},
		{"video only", map[string]string{"ca": "1"}, true},
		{"audio only (chromecast audio)", map[string]string{"ca": "2"}, false},
		{"no bits set", map[string]string{"ca": "0"}, true},
		{"missing ca", nil, true},
		{"garbage ca", map[string]string{"ca": "zz"}, true},
	}
	for _, c := range cases {
		d := Device{Info: c.info}
		if got := d.HasVideoOutput(); got != c.want {
			t.Errorf("%s: HasVideoOutput() = %v, want %v", c.name, got, c.want)
		}
	}
}
