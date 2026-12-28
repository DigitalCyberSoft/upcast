package cast

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"time"

	"github.com/vishen/go-chromecast/dns"
)

// DefaultCastPort is the castv2 TLS port on cast devices.
const DefaultCastPort = 8009

// Device describes a Google Cast device on the LAN (discovered via mDNS or
// given explicitly with DeviceFromAddr).
type Device struct {
	Name       string            // friendly name ("fn"), falls back to the mDNS host
	Host       string            // mDNS host name
	Addr       string            // IPv4 (or IPv6) address, no brackets
	Port       int               // castv2 port, normally 8009
	UUID       string            // device id ("id")
	DeviceType string            // model ("md"), e.g. "Google TV Streamer"
	Status     string            // device status ("st")
	Info       map[string]string // raw mDNS info fields
}

// FriendlyName returns the device's friendly name.
func (d Device) FriendlyName() string { return d.Name }

// Address returns "host:port" suitable for dialing (and for serving URLs the
// device can reach: see LocalIP).
func (d Device) Address() string {
	return net.JoinHostPort(d.Addr, strconv.Itoa(d.Port))
}

// HasVideoOutput reports whether the device's mDNS "ca" capability bitmask
// advertises video output (0x01 video out, 0x02 audio out). A device without
// a "ca" field is treated as video-capable - capabilitiesString defaults
// unknown devices to "video_out audio_out" - while an audio-only speaker
// ("ca" = audio_out without video_out) returns false. The session uses this
// to gate AC3 passthrough: only a video-capable device's HDMI sink can decode
// AC3, so advertising ac3 to an audio-only speaker would yield silence.
func (d Device) HasVideoOutput() bool {
	ca := 0
	if v, ok := d.Info["ca"]; ok {
		if n, err := strconv.Atoi(v); err == nil {
			ca = n
		}
	}
	return ca&0x01 != 0 || ca == 0
}

// Capabilities returns the device's mDNS capability fields as sorted
// "key=value" strings (e.g. "ca=5", "st=1"). "ca" is the cast capability
// bitmask: 0x01 video out, 0x02 audio out, 0x04 video in, 0x08 audio in.
func (d Device) Capabilities() []string {
	keys := make([]string, 0, len(d.Info))
	for k := range d.Info {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+d.Info[k])
	}
	return out
}

// entrySource is the mDNS entry producer, injectable for tests.
type entrySource func(ctx context.Context, iface *net.Interface) (<-chan dns.CastEntry, error)

// Discover finds all Google Cast devices on the LAN via mDNS and returns
// whatever was found when ctx ends (pass a timeout context). An empty result
// with nil error means no devices were found; the returned slice is deduped
// by device UUID.
func Discover(ctx context.Context) ([]Device, error) {
	return discover(ctx, dns.DiscoverCastDNSEntries)
}

// DiscoverWithTimeout is Discover with a fixed discovery window.
func DiscoverWithTimeout(timeout time.Duration) ([]Device, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return Discover(ctx)
}

// DiscoverDeviceByName finds the first device whose friendly name, mDNS host
// or address matches name. Discovery runs until ctx ends.
func DiscoverDeviceByName(ctx context.Context, name string) (Device, error) {
	devs, err := Discover(ctx)
	if err != nil {
		return Device{}, err
	}
	for _, d := range devs {
		if d.Name == name || d.Host == name || d.Addr == name || d.UUID == name {
			return d, nil
		}
	}
	return Device{}, fmt.Errorf("cast: no device named %q found (found %d device(s))", name, len(devs))
}

// DeviceFromAddr builds a Device from an explicit "host:port" (or "host")
// address, skipping mDNS discovery. Port defaults to DefaultCastPort. This is
// the documented fallback for tests and for pre-configured setups.
func DeviceFromAddr(addr string) (Device, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		host, portStr = addr, ""
	}
	if host == "" {
		return Device{}, fmt.Errorf("cast: empty device address %q", addr)
	}
	port := DefaultCastPort
	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil {
			return Device{}, fmt.Errorf("cast: invalid port in %q: %v", addr, err)
		}
		port = p
	}
	return Device{Name: host, Addr: host, Port: port, Info: map[string]string{}}, nil
}

// LocalIP returns the local IP address that is reachable towards target
// (i.e. the address a cast device should use to fetch media served by this
// host). Answers the castGetValidIpRoute RPC. Falls back to 127.0.0.1 when
// no route can be determined.
func LocalIP(target string) string {
	if target == "" {
		target = "8.8.8.8"
	}
	conn, err := net.Dial("udp", net.JoinHostPort(target, "80"))
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	if udp, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return udp.IP.String()
	}
	return "127.0.0.1"
}

func discover(ctx context.Context, src entrySource) ([]Device, error) {
	ch, err := src(ctx, nil)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []Device
	for e := range ch {
		d := deviceFromEntry(e)
		if d.UUID != "" {
			if seen[d.UUID] {
				continue
			}
			seen[d.UUID] = true
		}
		out = append(out, d)
	}
	return out, nil
}

func deviceFromEntry(e dns.CastEntry) Device {
	d := Device{
		Name:       e.DeviceName,
		Host:       e.Host,
		Port:       e.Port,
		UUID:       e.UUID,
		DeviceType: e.Device,
		Status:     e.Status,
		Info:       e.InfoFields,
	}
	if e.AddrV4 != nil {
		d.Addr = e.AddrV4.String()
	} else if e.AddrV6 != nil {
		d.Addr = e.AddrV6.String()
	}
	if d.Name == "" {
		d.Name = d.Host
	}
	if d.Info == nil {
		d.Info = map[string]string{}
	}
	return d
}
