# Upcast

Upcast is a home media server written in Go. It indexes the videos on a
machine, streams them to phones, browsers and TVs, and casts to Google Cast
devices natively. It began as a replacement for the discontinued
Videostream desktop server and speaks the same protocol, so its phone apps can
still control it. It is not made or endorsed by the makers of Videostream.

Third-party work is listed in [THIRD_PARTY.md](THIRD_PARTY.md).

<p align="center">
  <a href="docs/promo/upcast-promo.mp4?raw=1"><img src="docs/promo/upcast-promo.webp" width="800" alt="Short silent preview: a folder of files becomes a library, a phone skips, pauses and drags a film playing on the TV, and the TV remote browses the library"></a>
</p>

[Get the full 90 second video, with sound](docs/promo/upcast-promo.mp4?raw=1) (9 MB download). Films shown: Blender Foundation and Blender Studio, Creative Commons Attribution, see the [credits](docs/promo/CREDITS.txt).

<p>
  <img src="docs/screenshots/readme/tv-home.png" width="49%" alt="TV app home: a featured title and a Continue watching row">
  <img src="docs/screenshots/readme/tv-library.png" width="49%" alt="TV app library: Movies, TV Series and Newest filters over a poster grid">
</p>

## What it does

- **Library.** Watches folders (`~/Downloads` on first run), groups episodes
  into series and seasons, and fetches titles, posters and ratings. A file
  still downloading is shown as downloading instead of failing to play, and a
  damaged download is flagged.
