package server

// accessgate.go is the enforcement seam the issue #41 audit verifies. The
// gate itself is issue #32's design - one source-IP + tier middleware over
// the main mux - and lands here additively behind App.EnforceAccess
// (default off): shipped behavior is byte-identical until #32 flips the
// master switch, wires the config, and takes this file over. The audit's
// tests and the appsim rig set the seam fields to exercise the tier matrix;
// production callers never do.

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// callerIP classifies the caller's address: the injected test seam when set
// (returning ok=false falls back to the real RemoteAddr), else the real TCP
// RemoteAddr. Never X-Forwarded-For - a reverse proxy cannot reclassify a
// request (the audit's no-spoof requirement).
func (a *App) callerIP(r *http.Request) (netip.Addr, bool) {
	if a.TestRemoteOverride != nil {
		if ip, ok := a.TestRemoteOverride(r); ok {
			return ip, true
		}
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip, true
}

// elevated reports whether the #39 key hook authorizes this request. Nil
// (the shipped default) means never.
func (a *App) elevated(r *http.Request) bool {
	return a.AuthorizeElevated != nil && a.AuthorizeElevated(r)
}

// allowTier is the gate decision for one request: tier × caller
// loopback/Tailscale × publish/elevated flags.
//
//	MEDIA              → always (the TV must be able to pull media)
//	terminate / adminUI → loopback only, never elevated (kill switch; /ui bundle)
//	T2 manage          → loopback, or elevated key (#39) - never plain LAN/Tailscale
//	UI/read/control/lifecycle → loopback, published LAN, or Tailscale (#32/#107)
func (a *App) allowTier(tier Tier, r *http.Request) bool {
	ip, ok := a.callerIP(r)
	// netip.IsLoopback covers the whole loopback family, so the gate is
	// IPv6-clean on a dual-stack listener (bind ":port"): IPv4 127.0.0.0/8,
	// IPv6 ::1, and the IPv4-mapped ::ffff:127.0.0.1 a v4 client presents on
	// an IPv6 socket all count as loopback. So localhost - reached as
	// 127.0.0.1, [::1], or a "localhost" that resolves to ::1 - gets the
	// loopback tier (including the loopback-only /ui). See TestAccessGateMatrix.
	loop := ok && ip.IsLoopback()
	// #107: Tailscale (100.64.0.0/10) is a private, authenticated mesh, so a
	// tailnet caller is trusted like the LAN - the open tiers below accept it
	// even when PublishLAN is off (as if PublishLAN were on just for it). It is
	// deliberately NOT granted TierManage (folder management stays loopback or
	// an elevated #39 key - the same posture a plain LAN caller gets) or
	// TierTerminate (the loopback-only kill switch). See isTailscale.
	lanEquivalent := loop || a.PublishLAN || (ok && isTailscale(ip))
	switch tier {
	case TierMedia:
		return true
	case TierTerminate:
		// Loopback only, never elevated: the compat-port kill switch.
		return loop
	case TierManage:
		return loop || a.elevated(r)
	default: // TierUI, TierRead, TierControl, TierLifecycle
		return lanEquivalent
	}
}

// accessGate wraps next with the tier gate. With EnforceAccess off (the
// shipped default until #32 lands) it is a pass-through.
func (a *App) accessGate(next http.Handler) http.Handler {
	if !a.EnforceAccess {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.allowTier(classify(r.URL.Path), r) {
			next.ServeHTTP(w, r)
			return
		}
		writeAccessDenied(w, r)
	})
}

// writeAccessDenied answers a gate refusal. Always 403, never 404: the
// response never reveals whether the path is a real route. A top-level browser
// navigation gets a small self-contained HTML explainer (#107) so a person who
// typed the URL or followed a link lands on something readable that points at
// the PWA; every programmatic caller (fetch/XHR/API) keeps the machine-readable
// JSON body. Both carry the same generic message - neither leaks the route.
func writeAccessDenied(w http.ResponseWriter, r *http.Request) {
	if wantsHTMLDeny(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(accessDeniedHTML)) //nolint:errcheck
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "access denied"}) //nolint:errcheck
}

// wantsHTMLDeny reports whether a denied request is a top-level browser
// navigation (versus a fetch/XHR/API call), so the gate can answer with the
// friendly HTML page instead of the JSON error. JSON is the default: only a
// clear navigation opts into HTML, so programmatic callers keep their stable
// machine-readable contract and an ambiguous or headerless client (curl, a
// cast-probe) also gets JSON.
func wantsHTMLDeny(r *http.Request) bool {
	// Fetch Metadata is the most reliable signal when the browser sends it.
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Mode")) {
	case "navigate":
		return true // a top-level navigation (address bar / link / bookmark)
	case "cors", "no-cors":
		return false // a fetch()/XHR - keep JSON
	}
	// Classic XHR marker, or an explicit JSON Accept ⇒ programmatic ⇒ JSON.
	if r.Header.Get("X-Requested-With") != "" {
		return false
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		return false
	}
	// No Fetch-Metadata (older browser, or a non-browser client): treat a GET
	// that advertises HTML in its Accept as a navigation; anything else is JSON.
	return r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html")
}

// accessDeniedHTML is the friendly 403 body for a denied browser navigation
// (#107). Self-contained (no external assets, so it renders under any CSP),
// theme-aware, and deliberately generic: it explains the localhost/LAN/
// Tailscale restriction and links to the PWA without naming or confirming any
// route.
const accessDeniedHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Access restricted</title>
<style>
:root { color-scheme: light dark; }
* { box-sizing: border-box; }
body { margin:0; min-height:100vh; display:flex; align-items:center; justify-content:center;
  padding:2rem; background:#0f1115; color:#e7e9ee;
  font:16px/1.55 system-ui,-apple-system,"Segoe UI",Roboto,Helvetica,Arial,sans-serif; }
main { width:100%; max-width:28rem; text-align:center; }
.badge { font-size:2.25rem; line-height:1; }
h1 { font-size:1.35rem; margin:.75rem 0 .5rem; }
p { margin:0 auto 1.25rem; max-width:24rem; color:#9aa4b2; }
a.btn { display:inline-block; padding:.6rem 1.25rem; border-radius:.55rem;
  background:#3b82f6; color:#fff; font-weight:600; text-decoration:none; }
a.btn:hover { background:#2f6fe0; }
@media (prefers-color-scheme: light) {
  body { background:#f6f7f9; color:#1a1d23; }
  p { color:#5b6470; }
}
</style>
</head>
<body>
<main>
<div class="badge">&#128274;</div>
<h1>Access restricted</h1>
<p>This server only accepts connections from the computer it runs on, its local
network, or your Tailscale network.</p>
<p><a class="btn" href="/app/">Open the app</a></p>
</main>
</body>
</html>
`

// GatedMainHandler builds the same mux as MainHandler and wraps it in the
// tier gate. Production wiring uses MainHandler; the audit harness and the
// appsim rig use this to exercise the gate (inert until EnforceAccess is
// set on the App).
func (a *App) GatedMainHandler(keystoneMount func(mux *http.ServeMux)) http.Handler {
	return a.accessGate(a.MainHandler(keystoneMount))
}
