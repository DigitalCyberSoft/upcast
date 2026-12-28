package metadata

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

func statTimes(path string) (ms, size int64) {
	s := stampOf(path)
	return s.ms, s.size
}

// TestStampOfOldRecords: a record from before the time was kept in nanoseconds still counts, so an
// update does not look up the whole library again.
func TestStampOfOldRecords(t *testing.T) {
	file := stamp{ms: 1700000000123, ns: 123456789, size: 5}
	for _, c := range []struct {
		name string
		rec  store.ResolvedMetaCache
		want bool
	}{
		{"old record", store.ResolvedMetaCache{MTimeMS: file.ms, Size: 5}, true},
		{"same time", store.ResolvedMetaCache{MTimeMS: file.ms, MTimeNS: file.ns, Size: 5}, true},
		{"written again within the millisecond", store.ResolvedMetaCache{MTimeMS: file.ms, MTimeNS: file.ns + 1000, Size: 5}, false},
		{"other size", store.ResolvedMetaCache{MTimeMS: file.ms, MTimeNS: file.ns, Size: 6}, false},
	} {
		if got := file.unchanged(c.rec); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
