package store

// reset_guard_test.go pins SetFileProgress's reset guard: a near-start write
// (a receiver reload/idle reporting the position back at ~0) must not clobber a
// substantial resume point saved moments ago for the same title - the bug that
// wiped a 41-minute position to 0. A forward move, a different title/duration,
// a small prior position, and a finished mark are all let through.

import "testing"

func TestSetFileProgressResetGuard(t *testing.T) {
	newP := func() *Progress {
		st, err := Open(t.TempDir())
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st.Progress()
	}
	get := func(p *Progress, path string) float64 { v, _, _ := p.GetFileProgress(path); return v }

	t.Run("glitch reset is ignored", func(t *testing.T) {
		p, path := newP(), "/m/ep.mkv"
		_ = p.SetFileProgress(path, 2464, 3269)
		_ = p.SetFileProgress(path, 0, 3269) // receiver reset to the start
		if got := get(p, path); got != 2464 {
			t.Errorf("progress = %v, want 2464 (kept)", got)
		}
	})
	t.Run("forward move saved", func(t *testing.T) {
		p, path := newP(), "/m/ep.mkv"
		_ = p.SetFileProgress(path, 2464, 3269)
		_ = p.SetFileProgress(path, 2500, 3269)
		if got := get(p, path); got != 2500 {
			t.Errorf("progress = %v, want 2500", got)
		}
	})
	t.Run("different duration allowed", func(t *testing.T) {
		p, path := newP(), "/m/ep.mkv"
		_ = p.SetFileProgress(path, 2464, 3269)
		_ = p.SetFileProgress(path, 0, 1800) // different media entirely
		if got := get(p, path); got != 0 {
			t.Errorf("progress = %v, want 0 (allowed)", got)
		}
	})
	t.Run("no prior record stored", func(t *testing.T) {
		p, path := newP(), "/m/fresh.mkv"
		_ = p.SetFileProgress(path, 8, 600)
		if got := get(p, path); got != 8 {
			t.Errorf("progress = %v, want 8", got)
		}
	})
	t.Run("small prior position does not block a start", func(t *testing.T) {
		p, path := newP(), "/m/ep.mkv"
		_ = p.SetFileProgress(path, 50, 600)
		_ = p.SetFileProgress(path, 10, 600)
		if got := get(p, path); got != 10 {
			t.Errorf("progress = %v, want 10 (allowed)", got)
		}
	})
	t.Run("finished mark never blocked", func(t *testing.T) {
		p, path := newP(), "/m/ep.mkv"
		_ = p.SetFileProgress(path, 2464, 3269)
		_ = p.SetFileProgress(path, 3269, 3269) // finished == duration
		if got := get(p, path); got != 3269 {
			t.Errorf("progress = %v, want 3269", got)
		}
	})
}
