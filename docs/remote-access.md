# Remote access without exposing a public IP (Tailscale)

Issue #22 decision record: the server is reachable from outside the home LAN
**without** a public IP, port-forwarding, or UPnP — over a private
WireGuard mesh (a Tailscale tailnet). This file is the recipe.

## Why it works with zero server changes

Two existing mechanisms combine:

- **All-interfaces bind.** The server binds `:<port>` (empty host), so the
  Tailscale `100.x` (100.64.0.0/10 CGNAT) address is served alongside the
  LAN address — on the main port (default 5557: UI at `/app/`, keystone API at
  `/mobile-client`, `/status`, …) and the legacy compat port (default 5556).
- **Automatic tailnet-IP discovery.** `getIPSet()` (`internal/keystone/ipset.go`)
  enumerates every non-loopback IPv4 from `net.Interfaces()` with no
  CGNAT/interface filtering, so the tailnet address is auto-collected. It
  flows into `localIPs()` (`internal/keystone/keystone.go`) → the
  `/mobile-client` `clientList`. A live run reports both
  `100.64.0.15` (tailscale0) and the LAN address — that pair is the
  expected, tested shape (see `TestLocalIPsRetainsTailnetAddress` and
  `TestGetIPSetKeepsAllNonLoopbackIPv4` in `internal/keystone/keystone_test.go`).

There is **no UPnP/IGD port-mapping client** — the original app's RouteThis /
`WANCommonInterfaceConfig` SSDP router-mapping path is explicitly out of
scope. Nothing to disable; nothing ships that pokes a router.

## The recipe

1. Install Tailscale on the desktop and log in:
   `curl -fsSL https://tailscale.com/install.sh | sh && tailscale up`.
2. Confirm the tailnet address exists and is in the server's IP set:
   - `tailscale ip -4` (e.g. `100.64.0.15`), and
   - `curl http://127.0.0.1:5557/mobile-client` — the `clientList` must
     contain the same `100.x` address.
3. From any tailnet device (phone, laptop, tablet — no LAN connection
   needed) open `http://<desktop-tailnet-ip>:5557/app/` for the PWA, or point
   the mobile app's discovery at `http://<desktop-tailnet-ip>:5557/mobile-client`.

No router ports, no public IP, no UPnP. Traffic rides the private WireGuard
mesh; only devices on the tailnet can reach the server.

### Mobile app pairing over the tailnet

The app filters `/mobile-client`'s `clientList` against its **paired**
desktop IPs. A pairing made through an odd base (e.g. an Android-emulator
host alias `10.0.2.2`) won't match the machine's actual interfaces — that is
what `UPCAST_EXTRA_IPS` is for: extra `clientList` candidates, appended to
the machine's local set. The same mechanism covers a manually-specified
tailnet IP:

    UPCAST_EXTRA_IPS=100.64.1.2,10.0.2.2 upcast-server

(Comma-separated IPv4 literals; see `internal/config/config.go`.)

## Casting caveat: pull-based only

Cast is strictly **pull-based**: the TV/receiver fetches
`http://<desktop>:5557/<file>` (and subtitle/media URLs) from the desktop's
address. A TV cannot join the tailnet, so **remote casting from off-LAN is
unsupported** — the desktop and the TV must be on the same reachable LAN.
Remote *browse and control* over the tailnet work; remote *casting* does
not, by design.

## Security coupling (constraints for #32 / #39 / #41)

A tailnet peer arrives with a non-loopback `RemoteAddr` (the `100.x`
address), so the existing localhost check (`internal/server/app.go`,
`host == "127.0.0.1" || host == "::1"`) correctly classifies it as
**remote**. Acceptance criteria for the incoming security work:

- **#32 (localhost-default bind).** An opt-in publish switch must bind
  `0.0.0.0` (or explicitly include the tailscale interface) — a naive
  `127.0.0.1`-default bind breaks tailnet reachability.
- **#39/#41 (auth / endpoint tiers).** Tailnet peers must be treated as
  remote (they already are, via `RemoteAddr`) and the `100.64.0.0/10`
  range must **never** be special-cased as trusted-as-localhost. The
  transport-control audit (#41) should include a tailnet-origin request in
  its matrix.

## Optional: UPnP port forwarding (issue #48) — opt-in, off by default

Tailscale remains the recommended path above. For users who want one-click
remote access without installing anything on the phone, the server can open
a public inbound port on the home router via UPnP-IGD — strictly opt-in.

### Enabling

- **Env (wins when set):** `UPCAST_UPNP=1 upcast-server`. Any other value
  (or unset) leaves it off — this is a deliberate deviation from the
  `!= "0"` default-on idiom, because a public port is a real exposure.
- **Persisted setting:** the PWA's Settings → Remote access toggle writes
  `UPNP_ENABLED` (the keystone `/set-settings` route); it applies at the
  next server start. `UPCAST_UPNP_LEASE` (seconds, default 3600) tunes the
  mapping lease (renewed at half-life; also the crash backstop — a killed
  server's map self-expires within one lease).

### What it does (`internal/upnp`)

SSDP-discovers the router's Internet Gateway Device (goupnp, pure Go —
WANIPConnection2, falling back to WANIPConnection1 / WANPPPConnection1),
reads the WAN address, and adds **one TCP map** on the media/API port
(default 5557; the compat port 5556 is never mapped, UDP is never mapped).
The map is renewed every half-lease and removed on clean shutdown
(`DeletePortMapping`); the external IP is classified against RFC1918 and
CGNAT `100.64.0.0/10`, so a double-NAT / carrier-grade link reports
`cgnat` on `/status` instead of a false success. `/status` (and the
read-only `/remote-access`) carry `remoteAccessState` /
`publicUrl` / `remoteAccessReason` for the PWA's Settings row.

### Security posture

A public map exposes the server to the internet — the PWA shows a plain
warning and Tailscale stays the safer default. When UPnP is enabled the
server additionally **forces `AutoPair=false`** (a public port must not
auto-pair strangers). The transport hardening of #32 (localhost-default
bind), #39 (key on authorized changes) and #41 (endpoint tiers) remains a
hard prerequisite for shipping this feature widely: the privileged mutators
(`/edit-folders`, `/directories/*`, `/load-media`, …) must stay behind the
#39 key / read-only tier once the port is public. This PR implements the
mapping machinery additively behind the flag; it does not pretend to close
that gap.

### NAT traversal: UPnP maps the ICE range vs TURN relay (#49)

UPnP (#48) and TURN (#49) are two answers to the same symmetric-NAT
problem. When the WebRTC hosting feature (#49) pins pion's ICE UDP port
range, this server can map exactly that range (`Manager.MapUDPRange`) so
STUN observes an inbound-open binding and remote peers connect **without a
TURN relay**. An operator picks one: mapped-ICE (no relay, needs a
UPnP-capable router + public WAN IP) or TURN relay (works through any NAT,
costs a relay server).
