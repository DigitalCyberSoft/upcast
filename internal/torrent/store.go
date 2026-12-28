package torrent

// store.go is the cross-restart persistence for the torrent module (issue #42
// milestone 2). It is deliberately build-tag-free: the Record shape and the
// Store wrapper compile in BOTH builds so New's signature (stub.go and
// manager.go) can name *Store without a build-tag split. Only the real,
// `//go:build torrent` manager ever calls Save/Delete/All (and only the
// session layer ever constructs a Store), so the core build carries the type
// but never writes a record - the CollTorrents bucket stays empty unless the
// opt-in engine is compiled in AND enabled.
//
// One record per managed torrent, keyed by infohash. A record carries the
// source the engine re-adds from on boot: the bencoded metainfo when known
// (immediate fast-resume, no peers needed to re-fetch metadata) and/or the
// original magnet URI (re-resolves metadata via peers/DHT). The managed data
// files already live in TorrentDownloadsDir, so re-adding lets anacrolix
// re-hash and resume the existing pieces.

import (
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// Record is one persisted torrent. MetainfoB64 is the base64 of the bencoded
// metainfo (the manager encodes/decodes it); Magnet is the original magnet
// URI. At least one of the two is set so the engine can re-add on boot.
type Record struct {
	// InfoHash is the hex infohash - the stable per-item id the record is
	// keyed on (matches Item.ID / Item.InfoHash).
	InfoHash string
	// Magnet is the source magnet URI, "" for a .torrent-file add.
	Magnet string
	// MetainfoB64 is the base64-encoded bencoded metainfo, "" until known
	// (a magnet has none until its metadata resolves; finalize backfills it).
	MetainfoB64 string
	// Name is the best-known display name at persist time (may be "" for a
	// magnet whose metainfo has not resolved yet).
	Name string
	// AddedAtMS is the wall-clock add time (unix ms), for ordering.
	AddedAtMS int64
}

// Store persists torrent Records to a bbolt collection (store.CollTorrents),
// mirroring the other typed stores in internal/store. A nil *Store disables
// persistence (the manager then behaves exactly like milestone 1).
type Store struct{ coll *store.Collection }

// NewStore wraps a collection as the torrent persistence store. The session
// layer builds it from st.Collection(store.CollTorrents) and passes it to New.
func NewStore(coll *store.Collection) *Store { return &Store{coll: coll} }

// Save upserts a record by infohash (insert on first add, merge on the
// finalize backfill that adds the resolved metainfo/name). A nil Store or an
// empty infohash is a no-op.
func (s *Store) Save(r Record) error {
	if s == nil || s.coll == nil || r.InfoHash == "" {
		return nil
	}
	if r.AddedAtMS == 0 {
		r.AddedAtMS = time.Now().UnixMilli()
	}
	doc := store.Doc{
		"infoHash":  r.InfoHash,
		"magnet":    r.Magnet,
		"metainfo":  r.MetainfoB64,
		"name":      r.Name,
		"addedAtMs": r.AddedAtMS,
	}
	// Upsert merges (nedb $set): the finalize backfill can pass a partial
	// record (metainfo/name only) without clobbering the stored magnet/addedAt.
	_, err := s.coll.Upsert(store.Query{"infoHash": r.InfoHash}, doc)
	return err
}

// Delete drops the record for an infohash (called from Remove). A nil Store is
// a no-op.
func (s *Store) Delete(infoHash string) error {
	if s == nil || s.coll == nil || infoHash == "" {
		return nil
	}
	_, err := s.coll.Remove(store.Query{"infoHash": infoHash})
	return err
}

// All returns every persisted record (boot-reload reads it once). A nil Store
// yields no records.
func (s *Store) All() ([]Record, error) {
	if s == nil || s.coll == nil {
		return nil, nil
	}
	docs, err := s.coll.Find(store.Query{})
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(docs))
	for _, d := range docs {
		ih := d.GetString("infoHash")
		if ih == "" {
			continue
		}
		out = append(out, Record{
			InfoHash:    ih,
			Magnet:      d.GetString("magnet"),
			MetainfoB64: d.GetString("metainfo"),
			Name:        d.GetString("name"),
			AddedAtMS:   d.GetInt64("addedAtMs"),
		})
	}
	return out, nil
}
