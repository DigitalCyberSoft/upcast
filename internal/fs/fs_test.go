package fs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestReadDirEntryShape(t *testing.T) {
	dir := t.TempDir()
	// Files covering every classification branch.
	writeFile(t, filepath.Join(dir, "movie.mkv"), "hello")
	writeFile(t, filepath.Join(dir, "song.mp3"), "x")
	writeFile(t, filepath.Join(dir, "notes.txt"), "y")
	writeFile(t, filepath.Join(dir, "empty.mp4"), "") // 0 bytes -> size -1
	writeFile(t, filepath.Join(dir, ".hidden"), "z")
	writeFile(t, filepath.Join(dir, "dir.with.dot"), "w")
	if err := os.Mkdir(filepath.Join(dir, "Movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Best-effort: creating a symlink needs privilege on Windows.
	symlinkMade := os.Symlink(filepath.Join(dir, "movie.mkv"), filepath.Join(dir, "link.mkv")) == nil

	path, entries, sep, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Clean(dir) {
		t.Errorf("path = %q, want %q", path, dir)
	}
	if sep != string(os.PathSeparator) {
		t.Errorf("sep = %q", sep)
	}
	byName := map[string]Entry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	// Directories first + trailing separator in name.
	if entries[0].Name != "Movies"+string(os.PathSeparator) || !entries[0].IsDirectory || entries[0].Type != EntryTypeDirectory {
		t.Fatalf("first entry = %+v (want directory)", entries[0])
	}
	if got := byName["movie.mkv"]; got.Type != EntryTypeVideo || got.Ext != "mkv" {
		t.Errorf("mkv entry = %+v", got)
	}
	if got := byName["song.mp3"]; got.Type != EntryTypeAudio || got.Ext != "mp3" {
		t.Errorf("mp3 entry = %+v", got)
	}
	if got := byName["notes.txt"]; got.Type != EntryTypeOther || got.Ext != "txt" {
		t.Errorf("txt entry = %+v", got)
	}
	// 0-byte file -> size -1 (the original's `size || -1`).
	if got := byName["empty.mp4"]; got.Size != -1 {
		t.Errorf("empty.mp4 size = %d, want -1", got.Size)
	}
	// Hidden files.
	if got := byName[".hidden"]; !got.IsHidden {
		t.Errorf(".hidden not marked hidden: %+v", got)
	}
	// Symlink (best-effort: skipped if the OS denied symlink creation).
	if symlinkMade {
		if got := byName["link.mkv"]; !got.IsSymbolicLink {
			t.Errorf("link.mkv not marked symbolic link: %+v", got)
		}
	}
	// File with a dot mid-name: the extension is the last dotted segment.
	if got := byName["dir.with.dot"]; got.Ext != "dot" {
		t.Errorf("dir.with.dot ext = %q", got.Ext)
	}
	// Timestamps are epoch milliseconds.
	if got := byName["notes.txt"]; got.Modified == 0 || got.Created == 0 {
		t.Errorf("timestamps missing: %+v", got)
	}
}

func TestReadDirMissing(t *testing.T) {
	_, entries, sep, err := ReadDir("/nonexistent-dir-xyz")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(entries) != 0 {
		t.Errorf("entries = %d", len(entries))
	}
	if sep != string(os.PathSeparator) {
		t.Errorf("sep = %q", sep)
	}
}

func TestReadDirHomeFallback(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home")
	}
	for _, p := range []string{"", "."} {
		path, _, _, err := ReadDir(p)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", p, err)
		}
		if path != home {
			t.Errorf("ReadDir(%q) path = %q, want %q", p, path, home)
		}
	}
}

func TestEntryJSONKeys(t *testing.T) {
	// The ack payload must carry the reference's `modified` key (T1-verified).
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.mkv"), "x")
	_, entries, _, err := ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"name", "isDirectory", "isSymbolicLink", "isHidden", "size", "created", "modified", "ext", "type"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing JSON key %q in %s", key, data)
		}
	}
	if _, ok := m["modifed"]; ok {
		t.Errorf("old misspelled key still present in %s", data)
	}
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
