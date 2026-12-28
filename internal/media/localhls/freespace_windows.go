//go:build windows

package localhls

// freeBytes is not measured on Windows (ok=false): the temp dir is always used.
func freeBytes(string) (int64, bool) { return 0, false }
