//go:build !linux && !darwin && !windows

package library

import "testing"

// On platforms without a sparse-hole probe (Windows has one: see
// frontier_windows.go), the engine-free frontier must report "no safe
// prefix" so in-progress items are never offered through the agnostic path
// (they can still be surfaced via a client piece-bitmap source, which is
// cross-platform).
func TestContiguousPrefixUnsupported(t *testing.T) {
	prefix, size, ok := contiguousPrefix("whatever.mkv", 0)
	if ok {
		t.Fatalf("contiguousPrefix ok = true on this platform (prefix=%d size=%d)", prefix, size)
	}
}
