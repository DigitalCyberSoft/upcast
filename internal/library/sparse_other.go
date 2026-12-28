//go:build !linux && !darwin && !windows

package library

// isSparse reports whether a file is sparse. Other platforms have no
// portable stat blocks API here; sparse detection is disabled.
func isSparse(path string) bool {
	return false
}
