//go:build !windows

package library

import (
	"os"
	"testing"
)

// markSparse is a no-op off Windows: extending a file with ftruncate leaves
// a hole on every Linux/macOS filesystem the tests run on.
func markSparse(t *testing.T, f *os.File) {}

// flushSparse is a no-op off Windows: SEEK_HOLE already accounts for dirty,
// not-yet-allocated pages.
func flushSparse(t *testing.T, f *os.File) {}
