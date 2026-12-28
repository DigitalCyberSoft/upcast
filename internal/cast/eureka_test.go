package cast

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// eurekaFixture mirrors the shape real /setup/eureka_info?options=detail
// payloads have (fields this package does not use are omitted).
const eurekaFixture = `{
  "device_info": {
    "ssid": "\"UpcastNet\"",
    "bssid": "\"00:11:22:33:44:55\""
  },
  "build_info": {
    "build_version": "1.56.323659",
    "build_revision": "1.56.323659"
  },
  "model_name": "Chromecast Ultra",
  "friendly_name": "Living room TV",
  "device_ssid": "\"UpcastNet\"",
  "setup_ssid": "\"UpcastNet\"",
  "device_capabilities": [
    "bluetooth_supported",
    "display_supported",
    "audio_supported",
    "wifi_supported",
    "multizone_supported",
    "high_resolution_playback_supported",
    "cast_ssl_supported",
    "player_supported",
    "av_player_supported",
    "internet_supported"
  ],
  "pairing_state": "PAIRING_STATE_WRONG_CODE_WAITING",
  "cast_connection_ports": [8009, 8443]
}`

func TestParseEurekaInfo(t *testing.T) {
	info, err := parseEurekaJSON([]byte(eurekaFixture))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if info.ModelName != "Chromecast Ultra" {
		t.Errorf("model = %q", info.ModelName)
	}
	if info.FriendlyName != "Living room TV" {
		t.Errorf("friendly name = %q", info.FriendlyName)
	}
	if info.BuildInfo.BuildRevision != "1.56.323659" {
		t.Errorf("build revision = %q", info.BuildInfo.BuildRevision)
	}
	if !info.HasCapability("display_supported") || !info.HasCapability("audio_supported") {
		t.Errorf("capabilities = %v", info.DeviceCapabilities)
	}
	if info.HasCapability("touch_ui_supported") {
		t.Errorf("unexpected capability present: %v", info.DeviceCapabilities)
	}
}

func TestParseEurekaInfoEmpty(t *testing.T) {
	info, err := parseEurekaJSON([]byte(`{}`))
	if err != nil {
		t.Fatalf("empty object: %v", err)
	}
	if info.ModelName != "" || info.HasCapability("anything") {
		t.Errorf("empty info = %+v", info)
	}
}

func TestFetchEurekaInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/setup/eureka_info" {
			t.Errorf("path = %q, want /setup/eureka_info", r.URL.Path)
		}
		if !strings.Contains(r.URL.RawQuery, "options=detail") {
			t.Errorf("query = %q, want options=detail", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(eurekaFixture))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	info, err := FetchEurekaInfo(addr, time.Second)
	if err != nil {
		t.Fatalf("FetchEurekaInfo: %v", err)
	}
	if info.ModelName != "Chromecast Ultra" {
		t.Errorf("model = %q", info.ModelName)
	}
}

func TestFetchEurekaInfoErrors(t *testing.T) {
	// Non-200 → error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	addr := strings.TrimPrefix(srv.URL, "http://")
	if _, err := FetchEurekaInfo(addr, time.Second); err == nil {
		t.Error("403 must error")
	}
	srv.Close()

	// Unreachable address → error (no hang past the timeout).
	start := time.Now()
	if _, err := FetchEurekaInfo("192.0.2.1:9", 500*time.Millisecond); err == nil {
		t.Error("unreachable must error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("unreachable probe took %v", elapsed)
	}
}

func TestSplitHostPortDefault(t *testing.T) {
	cases := []struct {
		addr     string
		wantHost string
		wantPort int
	}{
		{"192.168.1.10", "192.168.1.10", 8008},
		{"192.168.1.10:1234", "192.168.1.10", 1234},
		{"[::1]:9000", "::1", 9000},
		{"host.example:80", "host.example", 80},
	}
	for _, tc := range cases {
		host, port := splitHostPortDefault(tc.addr, 8008)
		if host != tc.wantHost || port != tc.wantPort {
			t.Errorf("splitHostPortDefault(%q) = %q:%d, want %q:%d", tc.addr, host, port, tc.wantHost, tc.wantPort)
		}
	}
}
