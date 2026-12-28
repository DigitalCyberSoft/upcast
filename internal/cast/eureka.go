package cast

// eureka.go: the setup-namespace eureka_info probe (refs #47). Google Cast
// devices expose a plain-HTTP endpoint at port 8008 describing themselves:
// model name, build revision and device capabilities. The model string feeds
// ProfileForModel (profiletable.go), giving the transcode decision engine a
// per-device codec profile instead of the hardcoded default receiver
// profile. Best-effort: a probe failure (newer devices restrict :8008, some
// networks filter it) must never block a load - callers fall back to the
// mDNS model, then the conservative default profile.

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// DefaultEurekaPort is the plain-HTTP setup port on cast devices
// (distinct from the TLS castv2 port 8009).
const DefaultEurekaPort = 8008

// eurekaTimeout bounds the probe (plan: 2s - the endpoint can be slow or
// unresponsive on restricted devices).
const eurekaTimeout = 2 * time.Second

// EurekaInfo is the parsed subset of /setup/eureka_info the profile table
// needs. Unknown fields are ignored.
type EurekaInfo struct {
	ModelName          string   `json:"model_name"`
	FriendlyName       string   `json:"friendly_name"`
	DeviceCapabilities []string `json:"device_capabilities"`
	BuildInfo          struct {
		BuildVersion  string `json:"build_version"`
		BuildRevision string `json:"build_revision"`
	} `json:"build_info"`
}

// HasCapability reports whether the device advertises a capability string
// (e.g. "display_supported", "audio_supported").
func (e *EurekaInfo) HasCapability(cap string) bool {
	for _, c := range e.DeviceCapabilities {
		if c == cap {
			return true
		}
	}
	return false
}

// FetchEurekaInfo GETs http://<addr>:8008/setup/eureka_info?options=detail.
// addr may be "host" or "host:port" (the port lets tests point at an
// httptest server). Returns a nil error only when the device answered a
// parseable payload.
func FetchEurekaInfo(addr string, timeout time.Duration) (*EurekaInfo, error) {
	if timeout <= 0 {
		timeout = eurekaTimeout
	}
	host, port := splitHostPortDefault(addr, DefaultEurekaPort)
	url := fmt.Sprintf("http://%s/setup/eureka_info?options=detail", net.JoinHostPort(host, strconv.Itoa(port)))
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("eureka: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("eureka: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("eureka: read: %w", err)
	}
	return parseEurekaJSON(body)
}

// parseEurekaJSON decodes a eureka_info payload (exposed for tests).
func parseEurekaJSON(b []byte) (*EurekaInfo, error) {
	var info EurekaInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, fmt.Errorf("eureka: parse: %w", err)
	}
	return &info, nil
}

// splitHostPortDefault splits "host" or "host:port", applying def when no
// port is present.
func splitHostPortDefault(addr string, def int) (string, int) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		// Bare host (or IPv6 without brackets): use the default port.
		if i := lastColon(addr); i >= 0 && i+1 < len(addr) && addr[i+1] >= '0' && addr[i+1] <= '9' {
			if p, perr := strconv.Atoi(addr[i+1:]); perr == nil {
				return addr[:i], p
			}
		}
		return addr, def
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		p = def
	}
	return host, p
}

func lastColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return i
		}
	}
	return -1
}
