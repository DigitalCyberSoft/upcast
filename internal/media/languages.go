package media

import "github.com/DigitalCyberSoft/upcast/internal/iso639"

// Languages names the language of every ISO 639 code. Codes of one language have one name, so two
// tracks are in the same language when their names are equal.
var Languages = iso639.Names()
