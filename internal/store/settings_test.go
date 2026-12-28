package store

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSettings(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))

	// invalid key rejected
	if err := s.Set("NOT_A_KEY", true); err == nil {
		t.Fatal("invalid key accepted")
	}
	if _, err := s.Get("NOT_A_KEY"); err == nil {
		t.Fatal("invalid key accepted")
	}

	// defaults
	v, err := s.Get(KeyContinueWatchingEnabled)
	if err != nil || v != true {
		t.Fatalf("default: %v %v", v, err)
	}
	v, _ = s.Get(KeyPlaylistRepeatMode)
	if v != "off" {
		t.Fatalf("repeat default = %v", v)
	}
	// The surround policy defaults to "ac3" so an AC3 5.1 source passes
	// through automatically on capable devices (issue #3); "disabled" stays
	// available for audio-only sinks. Must stay in sync with the loader and
	// factory defaults (media/loader.go, media/source/profile.go).
	v, _ = s.Get(KeyAudioSurroundPolicy)
	if v != "ac3" {
		t.Fatalf("surround policy default = %v, want ac3", v)
	}
	v, _ = s.Get(KeyLastFileSystemScanTimes)
	if m, ok := v.(map[string]interface{}); !ok || m["VERY_LIKELY"].(float64) != 0 {
		t.Fatalf("scan times default: %v", v)
	}
	if v, _ = s.Get(KeyKeystoneID); v != nil {
		t.Fatalf("keystone default should be nil, got %v", v)
	}
	if v, _ = s.Get(KeyOpenSubtitlesToken); v != nil {
		t.Fatalf("location default should be nil, got %v", v)
	}

	// set / get round trip (JSON-encoded values, module 16)
	if err := s.Set(KeyKeystoneID, "abc-123"); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.Get(KeyKeystoneID); v != "abc-123" {
		t.Fatalf("keystone = %v", v)
	}
	obj := Doc{"a": float64(1), "b": "x"}
	if err := s.Set(KeySubtitleDefaultStyles, obj); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.Get(KeySubtitleDefaultStyles); !deepEqualMap(v, obj) {
		t.Fatalf("object round trip: %v", v)
	}

	// del returns the default again
	if err := s.Del(KeyKeystoneID); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.Get(KeyKeystoneID); v != nil {
		t.Fatalf("after del: %v", v)
	}

	// UPNP_ENABLED (issue #48): defaults off; the PWA's toggle round-trips a
	// bool so the setting survives restart.
	if v, _ = s.Get(KeyUPnPEnabled); v != false {
		t.Fatalf("UPNP_ENABLED default = %v, want false (strict opt-in)", v)
	}
	if err := s.Set(KeyUPnPEnabled, true); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.Get(KeyUPnPEnabled); v != true {
		t.Fatalf("UPNP_ENABLED after set = %v, want true", v)
	}
	if err := s.Set(KeyUPnPEnabled, false); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.Get(KeyUPnPEnabled); v != false {
		t.Fatalf("UPNP_ENABLED after disable = %v, want false", v)
	}

	// subscription events (module 16 emit)
	got := make(chan interface{}, 4)
	unsub := s.Subscribe(KeyOpenSubtitlesToken, func(v interface{}) { got <- v })
	s.Set(KeyOpenSubtitlesToken, "NYC")
	select {
	case g := <-got:
		if g != "NYC" {
			t.Fatalf("event value = %v", g)
		}
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
	unsub()
	s.Del(KeyOpenSubtitlesToken)
	select {
	case <-got:
		t.Fatal("event after unsubscribe")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestMetadataDefaultsKeylessOn asserts the deliberate default flip (refs #99):
// metadata resolution is on out of the box with the keyless Cinemeta provider.
func TestMetadataDefaultsKeylessOn(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))
	if v, err := s.Get(KeyMetadataProvider); err != nil || v != "cinemeta" {
		t.Fatalf("default metadata provider = %v (err %v), want cinemeta", v, err)
	}
	if v, err := s.Get(KeyMetadataOffline); err != nil || v != false {
		t.Fatalf("default METADATA_OFFLINE = %v (err %v), want false", v, err)
	}
}

func TestSettingsExpiry(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))
	// module 16 setExpires: {key, value, expiry: Date.now() + ttl}.
	//
	// Both reads compare the stored absolute deadline against wall-clock
	// time.Now(). Use a generous TTL for the "before expiry" read so it cannot
	// race the store's write+read round-trip: SetExpires is a bbolt write
	// (fsync on commit) and Get is a read, and on a slow / coarse-clock runner
	// (Windows CI has ~15ms timer granularity) that round-trip could exceed a
	// short TTL and lapse the value before it was ever read.
	if err := s.SetExpires(KeyOpenSubtitlesToken, "temp", (10 * time.Second).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get(KeyOpenSubtitlesToken); v != "temp" {
		t.Fatalf("before expiry: %v", v)
	}
	// Re-store with a deadline already in the past to exercise the expiry path
	// deterministically, without sleeping past a real wall-clock deadline.
	if err := s.SetExpires(KeyOpenSubtitlesToken, "temp", (-time.Second).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get(KeyOpenSubtitlesToken); v != nil {
		t.Fatalf("expired value should be gone: %v", v)
	}
	// the doc was deleted (module 16: this.del(t))
	if n, _ := s.c.Count(Query{"key": KeyOpenSubtitlesToken}); n != 0 {
		t.Fatalf("expired doc not deleted")
	}
}

func TestProgress(t *testing.T) {
	p := NewProgress(testDB(t).Collection("progress"))

	// module 50: setFileProgress upserts {path, progress, duration, lastWatched}
	if err := p.SetFileProgress("/v/a.mkv", 42.5, 7263.2); err != nil {
		t.Fatal(err)
	}
	prog, dur, err := p.GetFileProgress("/v/a.mkv")
	if err != nil || prog != 42.5 || dur != 7263.2 {
		t.Fatalf("get: %v %v %v", prog, dur, err)
	}
	// missing path -> 0,0 (module 50 returns (err, 0) on miss)
	prog, dur, err = p.GetFileProgress("/v/missing.mkv")
	if err != nil || prog != 0 || dur != 0 {
		t.Fatalf("missing: %v %v %v", prog, dur, err)
	}
	// empty path is a no-op (module 50: t && ...)
	if err := p.SetFileProgress("", 1, 1); err != nil {
		t.Fatal(err)
	}
	if n, _ := p.c.Count(Query{}); n != 1 {
		t.Fatalf("empty path created a doc")
	}

	// upsert preserves the record, updates progress
	if err := p.SetFileProgress("/v/a.mkv", 90, 7263.2); err != nil {
		t.Fatal(err)
	}
	if n, _ := p.c.Count(Query{}); n != 1 {
		t.Fatalf("upsert duplicated the record")
	}
	if prog, _, _ = p.GetFileProgress("/v/a.mkv"); prog != 90 {
		t.Fatalf("upsert progress = %v", prog)
	}

	// removeFileProgress
	if err := p.RemoveFileProgress("/v/a.mkv"); err != nil {
		t.Fatal(err)
	}
	if prog, _, _ = p.GetFileProgress("/v/a.mkv"); prog != 0 {
		t.Fatalf("after remove: %v", prog)
	}
}

func TestProgressRecentlyWatched(t *testing.T) {
	p := NewProgress(testDB(t).Collection("progress"))
	for i := 0; i < 8; i++ {
		path := "/v/f" + string(rune('a'+i)) + ".mkv"
		doc := Doc{
			"path":        path,
			"progress":    float64(i),
			"duration":    float64(100 + i),
			"lastWatched": time.Now().UnixMilli() - int64(8-i)*1000,
		}
		if _, err := p.c.Insert(doc); err != nil {
			t.Fatal(err)
		}
	}
	// module 50: find({}).sort({lastWatched: -1}).limit(5)
	recent, err := p.GetRecentlyWatched(5)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 5 {
		t.Fatalf("recently watched count = %d, want 5", len(recent))
	}
	want := []string{"/v/fh.mkv", "/v/fg.mkv", "/v/ff.mkv", "/v/fe.mkv", "/v/fd.mkv"}
	for i, r := range recent {
		if r.Path != want[i] {
			t.Fatalf("recent[%d] = %s, want %s", i, r.Path, want[i])
		}
		if r.LastWatched != recent[i].LastWatched {
			t.Fatalf("missing lastWatched")
		}
	}
	// _id is stripped from the records (module 50 maps to plain objects)
	for _, r := range recent {
		if r.Path == "" || r.Duration == 0 || r.Progress == 0 {
			t.Fatalf("bad record: %+v", r)
		}
	}
	// A larger limit returns the fuller shared history (all 8 here) so a client
	// can build a cross-device progress map, not just the top 5.
	if all, err := p.GetRecentlyWatched(50); err != nil || len(all) != 8 {
		t.Fatalf("GetRecentlyWatched(50) = %d (err %v), want 8", len(all), err)
	}
	// limit <= 0 preserves the original 5-item cap.
	if def, err := p.GetRecentlyWatched(0); err != nil || len(def) != 5 {
		t.Fatalf("GetRecentlyWatched(0) = %d (err %v), want 5", len(def), err)
	}
}

func deepEqualMap(a, b interface{}) bool {
	aj, err1 := json.Marshal(a)
	bj, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	return string(aj) == string(bj)
}

// The WebRTC settings keys (issue #49) round-trip like any other setting.
func TestSettingsWebRTCRoundTrip(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))

	// Defaults are nil (unset until first RTC boot).
	if v, err := s.Get(KeyWebRTCNsec); err != nil || v != nil {
		t.Fatalf("nsec default = %v, %v", v, err)
	}
	if v, err := s.Get(KeyWebRTCAuthorized); err != nil || v != nil {
		t.Fatalf("authorized default = %v, %v", v, err)
	}

	// Persist the identity secret + allow-list JSON.
	if err := s.Set(KeyWebRTCNsec, "0123456789abcdef"); err != nil {
		t.Fatalf("set nsec: %v", err)
	}
	if err := s.Set(KeyWebRTCAuthorized, `[{"npub":"npub1test","addedAt":1}]`); err != nil {
		t.Fatalf("set authorized: %v", err)
	}
	if v, _ := s.Get(KeyWebRTCNsec); v != "0123456789abcdef" {
		t.Fatalf("nsec roundtrip = %v", v)
	}
	if v, _ := s.Get(KeyWebRTCAuthorized); v != `[{"npub":"npub1test","addedAt":1}]` {
		t.Fatalf("authorized roundtrip = %v", v)
	}
}
