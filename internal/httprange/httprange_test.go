package httprange

import "testing"

// The first four cases are lifted from internal/media/source/direct_test.go
// so the shared parser keeps the direct-play semantics verbatim; the rest
// cover the suffix/open/unsatisfiable boundaries the torrent Reader handler
// depends on (issue #42).
func TestParse(t *testing.T) {
	cases := []struct {
		h    string
		size int64
		s, e int64
		ok   bool
	}{
		{"bytes=10-20", 100, 10, 20, true},
		{"bytes=10-", 100, 10, 99, true},
		{"bytes=x-5", 100, 0, 0, false},
		{"nonsense", 100, 0, 0, false},
		// Suffix ranges.
		{"bytes=-10", 100, 90, 99, true},
		{"bytes=-200", 100, 0, 99, true}, // suffix clamped to the resource
		{"bytes=-0", 100, 0, 0, false},
		// Open-ended / clamped end.
		{"bytes=0-", 100, 0, 99, true},
		{"bytes=5-1000", 100, 5, 99, true},
		{"bytes=100-", 100, 0, 0, false}, // start at the end: unsatisfiable
		{"bytes=1000-2000", 100, 0, 0, false},
		{"bytes=20-10", 100, 0, 0, false}, // end before start
		// Malformed.
		{"bytes=", 100, 0, 0, false},
		{"bytes=1-2-3", 100, 0, 0, false},
		{"bytes=1a-2", 100, 0, 0, false},
		{"range=1-2", 100, 0, 0, false},
		{"bytes=-", 100, 0, 0, false},
		{"bytes=-5", 0, 0, 0, false}, // empty resource: nothing satisfiable
		{"bytes=-5", 5, 0, 4, true},
	}
	for _, c := range cases {
		s, e, ok := Parse(c.h, c.size)
		if ok != c.ok || s != c.s || e != c.e {
			t.Errorf("Parse(%q, %d) = (%d, %d, %v), want (%d, %d, %v)",
				c.h, c.size, s, e, ok, c.s, c.e, c.ok)
		}
	}
}

// Single-range-only: a multi-range header must not be silently misread.
func TestParseMultiRangeRejected(t *testing.T) {
	if _, _, ok := Parse("bytes=0-1,5-6", 100); ok {
		t.Fatalf("multi-range header accepted, want rejected")
	}
}
