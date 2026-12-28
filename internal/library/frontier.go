package library

// Frontier is the engine-free "how much of this in-progress download can we
// safely serve" answer for one file (issue #43). The safe region is the
// leading contiguous run of whole pieces from byte 0 - the only part of a
// sequential download that is guaranteed present - computed live from the
// filesystem (SEEK_HOLE) and, when configured, from the client's persisted
// piece bitmap (Deluge fastresume). No torrent engine and no client RPC are
// ever involved: everything here is read-only file access.
//
// The model was validated live against a real sequential Deluge download in
// the #43 feasibility thread: the identical Range request flipped 416→206 as
// the prefix grew, and decoded real HEVC frames from the served URL.
type Frontier struct {
	// Prefix is the safe contiguous prefix in bytes (floored to a whole
	// piece boundary): serve only [0, Prefix). It grows as the download
	// proceeds, so it must be recomputed per request/poll.
	Prefix int64
	// Size is the file's apparent (eventual) size in bytes.
	Size int64
	// Sequential reports whether the client downloads this file in
	// sequential mode (authoritative from the client state when
	// configured; presumed true on the plain SEEK_HOLE path, where a
	// usable leading run is the only evidence available).
	Sequential bool
	// PieceLength is the alignment the prefix was floored to (the client's
	// real piece length when known, else DefaultFrontierAlign).
	PieceLength int64
}

// DefaultFrontierAlign is the conservative whole-piece alignment used when no
// client piece length is known (the plan's fixed 1 MiB floor below the raw
// hole offset, dropping the partially-written trailing region).
const DefaultFrontierAlign = 1 << 20 // 1 MiB

// MinUsableFrontier is the smallest safe prefix a file must expose before we
// surface it as an in-progress streamable item. Below this there is no
// room for the container header, let alone a playable span.
const MinUsableFrontier = 1 << 20 // 1 MiB

// partialRecentWindow is how recently a file must have been written to for a
// download to count as going on, in milliseconds: the five minutes between two
// scans, and one to spare for the scan itself.
const partialRecentWindow = 6 * 60 * 1000
