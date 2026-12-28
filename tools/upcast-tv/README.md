# Upcast Android TV app (`io.dcs.upcast`)

A thin Android TV **WebView** that loads the Upcast receiver
(`/mock-receiver?app=1&host=<name>`) from a server on the LAN. It is what
`/get.apk` serves: the Go binary embeds it as `internal/keystone/upcast-tv.apk`
(`//go:embed`, served by `GetApk`).

The app itself is deliberately small. The interface is the server-driven
receiver page, so a receiver update reaches every TV on its next load without
reinstalling the app.

## What it does

- **Finds every server.** It sends a UDP multicast probe
  (`238.255.255.250:5557`, `{"event":"probe"}`; servers answer
  `{"event":"probeResponse","name":..}` from their LAN address). It rescans
  every 60 seconds while the receiver is on screen, and pauses in the
  background.
  - A server stays listed for 30 minutes after it last answered, and the
    connected one always does. Multicast is lossy, so one missed reply must not
    drop a server.
  - The list is saved (`SharedPreferences` key `peers`), so the first page load
    after a restart merges the other servers at once.
- **One library across servers (1.7+).** The page gets that list from
  `window.UpcastApp.servers()` and merges every server's library into one view:
  - A file on two servers (same name and size) is one card, played from the
    first server holding it that answers.
  - Progress is written to every server holding it. When progress is read, the
    newest record wins.
  - A title hidden on any server is hidden everywhere.
  - A server that stops answering drops out of the view, and its titles come
    back when it answers again.
- **Loads from the newest server (1.8+).** Each server reports
  `GET /app-version`: the commit time of the receiver it serves, and the app
  versionCode it offers.
  - At launch the app loads the receiver from the reachable server with the
    newest receiver. The saved server wins a tie.
  - While running, it moves to a newer server it hears, but only when the page
    says nothing is playing or previewing (`window.UPCAST_CAN_SWITCH`).
- **Settings follow the TV (1.9+).** The page keeps its settings in
  localStorage, which the browser keeps per server address. The app holds one
  copy (`UpcastApp.prefs()` / `savePrefs(json)`, `SharedPreferences` key
  `page_prefs`), so layout, quality, subtitles, per-show choices and resume
  points stay the same whichever server the page loads from.
- **Choosing a server.** On first run, or when no known server answers, it
  shows a D-pad picker with manual entry. **MENU**, or **Settings > Switch
  server**, reopens the picker. Back on the picker returns to the receiver. The
  choice is saved as `server_ip` / `server_name`.
- **Remote keys.** Forwards D-pad, OK, Back and media keys into the WebView as
  JS `keydown` events, which drive the receiver's remote UI.
- **Screen.** Held on only while a video plays, as a lease the page renews
  (`UpcastApp.keepAwake`), so the TV can still sleep and start its screensaver.
- **Self-update (GitHub first from 1.10+).** Once a day the app asks GitHub
  which app is the newest: `upcast-tv.json` in the release `tv-app` of this
  repository. Settings shows it, and "Get the latest app" downloads
  `upcast-tv.apk` from the same release and opens the system installer through a
  `content://` URI (`UpdateProvider`).
  - A server on the network that offers a newer app than GitHub goes first, and
    a server is asked when GitHub does not answer (`Updates.java`).
  - The TV sends GitHub nothing but the request itself.
- **Deep links.** See below.

## Source

- `src/io/dcs/upcast/MainActivity.java`: discovery, server choice, the WebView,
  key forwarding, the screen lease, the update download. No XML layouts.
- `src/io/dcs/upcast/AppBridge.java`: the `window.UpcastApp` JS bridge
  (`servers()`, `switchServer()`, `keepAwake()`, `downloadUpdate()`, `prefs()`,
  `savePrefs()`).
- `src/io/dcs/upcast/Updates.java`: which newer app there is, on GitHub and on the
  servers.
- `src/io/dcs/upcast/UpdateProvider.java`: serves the downloaded APK to the
  installer.
- `AndroidManifest.xml`: `LEANBACK_LAUNCHER` + `LAUNCHER`, INTERNET, Wi-Fi
  multicast and install permissions, cleartext HTTP, minSdk 21 / targetSdk 33.
- `res/`: launcher icon and TV banner.
- The signing key is not in the repo. `build.sh` makes one of your own at
  `~/.config/upcast/tv-signing.p12` on its first run. Keep it: a TV takes an
  update only when it is signed with the same key. For the same reason, change
  the address in `Updates.java` when you give your own build to others.

Keep every class top-level. build-tools 34's d8 crashes dexing a nested or
anonymous class compiled by a current JDK; lambdas are fine.

## Build

```sh
bash tools/upcast-tv/build.sh
```

Requires an Android SDK (build-tools 34.0.0 + platform android-33) and a JDK.
Point at them with `ANDROID_SDK_ROOT`, `BUILD_TOOLS_VERSION`, `PLATFORM_VERSION`
and `JAVAC` / `JAVA_HOME`. The script runs aapt2, javac, d8, zipalign and
apksigner, and writes the signed APK to `internal/keystone/upcast-tv.apk`.
Rebuild and redeploy the server afterwards so `/get.apk` serves it.

**Releasing a new version:**
1. Bump `android:versionCode` and `android:versionName` in the manifest.
2. Bump `ApkVersionCode` and `ApkVersion` in
   `internal/keystone/receiverdebug.go`. `TestApkVersionMatchesManifest` fails
   when the two disagree. Settings compares the app's version with
   `ApkVersion` to show "Update available", and from 1.10 on the app
   compares version codes itself.
3. Build it, and put it on GitHub with `tools/upcast-tv/release.sh`. TVs find it
   within a day, or at once when somebody opens "Get the latest app" and presses
   OK.

## Testing on a TV

The app enables WebView remote debugging, so the receiver can be driven over
CDP:

```sh
adb mdns services                       # lists the TV's pairing and connect ports
adb pair <tv-ip>:<pairing-port> <code>  # code from Wireless debugging > Pair device
adb connect <tv-ip>:<connect-port>
adb install -r internal/keystone/upcast-tv.apk
adb forward tcp:9555 localabstract:webview_devtools_remote_$(adb shell pidof io.dcs.upcast)
```

Then open `http://127.0.0.1:9555/json`, or attach Playwright with
`connect_over_cdp`. Installing kills the running app, so check that nothing is
playing first.

The emulator's multicast does **not** reach the host LAN, so discovery finds
nothing there. Test the saved-server path and manual entry in the emulator, and
discovery on a real device.

## Deep links (1.6+)

The app answers `ACTION_VIEW` for the `upcast` scheme, so anything that can start
an activity on the TV can hand it a title to play:

    adb shell am start -a android.intent.action.VIEW \
        -d 'upcast://play?path=/home/you/Downloads/Show/S01E03.mkv&seconds=120'

- `path` (or `mediaId`) is a full path or a bare filename; the server resolves it.
  Required: without it the intent is ignored.
- `seconds` is optional. Omit it and playback resumes where the server's progress
  store says the title was left, which is what a launcher card wants. Give it only
  to override that position.
- Quote the URI when going through `adb shell` or any shell: the `&` would
  otherwise split the command.

The link is played by the receiver page (`window.UPCAST_DEEP_LINK`, mock-receiver.html),
so resume, quality and per-series settings all take the same path as a normal play.
If the link arrives before the receiver exists (a cold start) or while the app is on
the server picker, it is held and played once the receiver is up. With the activity in
`singleTop`, a link that arrives while the app runs switches the title without
restarting the receiver.
