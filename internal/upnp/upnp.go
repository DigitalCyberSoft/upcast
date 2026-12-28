// Package upnp implements optional UPnP-IGD port forwarding (issue #48):
// when enabled, the server discovers the router's Internet Gateway Device
// over SSDP, adds a TCP port map for the media/stream port with a lease and
// periodic renewal, and removes the map on shutdown. It is strictly opt-in
// (UPCAST_UPNP=1 or the UPNP_ENABLED setting) and defaults off: when not
// enabled the manager is never constructed, so there is no SSDP traffic and
// zero behavioral change.
//
// The order of the calls is that of miniupnpc's client (discover -> valid IGD
// -> external IP -> AddPortMapping with a lease -> DeletePortMapping on
// teardown) via github.com/huin/goupnp (pure Go, no cgo): a lease serves as
// the crash backstop (a SIGKILLed server's map self-expires), while an
// explicit renewal loop at half the lease keeps the map alive while the
// server runs. The external IP is classified against RFC1918 and CGNAT
// (100.64.0.0/10) so a double-NAT / carrier-grade link is reported as
// "cgnat" instead of a false success.
package upnp

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/huin/goupnp"
	"github.com/huin/goupnp/dcps/internetgateway1"
	"github.com/huin/goupnp/dcps/internetgateway2"
)

const ns = "upcast:upnp"

// Remote-access states. The keystone /status surface maps these to
// remoteAccessState strings for the PWA's Settings row.
const (
	StateDisabled    = "disabled"    // UPnP not enabled (manager not constructed)
	StateDiscovering = "discovering" // searching for an IGD
	StateMapped      = "mapped"      // port mapped; public URL available
	StateCGNAT       = "cgnat"       // mapped, but the external IP is private/CGNAT - not publicly reachable
	StateNoIGD       = "no-igd"      // no usable IGD found (router UPnP off / SSDP blocked)
	StateError       = "error"       // discovery or mapping failed; see Reason
)

