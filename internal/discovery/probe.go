// Package discovery implements LAN discovery services for mobile clients:
// the UDP multicast probe responder the native Android app's
// MulticastDiscovery expects. The app
// probes the group 238.255.255.250:5557 with {"event":"probe"} and accepts
// event=="probeResponse", taking the reply's SOURCE IP as the server base
// for /status and the cast LOAD media URLs.
//
// Upcast had no probe responder before, so native
// discovery had no server side to answer; the responder here closes that so
// LAN discovery works without manual IP entry, alongside the existing
// /mobile-client and manual-entry fallbacks. Default-off: nothing binds
// unless the host enables it (current behavior unchanged).
//
// The responder is faithful to the validated tests/proberespond rig tool
// (multicast join for receive, SO_REUSEADDR co-bind of a LAN-reachable
// address for the reply source), minus the manual LAN-IP argument - the
// reply source defaults to the first non-loopback IPv4.
package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/ipv4"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/log"
)

const (
	// DefaultProbeGroup is the multicast group the Android app's
	// MulticastDiscovery sends probes to.
	DefaultProbeGroup = "238.255.255.250"
	// DefaultProbePort is the UDP probe port - 5557, shared with the HTTP
	// surface per the app's port constants (the app probes 5557 and
	// fingerprints /status on 5556 and 5557).
	DefaultProbePort = 5557
)

const ns = "upcast:discovery"

// ProbeConfig configures the multicast probe responder. Zero value is
// disabled; DefaultProbeConfig returns the defaults.
type ProbeConfig struct {
	// Enabled gates the responder; false (the default) keeps current
	// behavior - no UDP sockets are created.
	Enabled bool
	// Port is the UDP port the responder joins the probe group on and
	// replies from (default 5557; tests use an OS-assigned port).
	Port int
	// Group is the probe multicast group (default 238.255.255.250).
	Group string
	// Name is the identity announced in probeResponse (the app shows it
	// in its device list; default: the machine hostname). Wire the
	// /status computer name (keystone COMPUTER_NAME setting) for a
	// consistent display name.
	Name string
	// AdvertiseIP pins the reply source address - the mobile app takes
	// the reply's source IP and builds cast LOAD media URLs from it, so
	// it must be a LAN-reachable IPv4, never loopback/NAT. Empty selects
	// the first non-loopback IPv4; falls back to 0.0.0.0.
	AdvertiseIP string
}

// DefaultProbeConfig returns the responder defaults (disabled).
func DefaultProbeConfig() ProbeConfig {
	host, _ := os.Hostname()
	return ProbeConfig{
		Port:  DefaultProbePort,
		Group: DefaultProbeGroup,
		Name:  host,
	}
}

// FromServerConfig maps the server config (internal/config) onto a probe
// configuration - the host-main integration seam: the gitignored
// cmd/upcast/main.go (and any other host) starts the responder with
// discovery.Start(ctx, discovery.FromServerConfig(config.Load())).
// Zero fields fall back to the discovery defaults.
func FromServerConfig(c config.Config) ProbeConfig {
	cfg := DefaultProbeConfig()
	cfg.Enabled = c.ProbeResponder
	if c.ProbePort != 0 {
		cfg.Port = c.ProbePort
	}
	if c.ProbeGroup != "" {
		cfg.Group = c.ProbeGroup
	}
	if c.ProbeName != "" {
		cfg.Name = c.ProbeName
	}
	if c.ProbeAdvertiseIP != "" {
		cfg.AdvertiseIP = c.ProbeAdvertiseIP
	}
	return cfg
}

// ProbeResponder answers the mobile app's LAN discovery probes: it joins
// the probe multicast group on the probe port (receive) and replies from a
// LAN-reachable address (send), so the app's MulticastDiscovery learns a
// usable server base.
type ProbeResponder struct {
	cfg  ProbeConfig
	recv *net.UDPConn // group membership + probe receive
	send *net.UDPConn // reply socket (LAN-reachable source)
	once sync.Once
	done chan struct{}
	wg   sync.WaitGroup
}

