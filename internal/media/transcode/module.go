package transcode

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

func debugf(format string, args ...interface{}) {
	log.Debugf("upcast:ffmpeg", format, args...)
}

// How far ffmpeg runs ahead of the device: it is stopped at the first number of segments and goes on
// below the second. A film would otherwise be written to the disk whole.
const (
	DefaultMaxChunks    = 15
	DefaultMaxChunkWait = 10
	// DefaultReadyChunks is how many segments must be buffered before the
	// transcode signals "ready" (which lets the cast LOAD proceed). Starting a
	// Chromecast from a playlist that holds only the first 4s segment makes it
	// rebuffer repeatedly for the first seconds (a "pauses/stutters after
	// starting" churn, observed live on a real cast). A few segments up front
	// means the receiver's first playlist fetch already has a healthy buffer.
	DefaultReadyChunks  = 3
	DefaultTailInterval = 350 * time.Millisecond
	// stopGracePeriod is how long Stop waits for ffmpeg to exit after the
	// interrupt before force-killing it. ffmpeg has been seen to ignore the
	// interrupt (a live cast left one encode alive), and Stop's callback only
	// fires once the process exits, so without a hard kill the unload blocks
	// forever: the next load hangs and the ffmpeg leaks. Observed live.
	stopGracePeriod = 3 * time.Second
)

// Chunk is one segment.
type Chunk struct {
	Name     string
	Duration float64
}

// Module is an ffmpeg that cuts its output into segments itself, and the segments the device has not
// played yet. Those it has are deleted.
type Module struct {
	ffmpegPath     string
	attachmentsDir string // where ffmpeg runs, and so where the fonts of the file land
	outputDir      string // the segments, and chunks.csv, the list of them
	args           []string

	maxChunkWait int
	maxChunks    int
	readyChunks  int

	id        int64     // registry id; monotonic, highest live id = most recent
	primary   bool      // the primary rendition (vs an ABR fallback variant)
	startedAt time.Time // when ffmpeg launched (stray-reaper age guard)

	mu      sync.Mutex
	chunks  []Chunk
	deleted int  // how many came before chunks[0]
	taken   bool // the device has loaded a segment
	paused  bool
	done    bool // ffmpeg has ended
	stopped bool

	cmd       *exec.Cmd
	tail      *LineTail
	ready     func(err error)
	readyOnce sync.Once
	exited    chan struct{}
	cleaned   chan struct{}
}

// New prepares a run of ffmpeg. The args name the segments and the list in outputDir.
func New(ffmpegPath, attachmentsDir, outputDir string, args []string) *Module {
	return &Module{
		id: nextID(), ffmpegPath: ffmpegPath, attachmentsDir: attachmentsDir, outputDir: outputDir, args: args,
		maxChunkWait: DefaultMaxChunkWait, maxChunks: DefaultMaxChunks, readyChunks: DefaultReadyChunks,
		exited: make(chan struct{}), cleaned: make(chan struct{}),
	}
}

// OutputDir is the folder of the segments.
func (m *Module) OutputDir() string { return m.outputDir }

// Start runs ffmpeg. onReady is called once: when there are enough segments to begin with, when
// ffmpeg has ended before that, or with its error.
func (m *Module) Start(onReady func(err error)) error {
	list := filepath.Join(m.outputDir, "chunks.csv")
	f, err := os.Create(list) // empty: one from a run before would count as this one's
	if err != nil {
		return fmt.Errorf("transcode: %w", err)
	}
	f.Close()
	m.ready = onReady
	said := &stderrTail{}
	m.cmd = exec.Command(m.ffmpegPath, m.args...)
	m.cmd.Dir, m.cmd.Stdout, m.cmd.Stderr = m.attachmentsDir, said, said
	if err := m.cmd.Start(); err != nil {
		return fmt.Errorf("transcode: cannot start ffmpeg: %w", err)
	}
	m.startedAt = time.Now()
	register(m) // track for shutdown StopAll + stray reaping
	// From its start, not its end: ffmpeg may write to the list before the tail first looks at it.
	m.tail = NewLineTailFromStart(list, DefaultTailInterval)
	go m.tail.Start(m.onListLine, func(err error) { debugf("%s: %v", list, err) })
	go m.wait(said)
	return nil
}

// wait sees ffmpeg to its end.
func (m *Module) wait(said *stderrTail) {
	err := m.cmd.Wait()
	if err != nil {
		debugf("ffmpeg ended: %v (%s)", err, said.String())
		err = withStderr(err, said) // surface ffmpeg's own reason to the caller
	} else {
		// The list is complete now. Read it out before counting: the first line takes an ffprobe,
		// and on a busy computer a short encode looked as if it had made nothing.
		m.tail.Drain()
	}
	m.mu.Lock()
	m.done, m.paused = true, false
	if err == nil && len(m.chunks) == 0 {
		err = errors.New("transcode: ffmpeg produced no output")
	}
	m.mu.Unlock()
	deregister(m)
	close(m.exited)
	m.fireReady(err)
}

// fireReady calls onReady, unless it has been.
func (m *Module) fireReady(err error) {
	m.readyOnce.Do(func() {
		if m.ready != nil {
			m.ready(err)
		}
	})
}

