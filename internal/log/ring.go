package log

// ring.go adds a bounded, in-memory tail of recent log lines for the upcast
// /diagnostics bundle (issue #108). It is purely additive: every Infof/Errorf
// line is ALSO recorded here, so a headless, offline server can surface its own
// recent log + errors in a bug report without ever writing a log file or making
// an outbound call. A small dedicated mutex guards the buffers so recording
// never contends with the print mutex.

import "sync"

const (
	ringMax    = 500 // recent lines of every level kept for the tail
	ringErrMax = 80  // recent ERROR lines kept separately
)

var (
	ringMu   sync.Mutex
	ringAll  []string
	ringErrs []string
)

// record files one already-formatted line into the tail buffers. isErr also
// files it under the recent-errors buffer. Each buffer is trimmed to its cap by
// copying the live tail into a fresh backing array, so the trimmed prefix is
// released rather than retained behind a shared slice header.
func record(line string, isErr bool) {
	ringMu.Lock()
	ringAll = append(ringAll, line)
	if len(ringAll) > ringMax {
		ringAll = append(ringAll[:0:0], ringAll[len(ringAll)-ringMax:]...)
	}
	if isErr {
		ringErrs = append(ringErrs, line)
		if len(ringErrs) > ringErrMax {
			ringErrs = append(ringErrs[:0:0], ringErrs[len(ringErrs)-ringErrMax:]...)
		}
	}
	ringMu.Unlock()
}

// Tail returns up to the last n recorded log lines (all levels), oldest first.
// n <= 0 returns every retained line.
func Tail(n int) []string { return snapshot(ringAll, n) }

// RecentErrors returns up to the last n recorded ERROR lines, oldest first.
// n <= 0 returns every retained error line.
func RecentErrors(n int) []string { return snapshot(ringErrs, n) }

func snapshot(buf []string, n int) []string {
	ringMu.Lock()
	defer ringMu.Unlock()
	if n <= 0 || n > len(buf) {
		n = len(buf)
	}
	out := make([]string, n)
	copy(out, buf[len(buf)-n:])
	return out
}
