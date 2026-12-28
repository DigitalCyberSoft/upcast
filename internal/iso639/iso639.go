// Package iso639 knows the languages a file can name: by the two or three letters of ISO 639 and
// by the spellings OpenSubtitles and release groups use.
package iso639

import (
	_ "embed"
	"strings"
)

// The Library of Congress keeps the ISO 639-2 list and publishes it in this form:
// bibliographic code | terminologic code | two-letter code | English name | French name.
//
//go:embed iso639-2.txt
var list string

// others are codes the standard does not have, or no longer has.
var others = map[string]string{
	"pb": brazil, "pob": brazil,
	"scc": "srp", "scr": "hrv", "mo": "rum", "mol": "rum", // withdrawn
	"me": "cnr", "mne": "cnr", "ma": "mni", "mni": "mni", "sy": "syr", "syr": "syr", "bh": "bih", "bih": "bih",
	"kr": "kor", "nb": "nor", "nob": "nor", "nn": "nor", "nno": "nor", // told apart by nobody who names files
}

// brazil stands for Brazilian Portuguese, which ISO 639 does not tell from Portuguese.
const brazil = "pt-BR"

// languages maps every code to one code per language, the bibliographic one.
var languages = func() map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(list, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) < 4 || f[2] == "" {
			continue // without two letters it is too rare, and too often a word: new, war, day
		}
		for _, code := range f[:3] {
			if code != "" {
				m[code] = f[0]
			}
		}
	}
	for code, lang := range others {
		m[code] = lang
	}
	return m
}()

// Language is the same for all codes of one language, and "" for a code that is none.
func Language(code string) string { return languages[strings.ToLower(code)] }

// Same reports whether two codes name one language: en and eng, fre and fra. A code unknown here
// matches only itself.
func Same(a, b string) bool {
	if la := Language(a); la != "" && la == Language(b) {
		return true
	}
	return a != "" && strings.EqualFold(a, b)
}

// subtitled are the languages OpenSubtitles has subtitles in.
var subtitled = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range strings.Fields("afr alb ara arm baq bel ben bos bre bul bur cat chi cnr cze dan dut eng epo est fin fre geo ger glg gre heb hin hrv hun ice ind ita jpn kaz khm kor lav lit ltz mac mal may mni mon nor oci per pol por rum rus sin slo slv spa srp swa swe syr tam tel tgl tha tur ukr urd vie") {
		m[c] = true
	}
	return m
}()

// OpenSubtitles is the code its search takes for a language, "all" for one it does not have.
func OpenSubtitles(code string) string {
	lang := Language(code)
	switch lang {
	case brazil:
		return "pob"
	case "gre":
		return "ell"
	case "srp":
		return "scc"
	case "cnr":
		return "mne"
	}
	if subtitled[lang] {
		return lang
	}
	return "all"
}

// Names maps every code of the list, the rare ones too, to one English name per language: what a
// video file says its tracks are in is always a code, never a word that looks like one.
func Names() map[string]string {
	name := map[string]string{brazil: "Portuguese (Brazil)", "cnr": "Montenegrin"}
	codes := map[string]string{}
	for _, line := range strings.Split(list, "\n") {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) < 4 {
			continue
		}
		name[f[0]], _, _ = strings.Cut(f[3], ";")
		for _, code := range f[:3] {
			if code != "" {
				codes[code] = f[0]
			}
		}
	}
	for code, lang := range others {
		codes[code] = lang
	}
	for code, lang := range codes {
		codes[code] = name[lang]
	}
	return codes
}