// onListLine takes a finished segment from the list: "name,start,end".
func (m *Module) onListLine(line string) {
	f := strings.Split(strings.TrimSpace(line), ",")
	if len(f) < 3 {
		return
	}
	c := Chunk{Name: f[0]}
	start, err1 := strconv.ParseFloat(f[1], 64)
	end, err2 := strconv.ParseFloat(f[2], 64)
	c.Duration = end - start
	if m.known() == 0 || err1 != nil || err2 != nil {
		// The start of the first one is not to be trusted: ffmpeg counts it from where it was told
		// to begin, not from the keyframe it did begin at.
		c.Duration = probe.GetDurationSync(filepath.Join(m.outputDir, c.Name))
	}
	m.mu.Lock()
	m.chunks = append(m.chunks, c)
	n, ahead := len(m.chunks), 0.0
	for _, c := range m.chunks {
		ahead += c.Duration
	}
	// Not before the device has loaded one: a lower quality that it does not use yet has to keep up
	// with the film, as it may change to it at any time.
	enough := m.taken && n >= m.maxChunks && ahead > 10
	done := m.done
	m.mu.Unlock()
	if enough {
		m.signal(true)
	}
	if !done && n >= m.readyChunks {
		m.fireReady(nil)
	}
}

// known is how many segments there have been.
func (m *Module) known() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleted + len(m.chunks)
}

// GetChunkList returns the segments there are, how many came before them, and whether these are the
// last. That is said only of the last few, as the device may stop asking for the list when it is.
func (m *Module) GetChunkList() (chunks []Chunk, before int, last bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.chunks), m.deleted, m.done && len(m.chunks) <= 3
}

// ConsumeChunk serves a segment. The oldest goes once the device is well past it: it may ask for the
// last few again.
func (m *Module) ConsumeChunk(name string, w http.ResponseWriter) {
	m.mu.Lock()
	at := slices.IndexFunc(m.chunks, func(c Chunk) bool { return c.Name == name })
	stopped, done, low := m.stopped, m.done, len(m.chunks) < m.maxChunkWait
	m.taken = true
	m.mu.Unlock()
	if stopped {
		return
	}
	if low {
		m.resumeProcess()
	}
	if at < 0 {
		return
	}
	f, err := os.Open(filepath.Join(m.outputDir, name))
	if err != nil {
		http.Error(w, "segment is gone", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	io.Copy(w, f)
	if at > 2 || done {
		m.dropOldest()
	}
}

func (m *Module) dropOldest() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.chunks) == 0 {
		return
	}
	if err := os.Remove(filepath.Join(m.outputDir, m.chunks[0].Name)); err != nil {
		debugf("%v", err) // Stop takes the folder
	}
	m.chunks = m.chunks[1:]
	m.deleted++
}

func (m *Module) resumeProcess() { m.signal(false) }

// signal holds ffmpeg or lets it go on. Windows has no signals for that, so there it runs on.
func (m *Module) signal(hold bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused == hold || m.done || m.stopped || m.cmd == nil || runtime.GOOS == "windows" {
		return
	}
	sig := contSignal
	if hold {
		sig = stopSignal
	}
	if err := m.cmd.Process.Signal(sig); err != nil {
		debugf("ffmpeg %d: %v: %v", m.cmd.Process.Pid, sig, err) // it has just ended
		return
	}
	m.paused = hold
}

// Stop ends ffmpeg and deletes the segments. cb is called when both are gone.
func (m *Module) Stop(cb func()) {
	if cb == nil {
		cb = func() {}
	}
	m.resumeProcess() // one that is held cannot end
	m.mu.Lock()
	again, running := m.stopped, !m.done && m.cmd != nil
	m.stopped = true
	m.mu.Unlock()
	if again {
		go func() { <-m.cleaned; cb() }()
		return
	}
	if m.tail != nil {
		m.tail.Stop()
	}
	if !running {
		m.cleanup(cb)
		return
	}
	if m.cmd.Process.Signal(os.Interrupt) != nil {
		m.cmd.Process.Kill() // Windows cannot interrupt it; elsewhere it has ended, and nothing happens
	}
	go func() {
		select {
		case <-m.exited:
		case <-time.After(stopGracePeriod):
			m.cmd.Process.Kill()
			<-m.exited
		}
		m.cleanup(cb)
	}()
}

func (m *Module) cleanup(cb func()) {
	if m.tail != nil {
		// It may have the list open, or an ffprobe at the first segment. Not for ever: this can be
		// the tail itself, when onReady stops the module.
		select {
		case <-m.tail.doneCh:
		case <-time.After(stopGracePeriod):
		}
	}
	RemoveDir(m.outputDir)
	close(m.cleaned)
	cb()
}

// ReadCSV reads a whole list of segments.
func ReadCSV(r io.Reader) ([][3]string, error) {
	var rows [][3]string
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		f := strings.Split(strings.TrimSpace(lines.Text()), ",")
		if len(f) == 1 && f[0] == "" {
			continue
		}
		if len(f) != 3 {
			return nil, fmt.Errorf("not a segment: %q", lines.Text())
		}
		rows = append(rows, [3]string(f))
	}
	return rows, lines.Err()
}