// RemoteAccessStatus is a mutex-guarded snapshot of the port-map manager.
type RemoteAccessStatus struct {
	State        string `json:"state"`
	PublicURL    string `json:"publicUrl,omitempty"`
	ExternalIP   string `json:"externalIp,omitempty"`
	ExternalPort int    `json:"externalPort,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// igd is the subset of the goupnp WANIPConnection1/2 + WANPPPConnection1
// clients the manager uses. Abstracted so tests can inject a fake.
type igd interface {
	GetExternalIPAddressCtx(ctx context.Context) (string, error)
	AddPortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string, internalPort uint16, internalClient string, enabled bool, description string, leaseDuration uint32) error
	DeletePortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string) error
	// RouterHost is the IGD's LAN address (the device location URL host) -
	// used to pick the internal client IP on the same subnet.
	RouterHost() string
	// LocalAddr is the local interface the IGD was discovered through
	// (preferred internal client IP; empty when unknown).
	LocalAddr() net.IP
}

// wanClient adapts a concrete goupnp client to the igd interface. All three
// concrete types (WANIPConnection1/2, WANPPPConnection1) embed
// goupnp.ServiceClient and share identical method signatures, so one adapter
// with closures covers them.
type wanClient struct {
	svc            goupnp.ServiceClient
	getExternalIP  func(ctx context.Context) (string, error)
	addPortMapping func(ctx context.Context, remoteHost string, externalPort uint16, protocol string, internalPort uint16, internalClient string, enabled bool, description string, leaseDuration uint32) error
	deleteMapping  func(ctx context.Context, remoteHost string, externalPort uint16, protocol string) error
}

func (w *wanClient) GetExternalIPAddressCtx(ctx context.Context) (string, error) {
	return w.getExternalIP(ctx)
}

func (w *wanClient) AddPortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string, internalPort uint16, internalClient string, enabled bool, description string, leaseDuration uint32) error {
	return w.addPortMapping(ctx, remoteHost, externalPort, protocol, internalPort, internalClient, enabled, description, leaseDuration)
}

func (w *wanClient) DeletePortMappingCtx(ctx context.Context, remoteHost string, externalPort uint16, protocol string) error {
	return w.deleteMapping(ctx, remoteHost, externalPort, protocol)
}

func (w *wanClient) RouterHost() string {
	if w.svc.Location != nil {
		return w.svc.Location.Hostname()
	}
	return ""
}

func (w *wanClient) LocalAddr() net.IP { return w.svc.LocalAddr() }

func wrapIGD2(c *internetgateway2.WANIPConnection2) *wanClient {
	return &wanClient{svc: c.ServiceClient, getExternalIP: c.GetExternalIPAddressCtx, addPortMapping: c.AddPortMappingCtx, deleteMapping: c.DeletePortMappingCtx}
}

func wrapIGD1(c *internetgateway1.WANIPConnection1) *wanClient {
	return &wanClient{svc: c.ServiceClient, getExternalIP: c.GetExternalIPAddressCtx, addPortMapping: c.AddPortMappingCtx, deleteMapping: c.DeletePortMappingCtx}
}

func wrapPPP1(c *internetgateway1.WANPPPConnection1) *wanClient {
	return &wanClient{svc: c.ServiceClient, getExternalIP: c.GetExternalIPAddressCtx, addPortMapping: c.AddPortMappingCtx, deleteMapping: c.DeletePortMappingCtx}
}

// Defaults.
const (
	defaultLeaseSeconds = 3600 // lease served as the crash backstop
	defaultDescription  = "upcast"
	// discoverTimeout bounds the whole SSDP discovery pass. Each IGD variant
	// gets a share of it (goupnp's multicast wait is governed by ctx).
	discoverTimeout = 5 * time.Second
	// soapTimeout bounds a single SOAP call (some routers hang on a dead
	// control URL).
	soapTimeout = 3 * time.Second
	// Renew every half lease: a killed server's map self-expires within one
	// lease, and routers that ignore leases still get refreshed maps.
	// backoffBase/backoffCap bound the retry schedule for failed discovery
	// or mapping (no retries storm: 30s doubling, capped at 10m).
	backoffBase = 30 * time.Second
	backoffCap  = 10 * time.Minute
)

// Options configures a Manager. Port is required; everything else has a
// sane default.
type Options struct {
	// Port is the TCP port to map (external == internal). Required.
	Port int
	// LeaseSeconds is the mapping lease in seconds; renewed at half-life.
	// Default 3600.
	LeaseSeconds int
	// Description is the human-readable mapping description ("upcast").
	Description string
	// Discover finds IGD clients (default discoverIGD - SSDP multicast).
	// Injectable for tests.
	Discover func(ctx context.Context) ([]igd, error)
	// LANIPs enumerates the machine's candidate internal IPs (default
	// defaultLANIPs). Injectable for tests.
	LANIPs func() []net.IP
}

// mapping is one port map the manager added (or is trying to keep). Teardown
// deletes exactly these - "leave the router the way we found it".
type mapping struct {
	port  int
	proto string
}

// Manager owns the UPnP lifecycle: discovery, add, renew, delete. It mirrors
// the keystone loop shape (stopCh + closeOnce + wg): Start spawns the
// background loop, Close stops it and deletes the mappings it added.
type Manager struct {
	port         int
	leaseSeconds int
	description  string
	discover     func(ctx context.Context) ([]igd, error)
	lanIPs       func() []net.IP

	mu         sync.Mutex
	status     RemoteAccessStatus
	client     igd       // active IGD client (nil until discovered)
	internalIP string    // the internal client IP the maps point at
	mappings   []mapping // all added mappings (renewed together, deleted on Close)

	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// New creates a Manager (not yet started). Call Start to run it and Close to
// tear down the port maps.
func New(opts Options) *Manager {
	lease := opts.LeaseSeconds
	if lease <= 0 {
		lease = defaultLeaseSeconds
	}
	desc := opts.Description
	if desc == "" {
		desc = defaultDescription
	}
	discover := opts.Discover
	if discover == nil {
		discover = discoverIGD
	}
	lanIPs := opts.LANIPs
	if lanIPs == nil {
		lanIPs = defaultLANIPs
	}
	return &Manager{
		port:         opts.Port,
		leaseSeconds: lease,
		description:  desc,
		discover:     discover,
		lanIPs:       lanIPs,
		status:       RemoteAccessStatus{State: StateDiscovering},
		stopCh:       make(chan struct{}),
	}
}

// Start launches the discovery/renewal loop in the background. Safe to call
// once; Close stops the loop and removes the mappings.
func (m *Manager) Start() {
	m.wg.Add(1)
	go m.run()
}

// Close stops the loop and deletes every mapping the manager added
// (best-effort, short timeout - the lease is the backstop if the router is
// unreachable). Idempotent.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		close(m.stopCh)
		m.wg.Wait()
		m.deleteMappings()
	})
}

// Status returns the current snapshot.
func (m *Manager) Status() RemoteAccessStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// MapUDPRange adds UDP port maps for the inclusive [begin, end] range - the
// #49 seam. When WebRTC hosting (#49) pins pion's ICE UDP port range, calling
// this makes STUN observe an inbound-open binding so remote peers connect
// without a TURN relay; UPnP (#48) and TURN (#49) are two answers to the same
// symmetric-NAT problem. The added maps join the same renewal loop and are
// removed on Close. Best-effort: returns the first error, keeping any maps
// that succeeded.
func (m *Manager) MapUDPRange(begin, end int) error {
	if begin > end {
		return fmt.Errorf("upnp: empty UDP range %d..%d", begin, end)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for p := begin; p <= end; p++ {
		if err := m.addLocked(p, "UDP"); err != nil {
			return err
		}
	}
	return nil
}

// run is the background lifecycle: discover -> classify external IP -> add
// the TCP map, then renew at half lease. Any failure sets a clear state and
// is retried with bounded backoff (Close interrupts the wait).
func (m *Manager) run() {
	defer m.wg.Done()
	backoff := backoffBase
	for {
		if m.isMapped() {
			m.renew()
		} else {
			m.tryMap()
		}
		interval := time.Duration(m.leaseSeconds) * time.Second / 2
		if !m.isMapped() {
			// Failed attempt: retry sooner, doubling up to the cap. Once
			// mapped, settle into the half-lease renewal cadence.
			interval = backoff
			backoff *= 2
			if backoff > backoffCap {
				backoff = backoffCap
			}
		} else if backoff != backoffBase {
			backoff = backoffBase
		}
		select {
		case <-m.stopCh:
			return
		case <-time.After(interval):
		}
	}
}

// isMapped reports whether the last attempt left a working map (mapped or
// cgnat - cgnat is mapped, just not publicly reachable).
func (m *Manager) isMapped() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status.State == StateMapped || m.status.State == StateCGNAT
}

// tryMap runs one discovery+map pass. It never blocks on Close: every SOAP
// call is bounded by soapTimeout on a fresh context.
func (m *Manager) tryMap() {
	ctx, cancel := context.WithTimeout(context.Background(), discoverTimeout)
	defer cancel()

	clients, err := m.discover(ctx)
	if err != nil || len(clients) == 0 {
		m.setStatus(StateNoIGD, "", "", 0,
			"no UPnP-capable router found (is the router's UPnP option enabled? SSDP may also be blocked by a firewall); Tailscale stays the recommended way to reach this server remotely")
		return
	}

	m.mu.Lock()
	m.client = clients[0]
	routerHost := clients[0].RouterHost()
	discoveredAddr := clients[0].LocalAddr()
	m.mu.Unlock()

	// Classify the external IP: a private/CGNAT WAN address means the map
	// cannot be reached from the public internet (double-NAT / carrier NAT).
	extIP, err := m.externalIP()
	if err != nil {
		m.setStatus(StateError, "", "", 0, "router answered discovery but GetExternalIPAddress failed: "+err.Error())
		return
	}

	internalIP := m.pickInternalIP(routerHost, discoveredAddr)
	if internalIP == "" {
		m.setStatus(StateError, "", "", 0, "no internal LAN IP to map (only loopback/VPN addresses found)")
		return
	}

	m.mu.Lock()
	m.internalIP = internalIP
	m.mu.Unlock()

	// Idempotent: re-adding an identical map on restart is a clean replace on
	// the routers we care about; renewals are the same call.
	if err := m.addLocked(m.port, "TCP"); err != nil {
		m.setStatus(StateError, "", "", 0, "AddPortMapping failed: "+err.Error())
		return
	}

	if isPrivateOrCGNAT(net.ParseIP(extIP)) {
		m.setStatus(StateCGNAT, "http://"+extIP+":"+fmt.Sprint(m.port), extIP, m.port,
			"the router reports a private/CGNAT external IP (double-NAT or carrier-grade NAT) - this address is not reachable from the public internet; use Tailscale instead")
		return
	}
	m.setStatus(StateMapped, "http://"+extIP+":"+fmt.Sprint(m.port), extIP, m.port, "")
}

// externalIP asks the active IGD for its WAN address (bounded by soapTimeout
// on a fresh context so a stalled router cannot block Close).
func (m *Manager) externalIP() (string, error) {
	m.mu.Lock()
	client := m.client
	m.mu.Unlock()
	if client == nil {
		return "", fmt.Errorf("no IGD")
	}
	ctx, cancel := context.WithTimeout(context.Background(), soapTimeout)
	defer cancel()
	return client.GetExternalIPAddressCtx(ctx)
}

// renew re-issues every mapping on the active client (routers that ignore or
// cap leases still get refreshed; a failed renewal drops the state to error
// and the next tick re-discovers and re-adds).
func (m *Manager) renew() {
	m.mu.Lock()
	client := m.client
	maps := append([]mapping(nil), m.mappings...)
	m.mu.Unlock()
	if client == nil || len(maps) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), soapTimeout)
	defer cancel()
	m.mu.Lock()
	internalIP := m.internalIP
	m.mu.Unlock()
	for _, mp := range maps {
		if err := client.AddPortMappingCtx(ctx, "", uint16(mp.port), mp.proto, uint16(mp.port), internalIP, true, m.description, uint32(m.leaseSeconds)); err != nil {
			m.setStatus(StateError, "", "", 0, "port-map renewal failed: "+err.Error())
			return
		}
	}
}

// addLocked maps one port on the active client and records it. Caller holds mu.
func (m *Manager) addLocked(port int, proto string) error {
	if m.client == nil || m.internalIP == "" {
		return fmt.Errorf("upnp: no IGD mapped yet")
	}
	ctx, cancel := context.WithTimeout(context.Background(), soapTimeout)
	defer cancel()
	if err := m.client.AddPortMappingCtx(ctx, "", uint16(port), proto, uint16(port), m.internalIP, true, m.description, uint32(m.leaseSeconds)); err != nil {
		return err
	}
	for _, have := range m.mappings {
		if have.port == port && have.proto == proto {
			return nil // already recorded
		}
	}
	m.mappings = append(m.mappings, mapping{port: port, proto: proto})
	return nil
}

// deleteMappings removes exactly the mappings the manager added (best-effort,
// short timeout). Called from Close after the loop has stopped.
func (m *Manager) deleteMappings() {
	m.mu.Lock()
	client := m.client
	maps := append([]mapping(nil), m.mappings...)
	m.mu.Unlock()
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), soapTimeout)
	defer cancel()
	for _, mp := range maps {
		if err := client.DeletePortMappingCtx(ctx, "", uint16(mp.port), mp.proto); err != nil {
			// Lease expiry is the backstop; never block shutdown on a dead router.
			log.Debugf(ns, "DeletePortMapping %d/%s: %v", mp.port, mp.proto, err)
		}
	}
}

// setStatus publishes a new snapshot.
func (m *Manager) setStatus(state, publicURL, extIP string, extPort int, reason string) {
	m.mu.Lock()
	m.status = RemoteAccessStatus{State: state, PublicURL: publicURL, ExternalIP: extIP, ExternalPort: extPort, Reason: reason}
	m.mu.Unlock()
	log.Debugf(ns, "remote access: state=%s publicURL=%q", state, publicURL)
}

// pickInternalIP chooses the internal client IP for the maps: the interface
// the IGD was discovered through when known, else the local address on the
// IGD's subnet, else the first plain LAN address. RFC1918 addresses are the
// norm for an internal client; only loopback and CGNAT/Tailscale 100.64.x
// (a VPN adapter must not win the pick) are excluded.
func (m *Manager) pickInternalIP(routerHost string, discovered net.IP) string {
	if discovered != nil && isInternalCandidate(discovered) {
		return discovered.String()
	}
	router := net.ParseIP(routerHost)
	for _, ip := range m.lanIPs() {
		if !isInternalCandidate(ip) {
			continue
		}
		if router != nil && sameSubnet(ip, router) {
			return ip.String()
		}
	}
	// Fallback: any plain LAN address (subnet match is preferred when the
	// router IP is known, so a VPN/Tailscale adapter loses to it).
	for _, ip := range m.lanIPs() {
		if isInternalCandidate(ip) {
			return ip.String()
		}
	}
	return ""
}

// defaultLANIPs enumerates the machine's non-loopback IPv4 addresses.
func defaultLANIPs() []net.IP {
	var out []net.IP
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() {
				out = append(out, ip4)
			}
		}
	}
	return out
}

// isPrivateOrCGNAT reports whether ip is RFC1918, loopback, or the
// carrier-grade NAT range 100.64.0.0/10 (the cases where a "successful" map
// is not publicly reachable). This classifies the IGD's EXTERNAL (WAN)
// address - a private LAN address there means double-NAT.
func isPrivateOrCGNAT(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return true
	}
	if ip4.IsPrivate() || ip4.IsLoopback() {
		return true
	}
	return ip4[0] == 100 && ip4[1]&0xc0 == 0x40
}

// isInternalCandidate reports whether ip may serve as the internal client IP
// for a port map. Loopback and the CGNAT range (Tailscale 100.64.0.0/10 -
// mapping to a Tailscale adapter would expose nothing) are excluded; plain
// RFC1918 LAN addresses are the normal case and are allowed.
func isInternalCandidate(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsLoopback() {
		return false
	}
	return !(ip4[0] == 100 && ip4[1]&0xc0 == 0x40)
}

// sameSubnet reports whether a and b share a /16 (a pick-order heuristic for
// "the interface that talks to the router", not a routing decision).
func sameSubnet(a, b net.IP) bool {
	a4, b4 := a.To4(), b.To4()
	if a4 == nil || b4 == nil {
		return false
	}
	return a4[0] == b4[0] && a4[1] == b4[1]
}

// discoverIGD finds a usable Internet Gateway Device: try the modern
// WANIPConnection2 service first, then the older WANIPConnection1 and
// WANPPPConnection1 services. Each attempt is an SSDP multicast search; the
// shared ctx bounds the whole pass.
func discoverIGD(ctx context.Context) ([]igd, error) {
	clients, _, err := internetgateway2.NewWANIPConnection2ClientsCtx(ctx)
	if err == nil && len(clients) > 0 {
		out := make([]igd, 0, len(clients))
		for _, c := range clients {
			out = append(out, wrapIGD2(c))
		}
		return out, nil
	}
	clients1, _, err1 := internetgateway1.NewWANIPConnection1ClientsCtx(ctx)
	if err1 == nil && len(clients1) > 0 {
		out := make([]igd, 0, len(clients1))
		for _, c := range clients1 {
			out = append(out, wrapIGD1(c))
		}
		return out, nil
	}
	ppp, _, err2 := internetgateway1.NewWANPPPConnection1ClientsCtx(ctx)
	if err2 == nil && len(ppp) > 0 {
		out := make([]igd, 0, len(ppp))
		for _, c := range ppp {
			out = append(out, wrapPPP1(c))
		}
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if err1 != nil {
		return nil, err1
	}
	return nil, err2
}
