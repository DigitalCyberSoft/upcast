package metadata

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// provider_test.go - the settings-driven provider selection (issue #37):
// the no-phone-home default must hold - METADATA_OFFLINE defaults to true,
// so no provider is ever constructed without an explicit opt-in.

func newSettingsDB(t *testing.T) *store.Settings {
	t.Helper()
	db, err := store.OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return store.NewSettings(db.Collection(store.CollSettings))
}

// TestProviderFromSettingsDefaultCinemeta - no settings written at all: the
// default is the keyless Cinemeta provider (refs #99, phone-home-by-default).
// This is the deliberate flip from the old no-phone-home default; it needs no
// API key, so it is never degraded to NullProvider.
func TestProviderFromSettingsDefaultCinemeta(t *testing.T) {
	s := newSettingsDB(t)
	p := ProviderFromSettings(s)
	if p.Name() != "cinemeta" {
		t.Fatalf("default provider = %q, want cinemeta", p.Name())
	}
	if _, ok := p.(*Cinemeta); !ok {
		t.Fatalf("default provider type = %T, want *Cinemeta", p)
	}
	if !p.Network() {
		t.Fatal("cinemeta must be a network provider")
	}
}

// TestProviderFromSettingsCinemetaNoKey - selecting cinemeta needs no key
// (unlike tmdb/tvdb which degrade to NullProvider without one).
func TestProviderFromSettingsCinemetaNoKey(t *testing.T) {
	s := newSettingsDB(t)
	if err := s.Set(store.KeyMetadataOffline, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyMetadataProvider, "cinemeta"); err != nil {
		t.Fatal(err)
	}
	// No TMDB/TVDB key set at all.
	if p := ProviderFromSettings(s); p.Name() != "cinemeta" {
		t.Fatalf("keyless cinemeta provider = %q, want cinemeta", p.Name())
	}
}

// TestProviderFromSettingsExplicitOffline - METADATA_OFFLINE=true wins even
// with keys and a provider name set.
func TestProviderFromSettingsExplicitOffline(t *testing.T) {
	s := newSettingsDB(t)
	if err := s.Set(store.KeyMetadataOffline, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyMetadataProvider, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyTMDBAPIKey, "secret"); err != nil {
		t.Fatal(err)
	}
	if p := ProviderFromSettings(s); p.Name() != "null" {
		t.Fatalf("offline provider = %T, want NullProvider", p)
	}
}

// TestProviderFromSettingsTMDB - offline=false + provider=tmdb + a key
// yields the TMDB client; a missing key degrades to NullProvider.
func TestProviderFromSettingsTMDB(t *testing.T) {
	s := newSettingsDB(t)
	if err := s.Set(store.KeyMetadataOffline, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyMetadataProvider, "tmdb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyTMDBAPIKey, "secret"); err != nil {
		t.Fatal(err)
	}
	if p := ProviderFromSettings(s); p.Name() != "tmdb" {
		t.Fatalf("provider = %q, want tmdb", p.Name())
	}

	if err := s.Set(store.KeyTMDBAPIKey, ""); err != nil {
		t.Fatal(err)
	}
	if p := ProviderFromSettings(s); p.Name() != "null" {
		t.Fatalf("key-less tmdb provider = %T, want NullProvider", p)
	}
}

// TestProviderFromSettingsTVDB - same opt-in flow for the TVDB client.
func TestProviderFromSettingsTVDB(t *testing.T) {
	s := newSettingsDB(t)
	if err := s.Set(store.KeyMetadataOffline, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyMetadataProvider, "tvdb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyTVDBAPIKey, "secret"); err != nil {
		t.Fatal(err)
	}
	if p := ProviderFromSettings(s); p.Name() != "tvdb" {
		t.Fatalf("provider = %q, want tvdb", p.Name())
	}
}

// TestProviderFromSettingsUnknownName - an unknown provider name degrades
// to NullProvider (offline baseline).
func TestProviderFromSettingsUnknownName(t *testing.T) {
	s := newSettingsDB(t)
	if err := s.Set(store.KeyMetadataOffline, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(store.KeyMetadataProvider, "netflix-fantasy"); err != nil {
		t.Fatal(err)
	}
	if p := ProviderFromSettings(s); p.Name() != "null" {
		t.Fatalf("unknown provider = %T, want NullProvider", p)
	}
}

// TestNullProviderNeverMatches - the offline provider returns ErrNoMatch
// everywhere (the resolver's guarantee that offline == clean parse).
func TestNullProviderNeverMatches(t *testing.T) {
	var p NullProvider
	if _, err := p.MatchMovie(MovieQuery{Title: "x"}); err != ErrNoMatch {
		t.Fatalf("MatchMovie err = %v", err)
	}
	if _, err := p.MatchEpisode(EpisodeQuery{Series: "x"}); err != ErrNoMatch {
		t.Fatalf("MatchEpisode err = %v", err)
	}
	if _, err := p.MovieHash("x"); err != ErrNoMatch {
		t.Fatalf("MovieHash err = %v", err)
	}
	if p.Network() {
		t.Fatal("NullProvider must never be a network provider")
	}
}
