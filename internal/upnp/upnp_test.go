package upnp

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/huin/goupnp/dcps/internetgateway2"
)

// stubIGD is a fake IGD client recording every call (the plan's "stub SSDP
// discovery hook" - the Manager's igd interface keeps the real SSDP/SOAP
// stack out of the state-machine tests).
type stubIGD struct {
	mu              sync.Mutex
	externalIP      string
	extErr          error
	addErr          error
	addCalls        []addCall
	deleteCalls     []delCall
	routerHost      string
	localAddr       net.IP
	deleteErrByPort map[int]error
}

type addCall struct {
	externalPort, internalPort uint16
	protocol, internalClient   string
	enabled                    bool
	description                string
	leaseDuration              uint32
}

type delCall struct {
	externalPort uint16
	protocol     string
}

func (s *stubIGD) GetExternalIPAddressCtx(context.Context) (string, error) {
	return s.externalIP, s.extErr
}

func (s *stubIGD) AddPortMappingCtx(_ context.Context, remoteHost string, externalPort uint16, protocol string, internalPort uint16, internalClient string, enabled bool, description string, leaseDuration uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addCalls = append(s.addCalls, addCall{externalPort, internalPort, protocol, internalClient, enabled, description, leaseDuration})
	return s.addErr
}

func (s *stubIGD) DeletePortMappingCtx(_ context.Context, remoteHost string, externalPort uint16, protocol string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls = append(s.deleteCalls, delCall{externalPort, protocol})
	if err := s.deleteErrByPort[int(externalPort)]; err != nil {
		return err
	}
	return nil
}

func (s *stubIGD) RouterHost() string { return s.routerHost }
func (s *stubIGD) LocalAddr() net.IP  { return s.localAddr }

func (s *stubIGD) adds() []addCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]addCall(nil), s.addCalls...)
}

func (s *stubIGD) dels() []delCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]delCall(nil), s.deleteCalls...)
}

// newMappedManager builds a started Manager whose discovery returns the stub
// and runs one tryMap pass synchronously (no renewal loop - renew/Close are
// exercised directly).
func newMappedManager(t *testing.T, stub *stubIGD, lanIPs []net.IP) (*Manager, *stubIGD) {
	t.Helper()
	m := New(Options{
		Port:         5557,
		LeaseSeconds: 3600,
		Discover: func(context.Context) ([]igd, error) {
			return []igd{stub}, nil
		},
		LANIPs: func() []net.IP { return lanIPs },
	})
	m.tryMap()
	return m, stub
}

func TestMappedPublicURL(t *testing.T) {
	stub := &stubIGD{externalIP: "8.8.8.8", localAddr: net.ParseIP("192.168.1.10")}
	m, _ := newMappedManager(t, stub, nil)
	st := m.Status()
	if st.State != StateMapped {
		t.Fatalf("state = %q, want %q (reason %q)", st.State, StateMapped, st.Reason)
	}
	if st.PublicURL != "http://8.8.8.8:5557" {
		t.Errorf("publicUrl = %q, want http://8.8.8.8:5557", st.PublicURL)
	}
	if st.ExternalIP != "8.8.8.8" || st.ExternalPort != 5557 {
		t.Errorf("external = %s:%d", st.ExternalIP, st.ExternalPort)
	}
	adds := stub.adds()
	if len(adds) != 1 {
		t.Fatalf("AddPortMapping calls = %d, want 1", len(adds))
	}
	c := adds[0]
	if c.externalPort != 5557 || c.internalPort != 5557 || c.protocol != "TCP" {
		t.Errorf("mapping = %d/%s->%d, want 5557/TCP->5557", c.externalPort, c.protocol, c.internalPort)
	}
	if c.internalClient != "192.168.1.10" {
		t.Errorf("internalClient = %q, want the discovered interface IP", c.internalClient)
	}
	if !c.enabled || c.description != "upcast" || c.leaseDuration != 3600 {
		t.Errorf("mapping flags = enabled:%v desc:%q lease:%d", c.enabled, c.description, c.leaseDuration)
	}
}

