package library

import (
	"regexp"
	"testing"
)

// TestExcludedDirPatternsCompile guards against a non-portable exclude pattern
// (e.g. a Windows path with an unescaped backslash) panicking regexp.MustCompile
// on the platform whose list it belongs to. The lists are declared for every
// platform, so compiling them all here - on any OS - catches the bug that CI
// otherwise only hits on the target runner (previously `^~\Local Settings`
// compiled to the invalid escape `\L`, a Windows-only scanner crash).
func TestExcludedDirPatternsCompile(t *testing.T) {
	for name, pats := range map[string][]string{
		"windows": excludedWindows,
		"linux":   excludedLinux,
		"darwin":  excludedDarwin,
	} {
		for _, p := range pats {
			if _, err := regexp.Compile(p); err != nil {
				t.Errorf("%s exclude pattern %q does not compile: %v", name, p, err)
			}
		}
	}
}
