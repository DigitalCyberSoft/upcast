package library

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSystemFolders(t *testing.T) {
	for _, c := range []struct {
		list      []string
		home, dir string
		want      bool
	}{
		{excludedLinux, "/home/me", "/usr", true},
		{excludedLinux, "/home/me", "/library", false}, // not /lib
		{excludedLinux, "/home/me", "/srv", true},
		{excludedLinux, "/home/me", "/srv/media/Films", false}, // in a root that somebody added
		{excludedLinux, "/home/me", "/run/media/me/DISK", false},
		{excludedLinux, "/var/home/me", "/var/home/me/Videos", false},
		{excludedDarwin, "/Users/me", "/Users/me/Library", true},
		{excludedDarwin, "/Users/me", "/Users/me/Movies", false},
		{excludedDarwin, "/Users/me", "/Users/me/Movies/Library", false},
		{excludedDarwin, "/Users/me", "/Library", true},
		{excludedDarwin, "", "/Library", true},
		{excludedWindows, "/users/me", "/program files (x86)", true},
		{excludedWindows, "/users/me", "/$recycle.bin", true},
		{excludedWindows, "/users/me", "/users/me/local settings", true},
		{excludedWindows, "/users/me", "/users/me/videos", false},
		{excludedWindows, "/users/me", "/windows films", false},
	} {
		if got := systemFolder(c.list, c.home, c.dir); got != c.want {
			t.Errorf("%s (home %s): %v, want %v", c.dir, c.home, got, c.want)
		}
	}
	for dir, want := range map[string]bool{"/mnt/disk/.Trash-1000": true, "/mnt/disk/lost+found": true, "/mnt/disk/node_modules": true, "/mnt/disk/Films": false} {
		if got := skipFolder(filepath.FromSlash(dir)); got != want {
			t.Errorf("%s: %v, want %v", dir, got, want)
		}
	}
}

func TestScans(t *testing.T) {
	for name, want := range map[string]bool{
		"a.mkv": true, "A.MKV": true, "a.m2ts": true, "a.srt": true, "a.mp3": true, ".a.mkv": false, "a.txt": false, "a": false,
		"a.mkv.part": true, "a.mkv.crdownload": true, "a.mkv.!qB": true, "a.mkv.!ut": true, "a.mkv.bc!": true,
	} {
		if got := scans(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

func TestPriorityOf(t *testing.T) {
	root := t.TempDir()
	for _, c := range []struct {
		name string
		age  time.Duration
		file string
		want Priority // "" for not recorded
	}{
		{"Some Show", time.Hour, "a.mkv", PriorityVeryLikely},
		{"Some Show", 10 * day, "a.mkv", PriorityLikely},
		{"Some Show", 100 * day, "a.mkv", PriorityProbable},
		{"Some Show", 1000 * day, "a.mkv", PriorityUnlikely},
		{"Some Show", 10 * day, "Season 1/", PriorityLikely},
		{"Some Show", time.Hour, "", ""},
		{"Some Show", time.Hour, "a.txt", ""},
		{"My Downloads", 1000 * day, "a.mkv", PriorityVeryLikely},
		{"TV Shows", 1000 * day, "", PriorityVeryLikely},
		{"Some.Show.S01E01.HDTV.x264", 1000 * day, "a.mkv", PriorityUnlikely},
	} {
		dir := filepath.Join(root, c.age.String()+c.file, c.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-c.age)
		if path := filepath.Join(dir, c.file); c.file == "Season 1/" {
			os.Mkdir(path, 0o755)
			os.Chtimes(path, at, at)
		} else if c.file != "" {
			os.WriteFile(path, nil, 0o644)
			os.Chtimes(path, at, at)
		}
		os.Chtimes(dir, at, at)
		if got, ok := priorityOf(dir); got != c.want || ok != (c.want != "") {
			t.Errorf("%s with %q, %v old: %q %v, want %q", c.name, c.file, c.age, got, ok, c.want)
		}
	}
	if _, ok := priorityOf(filepath.Join(root, "missing")); ok {
		t.Error("a missing folder is recorded")
	}
}

func TestNextScan(t *testing.T) {
	now := time.Now()
	ago := func(very, likely, probable, unlikely time.Duration) map[Priority]int64 {
		at := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
		return map[Priority]int64{PriorityVeryLikely: at(very), PriorityLikely: at(likely), PriorityProbable: at(probable), PriorityUnlikely: at(unlikely)}
	}
	for _, c := range []struct {
		name string
		last map[Priority]int64
		want Priority
		wait time.Duration
	}{
		{"never scanned", map[Priority]int64{}, PriorityUnlikely, 0},
		{"just now", ago(0, 0, 0, 0), PriorityVeryLikely, 5 * time.Minute},
		{"an hour ago", ago(time.Minute, time.Hour, time.Hour, time.Hour), PriorityLikely, 4 * time.Minute},
		{"off for two days", ago(2*day, 2*day, 2*day, 3*day), PriorityProbable, 0},
		{"the clock was a year ahead", ago(-365*day, -365*day, -365*day, -365*day), PriorityVeryLikely, 5 * time.Minute},
	} {
		if prio, wait := nextScan(c.last, now); prio != c.want || wait.Round(time.Second) != c.wait {
			t.Errorf("%s: %s in %v, want %s in %v", c.name, prio, wait, c.want, c.wait)
		}
	}
}
