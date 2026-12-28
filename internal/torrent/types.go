// Package torrent is the optional, off-by-default, build-flag-gated
// BitTorrent module (issue #42, epic milestone 1): an in-process
// anacrolix/torrent engine that lets a user paste a magnet URI or upload a
// .torrent, add it to the library immediately as a downloading item with
// live progress/rate/ETA, and stream it through a piece-blocking, capped
// Range reader once the deterministic readiness gate (internal/readiness)
// flips it to streamable.
//
// The whole engine lives behind `//go:build torrent` (manager.go, gate.go):
// the core build compiles only this file and stub.go, so it carries zero
// engine code, symbols or listener - that is what keeps the store build
// (app stores, AV posture) clean. Everything here is content-neutral: no
// bundled trackers or indexers, and the engine only ever fetches what the
// user adds.
//
// Milestone-1 scope (this PR): Add/List/Remove, per-item state via
// /status and /torrents, the piece-blocking Reader, and the readiness gate.
// Deferred to milestone 2: persistence + fast-resume across restarts,
// completion fold-in via the library downloadwatcher, the #37 display-name
// pipeline, and the #38 live progress push.
package torrent

import (
	"net/http"
)

// Item is one managed torrent's per-item state snapshot, exposed additively
// through /status (torrents[]) and /torrents (the keystone adapter maps it
// to keystone.TorrentDoc).
type Item struct {
	// ID is the stable per-item id (the infohash hex) - unique across
	// restarts, which later milestones key persistence on.
	ID string
	// InfoHash is the infohash hex (== ID for now; kept separate so the
	// shape matches the future persistence record).
	InfoHash string
	// Name is the display name from the torrent metainfo. The #37 naming
	// pipeline (release-tag strip) is a documented seam for a later
	// milestone.
	Name string
	// State is one of readiness.StateQueued / StateDownloading /
	// StateReady / StateComplete.
	State string
	// SizeBytes is the full file size (0 while the metainfo resolves).
	SizeBytes int64
	// ProgressPct is the byte-completion percentage 0-100 (scattered
	// pieces included).
	ProgressPct float64
	// RateBps is the sustained download rate R, sampled between API reads.
	RateBps float64
	// ETASeconds is the readiness model's ETA to playable (0 once ready).
	ETASeconds float64
	// ETACompleteSeconds is the time to finish the whole download.
	ETACompleteSeconds float64
	// ReadinessPct is 0-100 toward the gate's threshold.
	ReadinessPct float64
	// Streamable is true once the deterministic gate (raw model + safety/
	// startup-buffer/tail policy + streak) says playback can start without
	// underrunning.
	Streamable bool
	// Error holds a non-fatal per-item message (e.g. a magnet whose
	// metainfo never resolved), empty when healthy.
	Error string
}

// Manager is the engine surface the rest of the server consumes. The real
// implementation is compiled only under the `torrent` build tag
// (manager.go); the default build supplies only New (stub.go), which
// returns nil unless the engine is compiled in - the core build therefore
// has no engine code, symbols or listener.
type Manager interface {
	// AddMagnet adds a "magnet:?..." URI. The metainfo (and therefore the
	// size/name) may still be resolving when the item is returned; a
	// background finalizer updates it as peers supply the info dict.
	AddMagnet(magnet string) (Item, error)
	// AddTorrentFile adds an uploaded .torrent file (bencoded metainfo).
	AddTorrentFile(fileName string, data []byte) (Item, error)
	// List snapshots all managed items. Each call is a rate/gate sample:
	// /status and /torrents polls drive the streak gate deterministically.
	List() []Item
	// Remove drops an item; deleteData also deletes its data files from
	// the managed downloads dir.
	Remove(id string, deleteData bool) error
	// ServeMedia serves an item's data with Range support. Reads block on
	// pieces; the servable frontier is capped to the contiguous prefix
	// while the item is not streamable (416 past it), mirroring the #43
	// prefix_serve.go proof.
	ServeMedia(w http.ResponseWriter, r *http.Request, id string)
	// Close shuts the engine down.
	Close() error
}