// Start launches the responder. When cfg.Enabled is false (the default-off
// contract) it returns nil, nil without touching the network. Close stops
// it; the responder is not restarted after Close.
func Start(ctx context.Context, cfg ProbeConfig) (*ProbeResponder, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	def := DefaultProbeConfig()
	// Port is deliberately NOT defaulted here: 0 is meaningful (the net
	// layer assigns an ephemeral port - the tests rely on it). Host mains
	// get the 5557 default from config.Load/FromServerConfig.
	if cfg.Group == "" {
		cfg.Group = def.Group
	}
	if cfg.Name == "" {
		cfg.Name = def.Name
	}
	group := net.ParseIP(cfg.Group)
	if group == nil {
		return nil, fmt.Errorf("discovery: invalid probe group %q", cfg.Group)
	}

	p := &ProbeResponder{cfg: cfg, done: make(chan struct{})}

	// Receive: join the probe group (binds 0.0.0.0:<port> and adds the
	// membership), so probes from the app (and from an emulator whose
	// slirp forwards them to the host) are received.
	recv, err := net.ListenMulticastUDP("udp4", nil, &net.UDPAddr{IP: group, Port: cfg.Port})
	if err != nil {
		return nil, fmt.Errorf("discovery: join probe group %s:%d: %w", cfg.Group, cfg.Port, err)
	}
	p.recv = recv

	// Cross-platform reception fix. ListenMulticastUDP is convenience-grade
	// (its own docs point to golang.org/x/net/ipv4 for real use): it (1)
	// forces IP_MULTICAST_LOOP off, which on Windows - where the option is
	// enforced on the RECEIVE side, unlike the send-side BSD/Linux semantics
	// - drops same-host probes outright, and (2) joins the group on only the
	// single "system-assigned" interface, which macOS/Windows bind the
	// membership to strictly (Linux delivers INADDR_ANY joins far more
	// liberally). Both leave the responder deaf to the app's probe on
	// macOS/Windows while it works on Linux. Re-enable loopback and join the
	// group on every up, multicast-capable interface so the probe is received
	// no matter which interface it arrives or loops back on.
	pc4 := ipv4.NewPacketConn(recv)
	_ = pc4.SetMulticastLoopback(true)
	if ifaces, ierr := net.Interfaces(); ierr == nil {
		for i := range ifaces {
			ifi := &ifaces[i]
			if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 {
				continue
			}
			// Best-effort: an interface may already hold the membership
			// (ListenMulticastUDP joined one) or refuse it; either is fine as
			// long as at least one usable interface carries the group.
			_ = pc4.JoinGroup(ifi, &net.UDPAddr{IP: group})
		}
	}

	// Send: the reply must come FROM a LAN-reachable address (the app
	// takes the source IP; the emulator-guest side only ever has
	// 127.0.0.1/10.0.2.x to source from). SO_REUSEADDR lets the reply
	// socket co-bind <advertise>:<port> while the multicast socket holds
	// 0.0.0.0:<port>.
	advertise := cfg.AdvertiseIP
	if advertise == "" {
		advertise = firstLANIPv4()
		if advertise == "" {
			advertise = "0.0.0.0"
		}
	}
	lc := net.ListenConfig{
		Control: setReuseAddr,
	}
	pc, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort(advertise, strconv.Itoa(cfg.Port)))
	if err != nil {
		recv.Close()
		return nil, fmt.Errorf("discovery: bind reply socket on %s:%d: %w", advertise, cfg.Port, err)
	}
	p.send = pc.(*net.UDPConn)

	// Log the bound ports, not cfg.Port: with Port 0 the OS assigns them
	// (and the two sockets get different ones), so cfg.Port would read ":0".
	log.Infof(ns, "probe responder on %s:%d (multicast), replying FROM %s",
		cfg.Group, recv.LocalAddr().(*net.UDPAddr).Port, p.send.LocalAddr())
	p.wg.Add(1)
	go p.serve()
	return p, nil
}

// Close stops the responder and its sockets (idempotent).
func (p *ProbeResponder) Close() error {
	if p == nil {
		return nil
	}
	p.once.Do(func() { close(p.done) })
	p.recv.Close()
	p.send.Close()
	p.wg.Wait()
	return nil
}

// serve reads probe datagrams and answers them from the reply socket.
func (p *ProbeResponder) serve() {
	defer p.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, addr, err := p.recv.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-p.done:
				return
			default:
			}
			log.Errorf(ns, "probe recv: %v", err)
			continue
		}
		msg := strings.TrimSpace(string(buf[:n]))
		if !isProbe(msg) {
			continue
		}
		if _, err := p.send.WriteToUDP(p.reply(), addr); err != nil {
			log.Errorf(ns, "probe reply to %s: %v", addr, err)
			continue
		}
		log.Debugf(ns, "probe from %s: %s", addr, msg)
	}
}

// isProbe matches the app's discovery probe ({"event":"probe"}\n). The
// containment check is deliberately loose - identical to the validated
// tests/proberespond rig tool - so probes with trailing whitespace/newline
// (the app appends "\n"; emulator slirp forwards datagrams verbatim) and
// future probe shapes all answer.
func isProbe(msg string) bool {
	return strings.Contains(msg, "probe")
}

// reply builds the probeResponse datagram (event=="probeResponse" is what
// the app's MulticastDiscovery accepts; the name is shown in its device
// list).
func (p *ProbeResponder) reply() []byte {
	b, _ := json.Marshal(map[string]string{"event": "probeResponse", "name": p.cfg.Name})
	return append(b, '\n')
}

// firstLANIPv4 returns the reply address (pickLANIPv4: a private LAN address first) - the same
// enumeration the keystone /mobile-client endpoint advertises - or "" when
// the machine has none.
func firstLANIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	return pickLANIPv4(addrs)
}

// pickLANIPv4 picks the reply address the TV can reach: a private LAN address
// (10/8, 172.16/12, 192.168/16) first. Interface order alone is not enough: on a
// host running Tailscale, tailscale0 (100.64/10) can list before the Wi-Fi or
// Ethernet interface, and a TV off the tailnet then learned an address it could
// never load (the receiver hung on a blank screen, and every merged-library fetch
// to it stalled). Anything else non-loopback is the fallback.
func pickLANIPv4(addrs []net.Addr) string {
	var fallback string
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if ip4.IsPrivate() {
			return ip4.String()
		}
		if fallback == "" {
			fallback = ip4.String()
		}
	}
	return fallback
}
