package transcode

// LineTail watches chunks.csv and subtitle .sub files: it polls the file every
// interval and emits newly-appended complete lines. Handles truncation and
// rotation by restarting from the top of the file.

import (
	"os"
	"strings"
	"sync"
	"time"
)

// LineTail watches path for appended lines.
type LineTail struct {
	path     string
	interval time.Duration
	stopCh   chan struct{}
	stopOnce sync.Once
	// fromStart reads the file from offset 0 instead of its size when Start
	// runs: for a file the caller just truncated, lines its writer appended
	// before the tail goroutine got scheduled are new, not history.
	fromStart bool
	drainCh   chan struct{}
	drainOnce sync.Once
	doneCh    chan struct{}
}

// NewLineTail creates a tail with the given poll interval.
func NewLineTail(path string, interval time.Duration) *LineTail {
	return &LineTail{path: path, interval: interval, stopCh: make(chan struct{}),
		drainCh: make(chan struct{}), doneCh: make(chan struct{})}
}

// NewLineTailFromStart is NewLineTail reading from offset 0 (see fromStart).
func NewLineTailFromStart(path string, interval time.Duration) *LineTail {
	t := NewLineTail(path, interval)
	t.fromStart = true
	return t
}

// Start polls the file until Stop. onLine receives each complete appended
// line without its trailing newline. If the file shrinks or is recreated
// (truncate/rotation) reading restarts from the beginning.
func (t *LineTail) Start(onLine func(string), onError func(error)) {
	defer close(t.doneCh)
	last := int64(0)
	var buf strings.Builder
	readLine := func(data string) {
		for {
			i := strings.IndexByte(data, '\n')
			if i < 0 {
				buf.WriteString(data)
				return
			}
			buf.WriteString(data[:i])
			onLine(buf.String())
			buf.Reset()
			data = data[i+1:]
		}
	}
	// Seed with the current end of file (tail semantics).
	if !t.fromStart {
		if fi, err := os.Stat(t.path); err == nil {
			last = fi.Size()
		}
	}
	for {
		draining := false
		select {
		case <-t.stopCh:
			if buf.Len() > 0 {
				onLine(buf.String())
			}
			return
		case <-t.drainCh:
			draining = true
		case <-time.After(t.interval):
		}
		finish := func() bool {
			if !draining {
				return false
			}
			if buf.Len() > 0 {
				onLine(buf.String())
			}
			return true
		}
		fi, err := os.Stat(t.path)
		if err != nil {
			if onError != nil && !os.IsNotExist(err) {
				onError(err)
			}
			if finish() {
				return
			}
			continue
		}
		size := fi.Size()
		if size < last {
			// Truncated or rotated: restart from the top.
			last = 0
			buf.Reset()
		}
		if size == last {
			if finish() {
				return
			}
			continue
		}
		f, err := os.Open(t.path)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			if finish() {
				return
			}
			continue
		}
		data := make([]byte, size-last)
		n, _ := f.ReadAt(data, last)
		f.Close()
		last += int64(n)
		if n > 0 {
			readLine(string(data[:n]))
		}
		if finish() {
			return
		}
	}
}

// Drain reads whatever the file holds now, delivers it (a final line with no
// newline included), stops the tail, and returns once every onLine call has
// finished. For a writer that has exited: its output is complete, so this
// replaces waiting a guessed interval for the next poll.
func (t *LineTail) Drain() {
	t.drainOnce.Do(func() { close(t.drainCh) })
	select {
	case <-t.doneCh:
	case <-t.stopCh:
		<-t.doneCh
	}
}

// Stop halts the tail.
func (t *LineTail) Stop() {
	t.stopOnce.Do(func() { close(t.stopCh) })
}