func TestCGNATExternalIP(t *testing.T) {
	// CGNAT 100.64.0.0/10 and RFC1918 both mean "mapped but not publicly
	// reachable".
	for _, ext := range []string{"100.64.0.1", "100.127.255.254", "192.168.1.1", "10.0.0.1"} {
		stub := &stubIGD{externalIP: ext, localAddr: net.ParseIP("192.168.1.10")}
		m, _ := newMappedManager(t, stub, nil)
		st := m.Status()
		if st.State != StateCGNAT {
			t.Errorf("ext %s: state = %q, want cgnat", ext, st.State)
		}
		if st.Reason == "" {
			t.Errorf("ext %s: cgnat must carry a plain-language reason", ext)
		}
		// Still mapped (the router accepted it) - the URL reflects the
		// private address, but the state says it is not reachable.
		if st.PublicURL == "" {
			t.Errorf("ext %s: publicUrl must still be reported", ext)
		}
	}
}

func TestNoIGD(t *testing.T) {
	m := New(Options{
		Port: 5557,
		Discover: func(context.Context) ([]igd, error) {
			return nil, nil
		},
	})
	m.tryMap()
	st := m.Status()
	if st.State != StateNoIGD || st.Reason == "" {
		t.Fatalf("state = %q reason %q, want no-igd with a reason", st.State, st.Reason)
	}
	if st.PublicURL != "" {
		t.Errorf("publicUrl must be empty for no-igd, got %q", st.PublicURL)
	}
}

func TestDiscoveryError(t *testing.T) {
	m := New(Options{
		Port: 5557,
		Discover: func(context.Context) ([]igd, error) {
			return nil, fmt.Errorf("SSDP multicast blocked")
		},
	})
	m.tryMap()
	if st := m.Status(); st.State != StateNoIGD {
		t.Fatalf("state = %q, want no-igd (a failed discovery is the same user story)", st.State)
	}
}

func TestAddPortMappingError(t *testing.T) {
	stub := &stubIGD{externalIP: "8.8.8.8", localAddr: net.ParseIP("192.168.1.10"), addErr: fmt.Errorf("code 725: only permanent leases")}
	m, _ := newMappedManager(t, stub, nil)
	st := m.Status()
	if st.State != StateError {
		t.Fatalf("state = %q, want error", st.State)
	}
	if !strings.Contains(st.Reason, "AddPortMapping") {
		t.Errorf("reason = %q, want an AddPortMapping failure explanation", st.Reason)
	}
}

func TestRenewReissuesMappings(t *testing.T) {
	stub := &stubIGD{externalIP: "8.8.8.8", localAddr: net.ParseIP("192.168.1.10")}
	m, stub := newMappedManager(t, stub, nil)
	m.renew()
	adds := stub.adds()
	if len(adds) != 2 {
		t.Fatalf("AddPortMapping calls = %d, want 2 (initial + renewal)", len(adds))
	}
	if adds[1].externalPort != 5557 || adds[1].protocol != "TCP" {
		t.Errorf("renewal = %d/%s, want 5557/TCP", adds[1].externalPort, adds[1].protocol)
	}
	// A renewal failure drops the state to error so the loop re-discovers.
	stub.addErr = fmt.Errorf("router gone")
	m.renew()
	if st := m.Status(); st.State != StateError {
		t.Fatalf("state after failed renewal = %q, want error", st.State)
	}
}

func TestCloseDeletesExactlyTheMappings(t *testing.T) {
	stub := &stubIGD{externalIP: "8.8.8.8", localAddr: net.ParseIP("192.168.1.10")}
	m, stub := newMappedManager(t, stub, nil)
	if err := m.MapUDPRange(10000, 10001); err != nil {
		t.Fatalf("MapUDPRange: %v", err)
	}
	m.Close()
	dels := stub.dels()
	if len(dels) != 3 {
		t.Fatalf("DeletePortMapping calls = %d, want 3 (TCP 5557 + UDP 10000-10001)", len(dels))
	}
	got := map[string]bool{}
	for _, d := range dels {
		got[fmt.Sprintf("%d/%s", d.externalPort, d.protocol)] = true
	}
	for _, want := range []string{"5557/TCP", "10000/UDP", "10001/UDP"} {
		if !got[want] {
			t.Errorf("missing teardown for %s (deleted: %v)", want, got)
		}
	}
}