- **Playback everywhere.**
  - A phone and browser web app at `/app/`.
  - An Android TV app:
    [download it](https://github.com/DigitalCyberSoft/upcast/releases/download/tv-app/upcast-tv.apk)
    from GitHub, which is also where it gets its updates (see
    [tools/upcast-tv](tools/upcast-tv/README.md)).
  - Native casting to Chromecast and Google TV.
- **Streaming that fits the device.** Plays the original file directly when the
  device can decode it. Otherwise it streams HLS: it copies the video when the
  codec fits and transcodes on the GPU when it does not (VAAPI first, libx264
  as fallback). Adaptive quality moves between the original and lighter levels
  as the connection allows.
- **Watch progress.** Kept on the server, keyed by file, so a title resumes on
  any device. One watched rule everywhere: 90% in, or within the last 30
  seconds.
- **Subtitles and audio.** Embedded and side-car subtitles, OpenSubtitles
  search, per-series subtitle, audio track and volume boost that carry on to
  the next episode.
- **Several servers, one library.** The TV app finds every Upcast server on the
  network and merges their libraries:
  - A file on two servers (same name and size) is one title.
  - It plays from whichever server answers.
  - Its progress is written to every server that holds it.
  - Hiding a title on one server hides its copies on the others.
  - The TV loads its interface, and updates itself, from whichever server has
    the newest version.
- **Remote access** without a public IP, over Tailscale (see
  [docs/remote-access.md](docs/remote-access.md)) or WebRTC.
- **Torrents** (optional, off by default): stream a download while it lands.

<p>
  <img src="docs/screenshots/readme/tv-series.png" width="49%" alt="TV app series page: Resume, Play from beginning, Episodes and Shuffle">
  <img src="docs/screenshots/readme/tv-settings.png" width="49%" alt="TV app Settings: the connected server, the servers the library is merged from, and Switch server">
</p>
<p>
  <img src="docs/screenshots/readme/phone-app.png" width="260" alt="Phone web app: Continue watching and an alphabetical library">
</p>

The screenshots use generated test videos with made-up titles.

## Running it

```sh
go build -o upcast-server ./cmd/upcast-server
UPCAST_PUBLISH_LAN=1 UPCAST_PROBE_RESPONDER=1 ./upcast-server
```

- **Ports:**
  - TCP 5557: the web app, the API and the media.
  - TCP 5556: the legacy compatibility endpoint.
  - UDP 5557: the discovery probe the TV app sends.
- **Web pages:**
  - Open `http://<server>:5557/app/` on a phone or computer.
- **Data:** the library, progress and settings live in `UPCAST_DATA_DIR`.

Binaries in `cmd/`:

| Binary | What it is |
|---|---|
| `upcast-server` | The server. This is what to run on Linux and Windows. |
| `upcast` | The same server with a desktop control UI. |

### Settings

Configuration is by environment variable. The ones a home setup needs:

| Variable | Default | Effect |
|---|---|---|
| `UPCAST_DATA_DIR` | `~/.upcast` | Where the database, art cache and logs live. |
| `UPCAST_PUBLISH_LAN` | off | Let other devices on the LAN or tailnet use the web app and API. Media is always reachable, because a cast device pulls it. Needed for the TV app. |
| `UPCAST_PROBE_RESPONDER` | off | Answer the TV app's discovery probe. |
| `UPCAST_PROBE_NAME` | hostname | The name the TV app shows for this server. |
| `UPCAST_WATCH_DOWNLOADS` | on | Add `~/Downloads` to the library on first run. `0` disables it. |
| `UPCAST_ART_CAP` | `0` | `1` or more serves fetched posters; `0` uses video thumbnails only. |
| `UPCAST_CAST_ABR` | on | Adaptive quality for casts. `0` sends one quality per device. |
| `UPCAST_HLS_HWACCEL` | on | GPU transcoding. `0` forces software encoding. |
| `UPCAST_PORT`, `UPCAST_COMPAT_PORT` | `5557`, `5556` | The TCP ports. |
| `UPCAST_TORRENT_ENABLED` | off | The torrent module, which also needs the `torrent` build tag. |
| `UPCAST_WEBRTC` | on | Remote access over WebRTC. `0` disables it. |

`internal/config/config.go` documents every variable.

On Fedora, GPU encoding on AMD needs RPM Fusion's `mesa-va-drivers-freeworld`:
Fedora's own driver has H.264 and HEVC encoding switched off, and Upcast then
falls back to software encoding.

### As a user service (Linux)

Run it with systemd so it starts at boot and restarts if it stops.
`~/.config/systemd/user/upcast.service`:

```ini
[Unit]
Description=Upcast media server

[Service]
Environment=UPCAST_PUBLISH_LAN=1
Environment=UPCAST_PROBE_RESPONDER=1
Environment=UPCAST_PROBE_NAME=%H
Environment=UPCAST_ART_CAP=1
ExecStart=%h/bin/upcast-server
Restart=always
RestartSec=3
TimeoutStopSec=20

[Install]
WantedBy=default.target
```

```sh
systemctl --user daemon-reload
systemctl --user enable --now upcast
loginctl enable-linger "$USER"   # start at boot, without a login
```

- `Restart=always`, not `on-failure`: systemd treats exit 0 and SIGTERM as a
  clean stop, so `on-failure` leaves the server down after a plain `kill`.
  `systemctl --user stop upcast` still stops it.
- No `After=network-online.target`: a user unit cannot see that system unit,
  so it would not delay the start. At boot the server can start before the
  network is up; it keeps retrying the TV discovery group until it is.

On Windows, see [docs/INSTALL-windows.md](docs/INSTALL-windows.md) for the
firewall rule casting needs.

### Build stamps

Stamp the version and commit time, so the TV app can tell which server is
newest:

```sh
go build -ldflags "\
  -X github.com/DigitalCyberSoft/upcast/internal/config.version=0.1.0-dev-$(git rev-parse --short HEAD) \
  -X github.com/DigitalCyberSoft/upcast/internal/keystone.buildCommit=$(git log -1 --format=%ct)" \
  -o upcast-server ./cmd/upcast-server
```

A server running with `UPCAST_DEV_ASSETS=<repo>` serves the TV interface from
that checkout instead of the binary, and reports the checkout's commit instead.

## Development

```sh
go build ./... && go vet ./...
go test ./internal/<package>/
```

- Use isolated instances to test against a running server. Give each its own
  `UPCAST_DATA_DIR` and `UPCAST_PORT`, `UPCAST_COMPAT_PORT` and
  `UPCAST_PROBE_PORT`, so a test never touches the live server's progress or
  casts.
- With `UPCAST_DEV_ASSETS=<repo>`, edits to the TV interface and the web app
  take effect without rebuilding: `internal/keystone/receiver-patch.js`,
  `mock-receiver.html` and `internal/server/app/`.
- The TV app is built with `tools/upcast-tv/build.sh` (see its
  [README](tools/upcast-tv/README.md)).

## License

Copyright (C) 2026 DigitalCyberSoft

Upcast is free software under the [GNU Affero General Public License, version
3](LICENSE). Whoever passes on a changed version, or lets others use one over a
network, has to give them its source. There is no warranty.

Work of others in it has licences of its own, see [THIRD_PARTY.md](THIRD_PARTY.md).
