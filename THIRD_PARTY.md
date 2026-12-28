# Third-party work in Upcast

## Files in this repository

| What | Where | Licence |
|---|---|---|
| hls.js 1.7.1, by Dailymotion and contributors | `internal/server/app/hls.min.js` | [Apache 2.0](licenses/Apache-2.0.txt) |
| Lato, by Lukasz Dziedzic | `desktop/assets/fonts/` | [SIL OFL 1.1](licenses/OFL-1.1-Lato.txt) |
| Roboto and Material Icons, by Google | `desktop/assets/fonts/` | [Apache 2.0](licenses/Apache-2.0.txt) |
| The ISO 639-2 language codes, by the Library of Congress | `internal/iso639/iso639-2.txt` | published [for use in databases](https://www.loc.gov/standards/iso639-2/ascii_8bits.html) |
| Adwaita Mono, by the GNOME Project and the Iosevka authors | inside the `sample-font.mkv` test files | SIL OFL 1.1 |
| Films by Blender Foundation and Blender Studio | `docs/promo/` | Creative Commons Attribution, see [the credits](docs/promo/CREDITS.txt) |

## Go modules

Downloaded when the programs are built. Each module carries its own licence text.

| Module | Version | Licence | Used by |
|---|---|---|---|
| gioui.org | v0.10.2 | MIT | desktop window |
| gioui.org/shader | v1.0.9 | MIT | desktop window |
| github.com/ImVexed/fasturl | v0.0.0-20230304231329-4e41488060f3 | MIT | server |
| github.com/RoaringBitmap/roaring | v1.2.3 | Apache-2.0 | server |
| github.com/alecthomas/atomic | v0.1.0-alpha2 | MIT | server |
| github.com/anacrolix/btree | v0.0.0-20251201064447-d86c3fa41bd8 | Apache-2.0 | server |
| github.com/anacrolix/chansync | v0.7.0 | MIT | server |
| github.com/anacrolix/dht/v2 | v2.23.0 | MPL-2.0 | server |
| github.com/anacrolix/envpprof | v1.4.0 | MIT | server |
| github.com/anacrolix/generics | v0.1.1-0.20251125230353-15d98d46693b | MPL-2.0 | server |
| github.com/anacrolix/go-libutp | v1.3.2 | MIT | server |
| github.com/anacrolix/log | v0.17.1-0.20251118025802-918f1157b7bb | MPL-2.0 | server |
| github.com/anacrolix/missinggo | v1.3.0 | MIT | server |
| github.com/anacrolix/missinggo/perf | v1.0.0 | MIT | server |
| github.com/anacrolix/missinggo/v2 | v2.10.0 | MIT | server |
| github.com/anacrolix/mmsg | v1.0.1 | MPL-2.0 | server |
| github.com/anacrolix/multiless | v0.4.0 | MPL-2.0 | server |
| github.com/anacrolix/stm | v0.5.0 | MIT | server |
| github.com/anacrolix/sync | v0.5.5-0.20251119100342-d78dd1f686f1 | MPL-2.0 | server |
| github.com/anacrolix/torrent | v1.61.0 | MPL-2.0 | server |
| github.com/anacrolix/upnp | v0.1.4 | MPL-2.0 | server |
| github.com/bahlo/generic-list-go | v0.2.0 | BSD | server |
| github.com/benbjohnson/immutable | v0.4.1-0.20221220213129-8932b999621d | MIT | server |
| github.com/bradfitz/iter | v0.0.0-20191230175014-e8f45d346db8 | BSD | server |
| github.com/btcsuite/btcd/btcec/v2 | v2.3.4 | ISC | server |
| github.com/btcsuite/btcd/btcutil | v1.1.5 | ISC | server |
| github.com/btcsuite/btcd/chaincfg/chainhash | v1.1.0 | ISC | server |
| github.com/buger/jsonparser | v1.1.1 | MIT | server |
| github.com/cenkalti/backoff | v2.2.1+incompatible | MIT | server |
| github.com/cespare/xxhash | v1.1.0 | MIT | server |
| github.com/coder/websocket | v1.8.12 | ISC | server |
| github.com/davecgh/go-spew | v1.1.1 | ISC | server |
| github.com/decred/dcrd/crypto/blake256 | v1.1.0 | ISC | server |
| github.com/decred/dcrd/dcrec/secp256k1/v4 | v4.4.0 | ISC | server |
| github.com/dustin/go-humanize | v1.0.1 | MIT | server |
| github.com/edsrzf/mmap-go | v1.1.0 | BSD | server |
| github.com/fsnotify/fsnotify | v1.10.1 | BSD | server |
| github.com/go-llsqlite/adapter | v0.0.0-20230927005056-7f5ce7f0c916 | none given | server, only when built with the `torrent` tag |
| github.com/go-llsqlite/crawshaw | v0.5.6-0.20250312230104-194977a03421 | ISC | server |
| github.com/go-logr/logr | v1.4.3 | Apache-2.0 | server |
| github.com/go-logr/stdr | v1.2.2 | Apache-2.0 | server |
| github.com/go-text/typesetting | v0.3.4 | BSD | desktop window |
| github.com/go-zeromq/zmq4 | v0.17.0 | BSD | server |
| github.com/gogo/protobuf | v1.3.2 | BSD | server |
| github.com/google/btree | v1.1.2 | Apache-2.0 | server |
| github.com/google/go-cmp | v0.7.0 | BSD | server |
| github.com/google/uuid | v1.6.0 | BSD | server |
| github.com/gorilla/websocket | v1.5.3 | BSD | server |
| github.com/grandcat/zeroconf | v1.0.0 | MIT | server |
| github.com/huandu/xstrings | v1.3.2 | MIT | server |
| github.com/huin/goupnp | v1.3.0 | BSD | server |
| github.com/josharian/intern | v1.0.0 | MIT | server |
| github.com/json-iterator/go | v1.1.12 | MIT | server |
| github.com/klauspost/cpuid/v2 | v2.2.10 | MIT | server |
| github.com/mailru/easyjson | v0.9.0 | MIT | server |
| github.com/miekg/dns | v1.1.62 | BSD | server |
| github.com/modern-go/concurrent | v0.0.0-20180306012644-bacd9c7ef1dd | Apache-2.0 | server |
| github.com/modern-go/reflect2 | v1.0.2 | Apache-2.0 | server |
| github.com/mr-tron/base58 | v1.2.0 | MIT | server |
| github.com/multiformats/go-multihash | v0.2.3 | MIT | server |
| github.com/multiformats/go-varint | v0.0.6 | MIT | server |
| github.com/nbd-wtf/go-nostr | v0.52.3 | MIT | server |
| github.com/pion/datachannel | v1.6.2 | MIT | server |
| github.com/pion/dtls/v3 | v3.1.5 | MIT | server |
| github.com/pion/ice/v4 | v4.4.0 | MIT | server |
| github.com/pion/interceptor | v0.1.47 | MIT | server |
| github.com/pion/logging | v0.2.4 | MIT | server |
| github.com/pion/mdns/v2 | v2.1.0 | MIT | server |
| github.com/pion/randutil | v0.1.0 | MIT | server |
| github.com/pion/rtcp | v1.2.17 | MIT | server |
| github.com/pion/rtp | v1.10.5 | MIT | server |
| github.com/pion/sctp | v1.11.1 | MIT | server |
| github.com/pion/sdp/v3 | v3.0.19 | MIT | server |
| github.com/pion/srtp/v3 | v3.0.12 | MIT | server |
| github.com/pion/stun/v3 | v3.1.6 | MIT | server |
| github.com/pion/transport/v4 | v4.0.2 | MIT | server |
| github.com/pion/turn/v5 | v5.0.12 | MIT | server |
| github.com/pion/webrtc/v4 | v4.2.18 | MIT | server |
| github.com/pkg/errors | v0.9.1 | BSD | server |
| github.com/protolambda/ctxlock | v0.1.0 | MIT | server |
| github.com/puzpuzpuz/xsync/v3 | v3.5.1 | Apache-2.0 | server |
| github.com/rs/dnscache | v0.0.0-20211102005908-e0241e321417 | MIT | server |
| github.com/sirupsen/logrus | v1.9.3 | MIT | server |
| github.com/skip2/go-qrcode | v0.0.0-20200617195104-da1b6568686e | MIT | server |
| github.com/spaolacci/murmur3 | v1.1.0 | BSD | server |
| github.com/tidwall/btree | v1.8.1 | MIT | server |
| github.com/tidwall/gjson | v1.18.0 | MIT | server |
| github.com/tidwall/match | v1.1.1 | MIT | server |
| github.com/tidwall/pretty | v1.2.1 | MIT | server |
| github.com/vishen/go-chromecast | v0.3.4 | Apache-2.0 | server |
| github.com/wlynxg/anet | v0.0.5 | BSD | server |
| go.etcd.io/bbolt | v1.5.0 | MIT | server |
| go.opentelemetry.io/auto/sdk | v1.2.1 | Apache-2.0 | server |
| go.opentelemetry.io/otel | v1.38.0 | Apache-2.0 | server |
| go.opentelemetry.io/otel/metric | v1.38.0 | Apache-2.0 | server |
| go.opentelemetry.io/otel/trace | v1.38.0 | Apache-2.0 | server |
| golang.org/x/crypto | v0.54.0 | BSD | server |
| golang.org/x/exp | v0.0.0-20251113190631-e25ba8c21ef6 | BSD | server |
| golang.org/x/exp/shiny | v0.0.0-20250408133849-7e4ce0ab07d0 | BSD | desktop window |
| golang.org/x/image | v0.26.0 | BSD | desktop window |
| golang.org/x/image | v0.45.0 | BSD | server |
| golang.org/x/net | v0.48.0 | BSD | desktop window |
| golang.org/x/net | v0.57.0 | BSD | server |
| golang.org/x/sync | v0.22.0 | BSD | server |
| golang.org/x/sys | v0.39.0 | BSD | desktop window |
| golang.org/x/sys | v0.47.0 | BSD | server |
| golang.org/x/text | v0.32.0 | BSD | desktop window |
| golang.org/x/text | v0.41.0 | BSD | server |
| golang.org/x/time | v0.14.0 | BSD | server |
| lukechampine.com/blake3 | v1.1.6 | MIT | server |
