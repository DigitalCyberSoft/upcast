#!/usr/bin/env bash
# Put the built TV app on GitHub, where every installed one looks for its update (Updates.java): the
# release "tv-app", whose two files are replaced each time.
#
#   bash tools/upcast-tv/release.sh [owner/repo]
#
# Needs gh, signed in to an account that may write there. The app goes first and its version last, so
# that no TV is ever told about an app that is not there yet.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=${1:-DigitalCyberSoft/upcast}
APK="$HERE/../../internal/keystone/upcast-tv.apk"
BT="${ANDROID_SDK_ROOT:-${ANDROID_HOME:-$HOME/Android/Sdk}}/build-tools/${BUILD_TOOLS_VERSION:-34.0.0}"

INFO=$("$BT/aapt2" dump badging "$APK" | head -1)
CODE=$(sed -n "s/.* versionCode='\([0-9]*\)'.*/\1/p" <<<"$INFO")
NAME=$(sed -n "s/.* versionName='\([^']*\)'.*/\1/p" <<<"$INFO")
[ -n "$CODE" ] && [ -n "$NAME" ] || { echo "cannot read the version of $APK"; exit 1; }
grep -q "android:versionCode=\"$CODE\" android:versionName=\"$NAME\"" "$HERE/AndroidManifest.xml" || { echo "the built app is $NAME ($CODE), the manifest says otherwise: run build.sh first"; exit 1; }

WORK=$(mktemp -d)
trap 'rm -f "$WORK/upcast-tv.json"; rmdir "$WORK"' EXIT
printf '{"versionCode": %s, "versionName": "%s"}\n' "$CODE" "$NAME" > "$WORK/upcast-tv.json"

NOTES="The Upcast app for Android TV and Google TV, version $NAME. Install upcast-tv.apk; from then on the app finds its updates here."
if gh release view tv-app -R "$REPO" >/dev/null 2>&1; then
  gh release edit tv-app -R "$REPO" --title "TV app $NAME" --notes "$NOTES"
else
  gh release create tv-app -R "$REPO" --title "TV app $NAME" --notes "$NOTES"
fi
gh release upload tv-app -R "$REPO" --clobber "$APK"
gh release upload tv-app -R "$REPO" --clobber "$WORK/upcast-tv.json"
echo "TV app $NAME ($CODE) is on https://github.com/$REPO/releases/tag/tv-app"
