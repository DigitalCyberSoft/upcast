//go:build !linux && !darwin && !windows

package library

// contiguousPrefix is unsupported on platforms without a portable sparse-hole
// probe wired up (BSDs, ...; Windows uses FSCTL_QUERY_ALLOCATED_RANGES in
// frontier_windows.go). The plan's documented limitation: on these platforms
// the engine-free path cannot compute a safe prefix, so in-progress items can
// only be surfaced through a client piece-bitmap source (Deluge fastresume),
// which is cross-platform.
func contiguousPrefix(path string, align int64) (prefix, size int64, ok bool) {
	return 0, 0, false
}

// bytesOnDisk is unsupported off Linux/macOS/Windows (no portable stat blocks API).
func bytesOnDisk(path string) (int64, bool) {
	return 0, false
}
