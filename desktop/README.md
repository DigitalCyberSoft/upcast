# Upcast Desktop

The native desktop window — the 1:1 visible version of the server UI
(the original Videostream desktop app's look, driven by the keystone
HTTP API). Go + Gio; no Node, no webview.

## macOS packaging (signing, notarization, permissions) — issue #7

The distributable is ONE `.app` bundle whose main executable is this GUI,
with the server shipped as a bundled helper binary:

    Upcast.app/Contents/
      Info.plist                    # packaging/macos/Info.plist (versioned)
      MacOS/upcast-desktop          # this GUI (cgo: Cocoa/Metal)
      Helpers/upcast-server         # cmd/upcast-server (pure Go)

One bundle → one code signature, one Info.plist, one Local-Network prompt.
The GUI spawns the helper as a CHILD process (`desktop/serverchild.go`,
darwin-only), so the server inherits the GUI as its *responsible process*
for TCC — which is what lets the first-run `~/Downloads` permission prompt
actually appear instead of being silently denied to a headless process. The
child is killed when the GUI exits; an already-running server (dev mode,
`UPCAST_URL` / `-server` elsewhere) always wins and nothing is spawned.

### Build / sign / notarize

    # On macOS with Xcode command-line tools:
    CODESIGN_IDENTITY="Developer ID Application: Jane Doe (TEAMID)" \
    NOTARY_APPLE_ID=jane@example.com \
    NOTARY_APP_PASSWORD=xxxx-xxxx-xxxx-xxxx \
    NOTARY_TEAM_ID=TEAMID \
    ./scripts/package-macos.sh

The script builds both binaries (universal via `lipo`, default
`arm64 x86_64`), assembles the bundle, signs bottom-up with
`--options runtime` (helper, then GUI, then the bundle — never `--deep`),
submits to `xcrun notarytool --wait`, staples, and emits
`dist/Upcast-<version>-<build>.dmg`. With no `CODESIGN_IDENTITY` it still
assembles the bundle unsigned (layout testing only — Gatekeeper will block
it). Credentials come from env / keychain (`NOTARY_KEYCHAIN_PROFILE`), never
from the repo. CI runs the same script in the gated `package-macos` job
(tag pushes / `workflow_dispatch` with signing secrets).

### The two permission prompts (Developer-ID, non-sandboxed)

- **Local Network** (cast discovery): the first mDNS query raises the system
  prompt automatically — declared via `NSLocalNetworkUsageDescription` +
  `NSBonjourServices=_googlecast._tcp` in Info.plist. The managed
  `com.apple.developer.networking.multicast` entitlement is a phase-2
  follow-up (Apple approval + embedded provisioning profile) and is
  deliberately not shipped yet; if discovery ever returns no devices on some
  macOS versions, users can pin a receiver with `UPCAST_CAST_DEVICE`
  (bypasses mDNS entirely).
- **~/Downloads** (first-run default watch): a runtime TCC consent prompt —
  no entitlement, no security-scoped bookmarks (App Sandbox concepts; this
  build is not sandboxed, per #42). The scan runs in the server child whose
  responsible process is the GUI, so the prompt surfaces. If the user denies
  it, the watch is NOT silently skipped: the one-shot `DOWNLOADS_FOLDER_ADDED`
  flag is left unset (a later boot after granting access retries), the
  denial is recorded (`DOWNLOADS_TCC_DENIED`), surfaced on `/status`
  (`downloadsTccDenied`), and shown as a one-line nudge in this app's
  Settings → Library (and the PWA's library view). Manual grant fallback:
  System Settings → Privacy & Security → Files and Folders → enable Upcast,
  then relaunch.

### Environment knobs

`UPCAST_WATCH_DOWNLOADS=0` disables the first-run Downloads watch; the GUI's
spawn logic is off unless the executable actually runs from an `.app`
bundle, and off entirely on Linux/Windows (which keep launching the server
independently).

## Build

    cd desktop
    PKG_CONFIG_PATH=... go build -o upcast-desktop .

The Gio X11 backend needs the X11 dev packages (`x11 xkbcommon
xkbcommon-x11 x11-xcb xcursor xfixes wayland-client wayland-cursor egl
wayland-egl` pkg-config modules). On a host without
`libxkbcommon-x11-devel`, extract the devel RPM into a local prefix:

    dnf download libxkbcommon-x11-devel   # no root needed
    rpm2cpio *.rpm | cpio -idm -D ~/.local/xkbdevel
    ln -s /usr/lib64/libxkbcommon-x11.so.0 ~/.local/xkbdevel/lib64/libxkbcommon-x11.so
    sed -i 's|^prefix=/usr$|prefix=~/.local/xkbdevel|' \
      ~/.local/xkbdevel/lib64/pkgconfig/xkbcommon-x11.pc
    export PKG_CONFIG_PATH=~/.local/xkbdevel/lib64/pkgconfig:/usr/lib64/pkgconfig

## Run

    ./upcast-desktop [-server http://127.0.0.1:5557]   # or UPCAST_URL

Points at the Upcast server; pairs automatically (headless AutoPair);
identity + prefs persist in `~/.upcast/desktop.json`.

Reaching the server from outside the home LAN without a public IP or
UPnP (Tailscale tailnet): see `docs/remote-access.md`.

## UI (1:1 with the original)

- Orange header: logo, wordmark, icon bar (cast / theme / settings / help).
  The theme button cycles Night mode Auto → Light → Dark (parity with the
  PWA app bar; Settings › Video › Night mode sets a specific mode).
- Placeholder backdrop image (the original couch photo was copyrighted and
  was removed — refs #40; neutral placeholder until owner-approved art
  lands); the loaded media's art dimmed while casting.
- Recent-media bar: CONTINUE WATCHING / RECENT DOWNLOADS — 145px art
  tiles with gradient titles + orange progress bars; tap → resume
  dialog or the TV picker.
- Dialogs: TV picker (sorted), Settings (library folders, subtitles,
  video, account), file browser (add folder / play a single video),
  resume-watching, up-next.
- Playback view: indigo header (title/time), dark footer with the
  seeker, CC toggle, volume, stop and play/pause.
