# Upcast

Upcast is a home media server written in Go. It indexes the videos on a
machine, streams them to phones, browsers and TVs, and casts to Google Cast
devices natively. It began as a replacement for the discontinued
Videostream desktop server and speaks the same protocol, so its phone apps can
still control it. It is not made or endorsed by the makers of Videostream.

<p align="center">
  <a href="docs/promo/upcast-promo.mp4?raw=1"><img src="docs/promo/upcast-promo.webp" width="800" alt="Upcast promo video"></a>
  <br>
  <a href="docs/promo/upcast-promo.mp4?raw=1">Full video with sound</a> &middot; <a href="docs/promo/CREDITS.txt">Film credits</a>
</p>

<p align="center">
  <img src="docs/screenshots/readme/tv-home.webp" width="49%" alt="Home screen on the TV">
  <img src="docs/screenshots/readme/tv-library.webp" width="49%" alt="Film library on the TV">
  <img src="docs/screenshots/readme/tv-series.webp" width="49%" alt="A series on the TV">
  <img src="docs/screenshots/readme/tv-playing.webp" width="49%" alt="A film playing on the TV">
</p>

## What it does

- **Library.** Watches folders (`~/Downloads` on first run), groups episodes
  into series and seasons, and fetches titles, posters and ratings. A file
  still downloading is shown as downloading instead of failing to play, and a
  damaged download is flagged.
- **Playback everywhere.**
  - A phone and browser web app at `/app/`.
  - Upcast for Android TV and Google TV
    ([download](https://github.com/DigitalCyberSoft/upcast/releases/download/tv-app/upcast-tv.apk)).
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
- **Several servers, one library.** On the TV, Upcast finds every server on the
  network and merges their libraries:
  - A file on two servers (same name and size) is one title.
  - It plays from whichever server answers.
  - Its progress is written to every server that holds it.
  - Hiding a title on one server hides its copies on the others.
  - The TV loads its interface from whichever server has the newest version.
- **Remote access** without a public IP, over Tailscale (see
  [docs/remote-access.md](docs/remote-access.md)) or WebRTC.
- **Torrents** (optional, off by default): stream a download while it lands.

<p align="center">
  <img src="docs/screenshots/readme/phone-library.webp" width="30%" alt="Library on the phone">
  <img src="docs/screenshots/readme/phone-remote.webp" width="30%" alt="Phone as the remote for the TV">
  <img src="docs/screenshots/readme/phone-subtitles.webp" width="30%" alt="Choosing subtitles on the phone">
</p>

## Running it

```sh
go build -o upcast-server ./cmd/upcast-server
UPCAST_PUBLISH_LAN=1 UPCAST_PROBE_RESPONDER=1 ./upcast-server
```

- **Ports:**
  - TCP 5557: the web app, the API and the media.
  - TCP 5556: the legacy compatibility endpoint.
  - UDP 5557: the probe a TV finds the server with.
- **Web app:** `http://<server>:5557/app/`, on a phone or computer.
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
| `UPCAST_PUBLISH_LAN` | off | Let other devices on the LAN or tailnet use the web app and API. Media is always reachable, because a cast device pulls it. Needed for Upcast on the TV. |
| `UPCAST_PROBE_RESPONDER` | off | Let TVs find this server. |
| `UPCAST_PROBE_NAME` | hostname | The name TVs show for this server. |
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

Stamp the version and commit time, so a TV can tell which server is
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
- Upcast for Android TV is built with `tools/upcast-tv/build.sh` (see its
  [README](tools/upcast-tv/README.md)).

## License

Copyright (C) 2026 DigitalCyberSoft. Licensed under the [AGPL-3.0](LICENSE).
Third-party work: [THIRD_PARTY.md](THIRD_PARTY.md).
