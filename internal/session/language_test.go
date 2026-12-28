package session

import (
	"testing"

	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// TestLocaleLanguageCode covers the POSIX-locale parsing: codeset/modifier and
// territory are stripped, the result is validated against the Languages table,
// and C/POSIX/empty/unknown yield "" (so defaultPreferredLanguage can fall
// through to English).
func TestLocaleLanguageCode(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"en_US.UTF-8", "en"},
		{"fr_FR.UTF-8", "fr"},
		{"de_DE", "de"},
		{"pt_BR.UTF-8", "pt"},
		{"fr-FR", "fr"},            // hyphen territory separator
		{"fr_FR.UTF-8@euro", "fr"}, // modifier
		{"EN_us.utf-8", "en"},      // case-insensitive
		{"en", "en"},               // bare language
		{"  fr_FR.UTF-8  ", "fr"},  // surrounding whitespace
		{"C", ""},                  // POSIX C locale
		{"POSIX", ""},              // POSIX locale
		{"", ""},                   // unset
		{"xx_XX.UTF-8", ""},        // unknown language
	}
	for _, c := range cases {
		if got := localeLanguageCode(c.in); got != c.want {
			t.Errorf("localeLanguageCode(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestDefaultPreferredLanguage covers env precedence (LC_ALL > LC_MESSAGES >
// LANG) and the English fallback for unset / C / POSIX / unknown locales.
func TestDefaultPreferredLanguage(t *testing.T) {
	cases := []struct {
		name                    string
		lcAll, lcMessages, lang string
		want                    string
	}{
		{"lang english", "", "", "en_US.UTF-8", "en"},
		{"lang french", "", "", "fr_FR.UTF-8", "fr"},
		{"all unset falls back to english", "", "", "", "en"},
		{"C locale falls back to english", "", "", "C", "en"},
		{"POSIX locale falls back to english", "", "", "POSIX", "en"},
		{"unknown language falls back to english", "", "", "xx_XX.UTF-8", "en"},
		{"LC_ALL wins over LANG", "de_DE.UTF-8", "", "fr_FR.UTF-8", "de"},
		{"LC_MESSAGES wins over LANG", "", "es_ES.UTF-8", "fr_FR.UTF-8", "es"},
		{"LC_ALL wins over LC_MESSAGES", "de_DE.UTF-8", "es_ES.UTF-8", "fr_FR.UTF-8", "de"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LC_ALL", c.lcAll)
			t.Setenv("LC_MESSAGES", c.lcMessages)
			t.Setenv("LANG", c.lang)
			if got := defaultPreferredLanguage(); got != c.want {
				t.Fatalf("defaultPreferredLanguage() = %q, want %q", got, c.want)
			}
		})
	}
}

// TestPreferredLanguageDefaultsReachSession proves that with the
// PREFERRED_*_LANGUAGE settings unset, the locale-derived default lands on the
// fields the selectors read (loader.PreferredSubtitleLanguage feeds SelectFirst;
// pc.PreferredAudioLanguage feeds selectPreferredAudioTrack) instead of the
// empty string that used to disable auto-selection. An explicit user setting
// still overrides the default.
func TestPreferredLanguageDefaultsReachSession(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANG", "fr_FR.UTF-8")

	mgr, st := newAutoSubManager(t, false)
	ds := mgr.headless

	if got := ds.loader.PreferredSubtitleLanguage; got != "fr" {
		t.Fatalf("PreferredSubtitleLanguage = %q, want the locale default fr", got)
	}
	if got := ds.pc.PreferredAudioLanguage; got != "fr" {
		t.Fatalf("PreferredAudioLanguage = %q, want the locale default fr", got)
	}

	// An explicit user choice wins over the locale fallback.
	if err := st.Settings().Set(store.KeyPreferredSubtitleLanguage, "es"); err != nil {
		t.Fatalf("set PREFERRED_SUBTITLE_LANGUAGE: %v", err)
	}
	if err := st.Settings().Set(store.KeyPreferredAudioLanguage, "es"); err != nil {
		t.Fatalf("set PREFERRED_AUDIO_LANGUAGE: %v", err)
	}
	ds.applySettingsPolicies()
	if got := ds.loader.PreferredSubtitleLanguage; got != "es" {
		t.Fatalf("explicit PreferredSubtitleLanguage = %q, want es", got)
	}
	if got := ds.pc.PreferredAudioLanguage; got != "es" {
		t.Fatalf("explicit PreferredAudioLanguage = %q, want es", got)
	}
}