func TestCloseBeforeDiscovery(t *testing.T) {
	// Close with no IGD ever found: no SOAP calls, no panic.
	m := New(Options{
		Port: 5557,
		Discover: func(context.Context) ([]igd, error) {
			return nil, nil
		},
	})
	m.tryMap()
	m.Close()
	if st := m.Status(); st.State != StateNoIGD {
		t.Fatalf("state = %q, want no-igd", st.State)
	}
}

func TestDeleteFailureIsQuiet(t *testing.T) {
	// Teardown is best-effort: a dead router must not block Close.
	stub := &stubIGD{externalIP: "8.8.8.8", deleteErrByPort: map[int]error{5557: fmt.Errorf("gone")}}
	m, _ := newMappedManager(t, stub, nil)
	m.Close() // must return (no hang, no panic)
}

func TestMapUDPRangeBeforeDiscovery(t *testing.T) {
	m := New(Options{Port: 5557, Discover: func(context.Context) ([]igd, error) { return nil, nil }})
	if err := m.MapUDPRange(10000, 9999); err == nil {
		t.Fatal("empty range must error")
	}
	if err := m.MapUDPRange(10000, 10001); err == nil {
		t.Fatal("mapping before discovery must error (no internal client yet)")
	}
}

func TestStatusDisabledUntilStart(t *testing.T) {
	m := New(Options{Port: 5557})
	if st := m.Status(); st.State != StateDiscovering {
		t.Fatalf("pre-start state = %q, want discovering", st.State)
	}
}

