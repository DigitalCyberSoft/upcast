package transcode

// subtail.go: a Module-free subtitle .sub tail (the seekable pipeline has no
// Module, but its primary ffmpeg writes the same subtitle-track-N.sub files).

import "sync"

// TailSubtitleFile tails a subtitle .sub file, delivering each appended line on
// the returned channel. The stop func ends the tail; the tail goroutine (the
// SOLE sender) then closes the channel.
//
// stop must never close the channel itself. The consumer (a VTT HTTP stream)
// stops draining the moment its write fails - a seek tearing the transcode down
// under it - and then calls stop; by then the buffer has filled and the tail
// goroutine is blocked in a send. Closing the channel from stop there panics
// "send on closed channel" and takes the whole server down (observed live on a
// seek of a subtitled title). Instead stop signals via done, which both unblocks
// that pending send (dropping the line) and ends the tail loop; the goroutine
// closes the channel once Start has returned, so no send ever races the close.
func TailSubtitleFile(path string) (<-chan string, func(), error) {
	ch := make(chan string, 64)
	done := make(chan struct{})
	tail := NewLineTail(path, DefaultTailInterval)
	go func() {
		tail.Start(func(line string) {
			select {
			case ch <- line:
			case <-done: // stopped: drop rather than block or panic on a closed ch
			}
		}, func(err error) { debugf("subtitle tail error: %v", err) })
		close(ch) // sole sender closes, and only after Start has fully returned
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(done) // unblock a send waiting on a full buffer
			tail.Stop() // end the tail loop; the goroutine then closes ch
		})
	}
	return ch, stop, nil
}
