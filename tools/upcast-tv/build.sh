#!/usr/bin/env bash
# Build the Upcast Android TV APK from source and drop it where the Go server
# embeds it (internal/keystone/upcast-tv.apk, served at /get.apk via //go:embed).
#
# Requires an Android SDK with build-tools 34.0.0 + platform android-33 and a JDK.
# Point ANDROID_SDK_ROOT at the SDK (defaults to ~/Android/Sdk).
#
#   bash tools/upcast-tv/build.sh
#
# The app is a thin WebView (io.dcs.upcast) that loads /mock-receiver?app=1 from a
# discovered/saved Upcast server. Source: MainActivity.java + AndroidManifest.xml.
# Signed with your own key: UPCAST_KEYSTORE, or ~/.config/upcast/tv-signing.p12, made on the first
# run together with its password file. Keep both, and never commit them: a TV takes an update only
# when it is signed with the same key.
# An app that had another key before: put that one next to it as tv-old.keystore (+ .pass), and the
# handover made with "apksigner rotate" as tv-signing.lineage. A TV with the older app then takes the
# update too. Android before 9 does not know handovers, and keeps checking the old key.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
SDK=${ANDROID_SDK_ROOT:-${ANDROID_HOME:-$HOME/Android/Sdk}}
BT_VER=${BUILD_TOOLS_VERSION:-34.0.0}
PLATFORM_VER=${PLATFORM_VERSION:-android-33}
BT="$SDK/build-tools/$BT_VER"
ANDROID_JAR="$SDK/platforms/$PLATFORM_VER/android.jar"
OUT="$HERE/../../internal/keystone/upcast-tv.apk"

for t in "$BT/aapt2" "$BT/d8" "$BT/zipalign" "$BT/apksigner"; do
  [ -x "$t" ] || { echo "missing build tool: $t (set ANDROID_SDK_ROOT / BUILD_TOOLS_VERSION)"; exit 1; }
done
[ -f "$ANDROID_JAR" ] || { echo "missing platform jar: $ANDROID_JAR"; exit 1; }
# Locate a JDK's javac: JAVAC override, then PATH, then JAVA_HOME, then a local JDK.
JAVAC="${JAVAC:-}"
if [ -z "$JAVAC" ]; then
  if command -v javac >/dev/null 2>&1; then JAVAC=$(command -v javac)
  elif [ -n "${JAVA_HOME:-}" ] && [ -x "$JAVA_HOME/bin/javac" ]; then JAVAC="$JAVA_HOME/bin/javac"
  else JAVAC=$(ls -1 "$HOME"/tools/jdk-*/bin/javac 2>/dev/null | head -1); fi
fi
{ [ -n "$JAVAC" ] && [ -x "$JAVAC" ]; } || { echo "no javac found (need a JDK; set JAVAC=/path/to/javac or JAVA_HOME)"; exit 1; }

WORK=$(mktemp -d /tmp/upcast-tv-build-XXXXXX)
trap 'rm -rf "$WORK"' EXIT
echo "SDK=$SDK  build-tools=$BT_VER  platform=$PLATFORM_VER"

# 1. compile + link resources -> base APK (manifest + resources) and gen/R.java
"$BT/aapt2" compile --dir "$HERE/res" -o "$WORK/res.zip"
"$BT/aapt2" link -o "$WORK/base.apk" \
  -I "$ANDROID_JAR" \
  --manifest "$HERE/AndroidManifest.xml" \
  -R "$WORK/res.zip" \
  --java "$WORK/gen" \
  --auto-add-overlay

# 2. compile Java (app + generated R) targeting 8 so d8 desugars cleanly.
# Keep app classes TOP-LEVEL (separate .java files, not nested): build-tools 34's
# r8 (8.2.2) throws an internal NPE ("String.length() ... parameter1 null") dexing
# nested classes compiled by this JDK.
mkdir -p "$WORK/classes"
"$JAVAC" -source 8 -target 8 -nowarn -classpath "$ANDROID_JAR" -d "$WORK/classes" \
  "$HERE"/src/io/dcs/upcast/*.java \
  "$WORK/gen/io/dcs/upcast/R.java"

# 3. dex
"$BT/d8" $(find "$WORK/classes" -name '*.class') --lib "$ANDROID_JAR" --min-api 21 --output "$WORK"

# 4. add classes.dex into the APK, align, sign
KS="${UPCAST_KEYSTORE:-$HOME/.config/upcast/tv-signing.p12}"
OLD="$(dirname "$KS")/tv-old.keystore"
LINEAGE="$(dirname "$KS")/tv-signing.lineage"
if [ ! -f "$KS" ]; then
  ( umask 077; mkdir -p "$(dirname "$KS")"
    head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' > "$KS.pass"
    "$(dirname "$JAVAC")/keytool" -genkeypair -storetype PKCS12 -keystore "$KS" -storepass:file "$KS.pass" \
      -alias upcast -keyalg RSA -keysize 3072 -validity 10950 -dname "CN=Upcast TV app" )
  echo "made a signing key: $KS (keep it, with $KS.pass)"
fi
SIGN=(--ks "$KS" --ks-pass "file:$KS.pass" --ks-key-alias upcast)
if [ -f "$LINEAGE" ]; then
  SIGN=(--ks "$OLD" --ks-pass "file:$OLD.pass" --next-signer "${SIGN[@]}" --lineage "$LINEAGE" --rotation-min-sdk-version 28)
fi
( cd "$WORK" && zip -qj base.apk classes.dex )
"$BT/zipalign" -f 4 "$WORK/base.apk" "$WORK/aligned.apk"
"$BT/apksigner" sign --v4-signing-enabled false "${SIGN[@]}" --out "$OUT" "$WORK/aligned.apk"

echo "built -> $OUT ($(stat -c%s "$OUT") bytes)"
"$BT/aapt2" dump badging "$OUT" 2>/dev/null | grep -E "^package:|launchable-activity:|sdkVersion:|targetSdkVersion:" || true
echo "Rebuild the server (deploy) so /get.apk serves this APK."
