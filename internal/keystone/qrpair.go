package keystone

// qrpair.go builds the QR pairing payload (issue #50): the server's reachable
// address candidates ordered LAN → Tailscale 100.x → MagicDNS hostname, and
// the http://…/app#pair… URL that a native phone camera can open with zero
// install. The one-time pairing secret and the alternate-host list live in the
// URL FRAGMENT (#pair…) so they are parsed client-side by the PWA and never
// sent to the server on the page GET (no secret in access logs).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// pairFragmentVersion is the #pair payload grammar version (v=1).
const pairFragmentVersion = "1"

// PairPayload is one minted QR payload (the /pair/qr.json envelope).
type PairPayload struct {
	Success   bool     `json:"success"`
	Payload   string   `json:"payload"`   // the URL the phone opens: http://<best>:<port>/app#pair?v=1&id=…&t=…&h=…
	UpcastURL string   `json:"upcastUrl"` // upcast:// deep-link form (native apps, #6)
	Code      string   `json:"code"`      // the confirm-the-matching-code value shown on the server screen
	ExpiresAt int64    `json:"expiresAt"` // unix-ms; expiry is server-side only
	TTL       int      `json:"ttlSeconds"`
	Hosts     []string `json:"hosts"`    // address candidates, ordered
	BestHost  string   `json:"bestHost"` // the URL host (first LAN candidate)
}

// pairHosts returns the QR address candidates, ordered LAN → Tailscale 100.x
// → MagicDNS hostname. ExtraIPs (config UPCAST_EXTRA_IPS) are folded into the
// LAN list (deduped). The LAN set is the primary (same network = the fast,
// reliable path); Tailscale is the roaming/off-LAN path (#22); the MagicDNS
// name is the human-readable roaming fallback.
func (ks *KeystoneServer) pairHosts() []string {
	var lan, tail []string
	seen := map[string]bool{}
	// classify adds a host to the right bucket exactly once. LAN excludes the
	// loopback addresses; Tailscale 100.x and MagicDNS names are the roaming
	// candidates.
	classify := func(h string) {
		if h == "" || seen[h] {
			return
		}
		seen[h] = true
		switch {
		case strings.Contains(h, ".ts.net"):
			tail = append(tail, h)
		case tailscaleIP(h):
			tail = append(tail, h)
		case h != "127.0.0.1" && h != "::1":
			lan = append(lan, h)
		}
	}
	for _, ip := range ks.localIPs() {
		classify(ip)
	}
	for _, ip := range ks.ExtraIPs {
		classify(ip)
	}
	sort.Strings(lan)
	sort.Strings(tail)
	hosts := append(lan, tail...)
	if md := ks.magicDNS(); md != "" && !seen[md] {
		hosts = append(hosts, md)
	}
	return hosts
}

// tailscaleIP reports whether ip is in Tailscale's default CGNAT range
// (100.64.0.0/10, RFC 6598): first octet 100, second octet 64-127.
func tailscaleIP(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	ip4 := parsed.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

// magicDNS returns the server's MagicDNS hostname (best-effort, "" when
// unavailable). The injected func wins (tests / explicit callers); the
// default lazily reads UPCAST_MAGICDNS, then a one-shot `tailscale status
// --json` (cached).
func (ks *KeystoneServer) magicDNS() string {
	if ks.MagicDNS != nil {
		return ks.MagicDNS()
	}
	mdOnce.Do(func() {
		if v := os.Getenv("UPCAST_MAGICDNS"); v != "" {
			mdName = strings.TrimSuffix(v, ".")
			return
		}
		mdName = readTailscaleMagicDNS()
	})
	return mdName
}

var (
	mdOnce sync.Once
	mdName string
)

// readTailscaleMagicDNS asks `tailscale status --json` for the MagicDNS
// suffix + self DNS name. Best-effort: tailscale may not be installed, not
// up, or MagicDNS disabled - any failure returns "".
func readTailscaleMagicDNS() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return ""
	}
	var st struct {
		MagicDNSSuffix string `json:"MagicDNSSuffix"`
		Self           struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return ""
	}
	if name := strings.TrimSuffix(st.Self.DNSName, "."); name != "" {
		return name
	}
	if st.MagicDNSSuffix != "" {
		if host, err := os.Hostname(); err == nil && host != "" {
			return host + "." + st.MagicDNSSuffix
		}
	}
	return ""
}

// pairPayload mints a fresh secret and builds the payload + fragment from the
// current candidates. The matching code is returned to the caller (server
// screen) but is NEVER part of the payload/QR - the phone only receives it as
// one of several candidates via /pair/claim.
func (ks *KeystoneServer) pairPayload() (*PairPayload, *pairingToken) {
	tok := ks.pairing.mint()
	port := ks.pairPort()
	hosts := ks.pairHosts()
	if len(hosts) == 0 {
		// No reachable candidate (e.g. only loopback): the QR still renders
		// and works from the server machine itself.
		hosts = []string{"127.0.0.1"}
	}
	hostsWithPort := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if strings.Contains(h, ":") {
			hostsWithPort = append(hostsWithPort, h)
		} else {
			hostsWithPort = append(hostsWithPort, net.JoinHostPort(h, port))
		}
	}
	bestHost := hostsWithPort[0]
	alt := base64.RawURLEncoding.EncodeToString([]byte(strings.Join(hostsWithPort, ",")))
	hash := "pair?v=" + pairFragmentVersion +
		"&id=" + ks.keystoneID +
		"&t=" + tok.secret +
		"&h=" + alt
	payload := fmt.Sprintf("http://%s/app#%s", bestHost, hash)
	upcast := fmt.Sprintf("upcast://pair?hosts=%s&id=%s&t=%s",
		strings.Join(hostsWithPort, ","), ks.keystoneID, tok.secret)
	return &PairPayload{
		Success:   true,
		Payload:   payload,
		UpcastURL: upcast,
		Code:      tok.code,
		ExpiresAt: tok.expiresAt.UnixMilli(),
		TTL:       int(ks.pairing.ttl.Seconds()),
		Hosts:     hostsWithPort,
		BestHost:  bestHost,
	}, tok
}

// pairPort returns the main-port string the payload URLs embed.
func (ks *KeystoneServer) pairPort() string {
	if ks.HTTPPort > 0 {
		return fmt.Sprintf("%d", ks.HTTPPort)
	}
	return "5557"
}
