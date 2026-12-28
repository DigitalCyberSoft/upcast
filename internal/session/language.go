package session

import (
	"os"
	"strings"

	"github.com/DigitalCyberSoft/upcast/internal/media"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

// defaultPreferredLanguage derives the fallback preferred audio/subtitle
// language from the server machine's locale, so that when the
// PREFERRED_AUDIO_LANGUAGE / PREFERRED_SUBTITLE_LANGUAGE settings are unset the
// track selectors still auto-pick English (or the OS language) instead of
// leaving auto-selection off (an empty preferred language disables the audio
// auto-pick outright, and stops the subtitle pick from preferring a language).
//
// It reads the POSIX locale environment in precedence order - $LC_ALL, then
// $LC_MESSAGES, then $LANG - extracts the ISO 639-1 language part
// ("en_US.UTF-8" -> "en", "fr_FR.UTF-8" -> "fr"), and validates it against the
// Languages table the selectors use. English ("en") is returned when the
// locale is unset, "C"/"POSIX", or not a language the table knows.
//
// The returned value is the 2-letter code: it is a valid key in
// media.Languages (the audio selector, selectPreferredAudioTrack, normalises
// both the preferred code and each track's code through that table), the
// subtitles TracksManager.SelectFirst normalises the same way, and it is the
// form the OpenSubtitles fetch already expects. So the one code matches every
// server-side consumer, whether a track reports a 2-letter ("en") or 3-letter
// ("eng") language.
func defaultPreferredLanguage() string {
	for _, env := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if code := localeLanguageCode(os.Getenv(env)); code != "" {
			return code
		}
	}
	return "en"
}

// localeLanguageCode extracts a validated 2-letter language code from a POSIX
// locale string, or "" when the locale carries no usable language (empty,
// "C"/"POSIX", or a code the Languages table does not know).
func localeLanguageCode(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return ""
	}
	// Drop the codeset and modifier: "fr_FR.UTF-8@euro" -> "fr_FR".
	if i := strings.IndexAny(locale, ".@"); i >= 0 {
		locale = locale[:i]
	}
	// Drop the territory: "fr_FR" (or "fr-FR") -> "fr".
	if i := strings.IndexAny(locale, "_-"); i >= 0 {
		locale = locale[:i]
	}
	locale = strings.ToLower(strings.TrimSpace(locale))
	if locale == "" || locale == "c" || locale == "posix" {
		return ""
	}
	if _, ok := media.Languages[locale]; !ok {
		return ""
	}
	return locale
}

// preferredAudioLanguage is the PREFERRED_AUDIO_LANGUAGE setting, else
// defaultPreferredLanguage.
func preferredAudioLanguage(settings *store.Settings) string {
	if v, err := settings.Get(store.KeyPreferredAudioLanguage); err == nil {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return defaultPreferredLanguage()
}

// PreferredAudioLanguage is the audio language local playback goes by when a client
// names none: the same one casting uses.
func (m *Manager) PreferredAudioLanguage() string { return preferredAudioLanguage(m.st.Settings()) }
