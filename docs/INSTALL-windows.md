# Upcast on Windows — install, and the inbound firewall rule

Casting is pull-based: after the desktop sends a LOAD, the TV opens an
**inbound** TCP connection back to this computer to fetch the video (the
desktop *is* the media server). The default Windows firewall silently blocks
that inbound path, which hangs the cast in BUFFERING with no visible cause —
the #1 helpdesk issue. This page documents the one firewall rule Upcast needs,
how the installer and the app handle it automatically, and the manual/GPO
command for enterprise machines.

## The rule

One stable, program-scoped inbound allow rule, shared by the installer and the
in-app self-heal (both key on the same name, so re-installs and upgrades never
stack duplicates):

| Property | Value |
|---|---|
| Name | `Upcast - Cast server (TCP 5556-5557)` |
| Direction | In |
| Action | Allow |
| Program | the installed server binary (`{app}\upcast.exe`, i.e. `upcast.exe` next to the app) |
| Protocol | TCP |
| Local port | `5556-5557` (5557 main UI+API+media; 5556 compat `/terminate`) |
| Profiles | `domain,private` — **never `public`** |
| Enabled | Yes |

**Why `domain,private` and never `public`:** the Cast device and the phone are
on the home/LAN network, which Windows classifies as the Private profile (and
a corporate machine's trusted network as Domain). Leaving Public closed keeps
coffee-shop and guest networks from reaching the cast server. If you use a
public network, cast over it will not work — join a private/home network.

**Why program-scoped:** the rule applies only to the Upcast server executable,
a narrower surface than a bare port rule, and it survives a future port change
(only the rule body, not the program identity, would move).

## What happens automatically

- **Installer (`packaging/windows/upcast.iss`, Inno Setup):** runs elevated
  (`PrivilegesRequired=admin`). After install it runs
  `netsh advfirewall firewall delete rule name="…"` (ignoring "no rules
  match" on a first install) then
  `netsh advfirewall firewall add rule name="…" dir=in action=allow
  program="{app}\upcast.exe" protocol=TCP localport=5556-5557
  profile=domain,private enable=yes` — delete-then-add, so upgrades never
  stack duplicates. The uninstaller deletes exactly that named rule.
  The rule step is gated on the server binary being installed
  (`Check: ServerExeInstalled`), so the installer never leaves an inert rule
  behind.
- **In-app self-heal (`internal/fs/firewall_windows.go`):** at startup the
  server checks whether the rule exists and, if not, re-adds it (best-effort,
  non-blocking, hidden console). This covers portable/zip installs and repairs
  a rule wiped by a "reset firewall defaults". It never raises UAC on its own:
  when adding needs administrator rights it records that state, and the
  cast-reachability diagnostic (the "TV couldn't reach this computer" error)
  points at the one-step fix — run the installer once, or start Upcast as
  administrator once.
- **Set `UPCAST_SKIP_FIREWALL=1`** to disable the in-app self-heal (e.g. on
  machines where firewall policy must not be touched locally).

## Manual / enterprise (GPO) deployment

Run these in an **elevated** Command Prompt (or deploy as a GPO startup
script):

```bat
netsh advfirewall firewall delete rule name="Upcast - Cast server (TCP 5556-5557)"
netsh advfirewall firewall add rule name="Upcast - Cast server (TCP 5556-5557)" ^
  dir=in action=allow program="C:\Program Files\Upcast\upcast.exe" ^
  protocol=TCP localport=5556-5557 profile=domain,private enable=yes
```

(Adjust `program=` to wherever the server binary lives.) To remove it later:

```bat
netsh advfirewall firewall delete rule name="Upcast - Cast server (TCP 5556-5557)"
```

**Domain-joined / GPO-managed machines:** the enterprise firewall may be
centrally managed and ignore or revert local rules. The app detects the
failure and continues (install and cast start are never blocked by it); the
GPO command above is then the way to deploy the rule fleet-wide.

## Known limits

- **Third-party firewalls / AV / VPN:** `netsh` only touches Windows Defender
  Firewall. Norton/McAfee/VPN split-tunnel can still block inbound; the
  cast-reachability watchdog remains the safety net and its message names
  AV/VPN.
- **macOS:** inbound casting there is governed by the application firewall
  plus the **Local Network** runtime permission prompt (an OS dialog the app
  triggers by binding, not an installer rule). The reachability message calls
  it out; no rule to pre-add.
- **Linux:** distributions usually ship with no host firewall active. Where
  `firewalld`/`ufw` is in use, open the ports with the distribution's
  commands, e.g. for firewalld:
  `firewall-cmd --permanent --add-port=5556-5557/tcp && firewall-cmd --reload`
  (Upcast never mutates a Linux firewall automatically).
- **Security model (#32/#39/#41):** the firewall rule stays open on
  5556-5557 and is **not** narrowed to loopback — a loopback-only media
  server would be unreachable from the TV. Opening the OS port is orthogonal
  to the app-level source-IP/key authorization of what remote callers may do
  once in; do not "tidy up" this rule when tightening the app.

## Repository layout

- `packaging/windows/upcast.iss` — Inno Setup installer (rule add/remove).
- `internal/fs/firewall.go` — shared rule name/ports + netsh-arg builders.
- `internal/fs/firewall_windows.go` — in-app self-heal + elevated fix.
- `internal/fs/firewall_other.go` — non-Windows no-op.
- `internal/session/reachability.go` — the watchdog diagnostic that points at
  the fix when the TV still can't reach the server.
- `.github/workflows/build.yml` — `package-windows` job: builds the installer,
  runs the firewall integration test, silent-install/uninstall smoke.
