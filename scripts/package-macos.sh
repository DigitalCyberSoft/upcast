#!/usr/bin/env bash
# package-macos.sh — build the Upcast.app bundle (issue #7): compile both
# binaries, assemble Contents/{MacOS,Helpers,Resources}, codesign bottom-up
# with hardened runtime, notarize + staple, and emit a .dmg.
#
# Requires macOS + Xcode command-line tools. Run from the repo root (or via
# CI). Signing identity and Apple notarization credentials come from the
# environment or the keychain — never from the repo:
#
#   CODESIGN_IDENTITY      e.g. "Developer ID Application: Jane Doe (TEAMID)"
#   NOTARY_APPLE_ID        Apple ID used for notarization
#   NOTARY_APP_PASSWORD    app-specific password (NOT the account password)
#   NOTARY_TEAM_ID         Apple Team ID
#   (or NOTARY_KEYCHAIN_PROFILE — the name of a profile created with
#    `xcrun notarytool store-credentials`; NOTARY_TEAM_ID then optional)
#
# With no CODESIGN_IDENTITY the script still assembles the bundle and skips
# signing/notarization — for local layout testing only; Gatekeeper will
# block the unsigned .app, which is expected.
#
# Env overrides: VERSION (default 0.1.0), BUILD (default 1), ARCHS
# (default "arm64 x86_64" — universal; set "arm64" to build for the host
# arch only when cross-lipo is unavailable).
#
# Bundle layout (one signature, one Local-Network prompt, and the server
# child inherits the GUI as its responsible process for TCC):
#   Upcast.app/Contents/
#     Info.plist                    # packaging/macos/Info.plist + version
#     MacOS/upcast-desktop          # Gio GUI (cgo: Cocoa/Metal)
#     Helpers/upcast-server         # cmd/upcast-server (pure Go)
#     Resources/upcast.icns         # optional; skipped when absent

set -euo pipefail

cd "$(dirname "$0")/.." # repo root

VERSION="${VERSION:-0.1.0}"
BUILD="${BUILD:-1}"
ARCHS="${ARCHS:-arm64 x86_64}"

APP="dist/Upcast.app"
CONTENTS="$APP/Contents"
PLIST_TEMPLATE="packaging/macos/Info.plist"
ENTITLEMENTS="packaging/macos/entitlements.plist"

if [ "$(uname -s)" != "Darwin" ]; then
    echo "package-macos.sh: this script builds the .app bundle and must run on macOS (use the CI package-macos job)." >&2
    exit 1
fi

rm -rf dist
mkdir -p "$CONTENTS/MacOS" "$CONTENTS/Helpers" "$CONTENTS/Resources" dist/build

# --- 1. build both binaries (universal via lipo) ----------------------------
# The GUI is cgo (Cocoa/Metal); the server is pure Go. Xcode 12+ ships the
# SDK for both arches, so cross-compiling cgo between arm64/x86_64 works on
# either host.
for arch in $ARCHS; do
    echo "==> building upcast-desktop ($arch)"
    (cd desktop && CGO_ENABLED=1 GOARCH=$arch go build -o "../dist/build/upcast-desktop-$arch" .)
    echo "==> building upcast-server ($arch)"
    CGO_ENABLED=0 GOARCH=$arch go build -o "dist/build/upcast-server-$arch" ./cmd/upcast-server
done

if [ "$(echo $ARCHS | wc -w)" -gt 1 ]; then
    lipo -create -output "$CONTENTS/MacOS/upcast-desktop" dist/build/upcast-desktop-*
    lipo -create -output "$CONTENTS/Helpers/upcast-server" dist/build/upcast-server-*
else
    cp dist/build/upcast-desktop-* "$CONTENTS/MacOS/upcast-desktop"
    cp dist/build/upcast-server-* "$CONTENTS/Helpers/upcast-server"
fi

# --- 2. bundle contents ------------------------------------------------------
# The legacy /ui web client (the filesystem public/ dir) was removed (refs #40):
# the shipping browser client is the embedded PWA (//go:embed in the server
# binary), so the bundle no longer copies a public/ tree.
if [ -f packaging/macos/upcast.icns ]; then
    cp packaging/macos/upcast.icns "$CONTENTS/Resources/upcast.icns"
else
    echo "==> warning: packaging/macos/upcast.icns not found — the bundle ships without an icon"
fi
sed -e "s/\${VERSION}/$VERSION/g" -e "s/\${BUILD}/$BUILD/g" \
    "$PLIST_TEMPLATE" > "$CONTENTS/Info.plist"

# --- 3. codesign bottom-up (helper, then main, then the bundle) --------------
# --deep is deprecated/unreliable; the inner binaries must each carry their
# own signature before the bundle seal is applied, or notarization rejects
# the whole bundle. Entitlements apply to the main executable (the only
# code that runs in-process).
if [ -n "${CODESIGN_IDENTITY:-}" ]; then
    echo "==> codesigning (identity: $CODESIGN_IDENTITY)"
    codesign --force --options runtime --timestamp \
        --sign "$CODESIGN_IDENTITY" \
        "$CONTENTS/Helpers/upcast-server"
    codesign --force --options runtime --timestamp \
        --sign "$CODESIGN_IDENTITY" \
        "$CONTENTS/MacOS/upcast-desktop"
    codesign --force --options runtime --timestamp \
        --entitlements "$ENTITLEMENTS" --sign "$CODESIGN_IDENTITY" "$APP"
    codesign --verify --deep --strict "$APP"
else
    echo "==> CODESIGN_IDENTITY unset — skipping signing (unsigned layout test only; Gatekeeper will block this .app)"
fi

# --- 4. .dmg -----------------------------------------------------------------
DMG="dist/Upcast-$VERSION-$BUILD.dmg"
hdiutil create -volname "Upcast" -srcfolder "$APP" -ov -format UDZO "$DMG"

# --- 5. notarize + staple (only when credentials are present) ----------------
if [ -z "${CODESIGN_IDENTITY:-}" ]; then
    echo "==> notarization skipped (no signing identity)"
    exit 0
fi

NOTARY_ARGS=()
if [ -n "${NOTARY_KEYCHAIN_PROFILE:-}" ]; then
    NOTARY_ARGS+=(--keychain-profile "$NOTARY_KEYCHAIN_PROFILE")
    if [ -n "${NOTARY_TEAM_ID:-}" ]; then NOTARY_ARGS+=(--team-id "$NOTARY_TEAM_ID"); fi
elif [ -n "${NOTARY_APPLE_ID:-}" ] && [ -n "${NOTARY_APP_PASSWORD:-}" ]; then
    NOTARY_ARGS+=(--apple-id "$NOTARY_APPLE_ID" --password "$NOTARY_APP_PASSWORD")
    if [ -n "${NOTARY_TEAM_ID:-}" ]; then NOTARY_ARGS+=(--team-id "$NOTARY_TEAM_ID"); fi
else
    echo "==> notarization credentials missing — the .app is signed but NOT notarized (local dev build)" >&2
    exit 0
fi

echo "==> notarizing (this is an Apple round-trip; may take minutes)"
xcrun notarytool submit "$DMG" "${NOTARY_ARGS[@]}" --wait
xcrun stapler staple "$APP"
xcrun stapler staple "$DMG"

# --- 6. final verification ----------------------------------------------------
codesign --verify --deep --strict "$APP"
spctl -a -vvv --type exec "$APP"
xcrun stapler validate "$APP"
echo "==> done: $DMG (signed, notarized, stapled)"
