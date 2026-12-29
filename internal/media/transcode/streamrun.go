package transcode

// streamrun.go runs one ffmpeg producing a CONTINUOUS MPEG-TS stream on
// stdout (the seekable cast pipeline's producer). Unlike Module (which lets
// ffmpeg's ssegment muxer cut files and tails its CSV), a StreamRun's output
// is cut into exact, map-aligned segments by SplitTS - ffmpeg's segmenter
// semantics (run-relative cut points, cue-dependent seek landings) are too
// unpredictable to reproduce a fixed segment map across restarts.
//
// Lifecycle contract: the OWNER goroutine reads Stdout() to EOF (via SplitTS)
// and then calls WaitErr() - os/exec requires the pipe be drained before Wait.
// Stop() only signals ffmpeg (TERM, then KILL after a grace) - the resulting
// EOF unblocks the owner, whose WaitErr() does the reaping.

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// StreamRun is one live ffmpeg streaming MPEG-TS to stdout.
type StreamRun struct {
	id        int64
	primary   bool
	outputDir string // the segment dir this run feeds (registry/diagnostics)
	startedAt time.Time

	cmd    *exec.Cmd
	stdout io.ReadCloser
	stderr stderrTail

	mu      sync.Mutex
	stopped bool
	exited  bool
	exitErr error

	waitOnce sync.Once
	doneCh   chan struct{}
}

// StartStreamRun launches ffmpeg with args (cwd workDir, so attachment dumps
// land where they always have) and registers it in the live-transcode
// registry. outputDir is the segment directory the run feeds.
func StartStreamRun(ffmpegPath, workDir, outputDir string, args []string, primary bool) (*StreamRun, error) {
	r := &StreamRun{
		id:        nextID(),
		primary:   primary,
		outputDir: outputDir,
		doneCh:    make(chan struct{}),
	}
	cmd := exec.Command(ffmpegPath, args...)
	cmd.Dir = workDir
	cmd.Stderr = &r.stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		out.Close()
		return nil, err
	}
	r.cmd = cmd
	r.stdout = out
	r.startedAt = time.Now()
	register(r)
	return r, nil
}

// Stdout is the TS stream. Read it to EOF, then call WaitErr.
func (r *StreamRun) Stdout() io.Reader { return r.stdout }

// WaitErr reaps ffmpeg (idempotent) and returns its exit error. Call only
// after Stdout has been drained to EOF (the owner-goroutine contract above).
func (r *StreamRun) WaitErr() error {
	r.waitOnce.Do(func() {
		err := r.cmd.Wait()
		r.mu.Lock()
		r.exited = true
		if err != nil {
			// A stop-initiated TERM/KILL is a normal teardown, not a failure.
			stopped := r.stopped
			r.exitErr = withStderr(err, &r.stderr)
			if stopped {
				r.exitErr = errStopped
			}
			debugf("stream ffmpeg %d exited: %v (%s)", r.id, err, r.stderr.String())
		}
		r.mu.Unlock()
		deregister(r)
		close(r.doneCh)
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exitErr
}

// stderrTailMax bounds the ffmpeg stderr kept per process. Enough for the
// error lines of a failed start; a long encode that logs a recoverable error
// per frame cannot grow memory without limit.
const stderrTailMax = 4096

// stderrErrMax bounds how much of that tail is folded into a returned error.
const stderrErrMax = 512

// stderrTail is an io.Writer keeping only the last stderrTailMax bytes written.
// Safe for concurrent writes (os/exec may copy stdout and stderr into the same
// writer from two goroutines).
type stderrTail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(p) >= stderrTailMax {
		t.buf = append(t.buf[:0], p[len(p)-stderrTailMax:]...)
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - stderrTailMax; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

// String is the retained tail, whitespace-trimmed.
func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// withStderr folds the tail of ffmpeg's stderr into its exit error, so a failed
// run reports ffmpeg's own reason (e.g. "Could not bind ZMQ socket ...") rather
// than a bare "exit status N". The original error stays reachable via
// errors.Is/As. Returns err unchanged when it is nil or stderr is empty.
func withStderr(err error, tail *stderrTail) error {
	if err == nil {
		return nil
	}
	msg := tail.String()
	if msg == "" {
		return err
	}
	// One line: ffmpeg's lines joined with " | " (CR/LF and runs of space folded).
	msg = strings.Join(strings.Fields(strings.ReplaceAll(msg, "\n", " | ")), " ")
	if len(msg) > stderrErrMax {
		cut := len(msg) - stderrErrMax
		for cut < len(msg) && !utf8.RuneStart(msg[cut]) {
			cut++ // do not split a multi-byte rune
		}
		msg = "..." + msg[cut:]
	}
	return fmt.Errorf("%w: ffmpeg: %s", err, msg)
}

var errStopped = &stoppedError{}

type stoppedError struct{}

func (*stoppedError) Error() string { return "transcode: stream run stopped" }

// Exited reports whether ffmpeg has been reaped.
func (r *StreamRun) Exited() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exited
}

// Stop terminates ffmpeg: TERM, then KILL after the grace period (ffmpeg has
// been seen ignoring the interrupt). The pipe EOF unblocks the owner, whose
// WaitErr does the reaping; cb (optional) fires once the process is gone.
func (r *StreamRun) Stop(cb func()) {
	r.mu.Lock()
	already := r.stopped
	r.stopped = true
	r.mu.Unlock()
	if already {
		if cb != nil {
			go func() { <-r.doneCh; cb() }()
		}
		return
	}
	if p := r.cmd.Process; p != nil && p.Signal(os.Interrupt) != nil {
		_ = p.Kill() // Windows cannot interrupt it; elsewhere it has ended, and nothing happens
	}
	go func() {
		select {
		case <-r.doneCh:
		case <-time.After(stopGracePeriod):
			if p := r.cmd.Process; p != nil {
				_ = p.Kill()
			}
			select {
			case <-r.doneCh:
			case <-time.After(stopGracePeriod):
				// The owner never drained/reaped (should not happen): force the
				// reap here so the process cannot zombie.
				_ = r.WaitErr()
			}
		}
		if cb != nil {
			cb()
		}
	}()
}

// Stopped reports whether Stop was called (a TERM/KILL exit is then expected).
func (r *StreamRun) Stopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

// liveTranscode (registry) surface.
func (r *StreamRun) ID() int64                { return r.id }
func (r *StreamRun) PrimaryFlag() bool        { return r.primary }
func (r *StreamRun) StartedAtTime() time.Time { return r.startedAt }
func (r *StreamRun) OutputDir() string        { return r.outputDir }