// TestPickInternalIP covers the plan's LAN-IP selection rules: the
// discovered interface wins; subnet match beats the first address; VPN /
// Tailscale (100.64/10) and loopback never win the fallback pick.
func TestPickInternalIP(t *testing.T) {
	ip := func(s string) net.IP { return net.ParseIP(s) }
	tests := []struct {
		name       string
		routerHost string
		discovered net.IP
		lanIPs     []net.IP
		want       string
	}{
		{
			name:       "discovered interface wins",
			routerHost: "192.168.1.1",
			discovered: ip("192.168.1.10"),
			lanIPs:     []net.IP{ip("172.16.0.5")},
			want:       "192.168.1.10",
		},
		{
			name:       "subnet match beats first address",
			routerHost: "192.168.1.1",
			lanIPs:     []net.IP{ip("172.16.0.5"), ip("192.168.1.22")},
			want:       "192.168.1.22",
		},
		{
			name:       "tailscale and loopback excluded from fallback",
			routerHost: "192.168.1.1",
			lanIPs:     []net.IP{ip("100.64.0.5"), ip("127.0.0.1"), ip("10.0.0.8")},
			want:       "10.0.0.8",
		},
		{
			name:       "only loopback and CGNAT left: no pick",
			routerHost: "192.168.1.1",
			lanIPs:     []net.IP{ip("100.64.0.5"), ip("127.0.0.1")},
			want:       "",
		},
		{
			name:   "unknown router: subnet match skipped, fallback pick",
			lanIPs: []net.IP{ip("100.64.0.5"), ip("10.0.0.8")},
			want:   "10.0.0.8",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := New(Options{Port: 5557, LANIPs: func() []net.IP { return tc.lanIPs }})
			if got := m.pickInternalIP(tc.routerHost, tc.discovered); got != tc.want {
				t.Errorf("pickInternalIP(%q, %v) = %q, want %q", tc.routerHost, tc.discovered, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Real goupnp client over a fake SOAP endpoint (httptest) - proves the
// adapter's call shape matches the library's wire protocol end-to-end.
// ---------------------------------------------------------------------------

const fakeDeviceXML = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <device>
    <deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
    <friendlyName>Fake Router</friendlyName>
    <manufacturer>Acme</manufacturer>
    <modelName>FakeIGD</modelName>
    <UDN>uuid:fake-igd-1</UDN>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:WANIPConnection:2</serviceType>
        <serviceId>urn:upnp-org:serviceId:WANIPConn1</serviceId>
        <controlURL>/control</controlURL>
        <eventSubURL>/event</eventSubURL>
        <SCPDURL>/scpd.xml</SCPDURL>
      </service>
    </serviceList>
  </device>
</root>`

// fakeSOAPServer answers the device description and the three SOAP actions a
// WANIPConnection2 client issues (GetExternalIPAddress / AddPortMapping /
// DeletePortMapping) with real UPnP envelopes.
type fakeSOAPServer struct {
	externalIP string
	addErr     bool
	mu         sync.Mutex
	adds       []string
	dels       []string
}

func (f *fakeSOAPServer) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/device.xml":
		io.WriteString(w, fakeDeviceXML)
	case "/control":
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(r.Header.Get("SOAPAction"), "#GetExternalIPAddress"):
			fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:GetExternalIPAddressResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:2"><NewExternalIPAddress>%s</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`, f.externalIP)
		case strings.Contains(r.Header.Get("SOAPAction"), "#AddPortMapping"):
			f.mu.Lock()
			f.adds = append(f.adds, string(body))
			f.mu.Unlock()
			if f.addErr {
				http.Error(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>725</errorCode><errorDescription>OnlyPermanentLeasesSupported</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, http.StatusInternalServerError)
				return
			}
			io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:AddPortMappingResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:2"></u:AddPortMappingResponse></s:Body></s:Envelope>`)
		case strings.Contains(r.Header.Get("SOAPAction"), "#DeletePortMapping"):
			f.mu.Lock()
			f.dels = append(f.dels, string(body))
			f.mu.Unlock()
			io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:DeletePortMappingResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:2"></u:DeletePortMappingResponse></s:Body></s:Envelope>`)
		default:
			http.Error(w, "unknown action", http.StatusBadRequest)
		}
	default:
		http.NotFound(w, r)
	}
}

func TestRealGoupnpClientRoundTrip(t *testing.T) {
	fake := &fakeSOAPServer{externalIP: "8.8.8.8"}
	srv := httptest.NewServer(http.HandlerFunc(fake.handle))
	defer srv.Close()

	loc, err := url.Parse(srv.URL + "/device.xml")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	clients, err := internetgateway2.NewWANIPConnection2ClientsByURLCtx(ctx, loc)
	if err != nil {
		t.Fatalf("client build: %v", err)
	}
	if len(clients) == 0 {
		t.Fatal("no WANIPConnection2 client for the fake device")
	}
	real := wrapIGD2(clients[0])
	if real.RouterHost() == "" {
		t.Error("RouterHost must be the fake server's host (the device location URL host)")
	}

	m := New(Options{
		Port:         5557,
		LeaseSeconds: 3600,
		Discover: func(context.Context) ([]igd, error) {
			return []igd{real}, nil
		},
	})
	m.tryMap()
	st := m.Status()
	if st.State != StateMapped || st.PublicURL != "http://8.8.8.8:5557" {
		t.Fatalf("state = %q url %q, want mapped http://8.8.8.8:5557 (reason %q)", st.State, st.PublicURL, st.Reason)
	}
	m.renew()
	m.Close()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.adds) != 2 {
		t.Errorf("SOAP AddPortMapping calls = %d, want 2 (initial + renewal)", len(fake.adds))
	}
	// The AddPortMapping request body must carry the mapping arguments.
	body := strings.Join(fake.adds, " ")
	for _, want := range []string{"NewExternalPort", "5557", "TCP", "NewInternalClient", "NewLeaseDuration", "3600", "upcast"} {
		if !strings.Contains(body, want) {
			t.Errorf("AddPortMapping body missing %q:\n%s", want, body)
		}
	}
	if len(fake.dels) != 1 {
		t.Errorf("SOAP DeletePortMapping calls = %d, want 1 (teardown)", len(fake.dels))
	}
}

func TestRealGoupnpClientAddError(t *testing.T) {
	fake := &fakeSOAPServer{externalIP: "8.8.8.8", addErr: true}
	srv := httptest.NewServer(http.HandlerFunc(fake.handle))
	defer srv.Close()

	loc, _ := url.Parse(srv.URL + "/device.xml")
	clients, err := internetgateway2.NewWANIPConnection2ClientsByURLCtx(context.Background(), loc)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Options{
		Port: 5557,
		Discover: func(context.Context) ([]igd, error) {
			return []igd{wrapIGD2(clients[0])}, nil
		},
	})
	m.tryMap()
	if st := m.Status(); st.State != StateError {
		t.Fatalf("state = %q, want error for a SOAP fault (reason %q)", st.State, st.Reason)
	}
}
