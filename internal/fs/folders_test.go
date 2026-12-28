package fs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReadDirOrder(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Show Extras", "Show", "Show.2"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "A.webm"), "x")
	_, entries, sep, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
		if e.IsDirectory && e.Ext != "" {
			t.Errorf("%s has the extension %q", e.Name, e.Ext)
		}
	}
	if want := []string{"Show" + sep, "Show Extras" + sep, "Show.2" + sep, "A.webm"}; !slices.Equal(names, want) {
		t.Fatalf("%q, want %q", names, want)
	}
}
