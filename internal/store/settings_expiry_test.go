package store

import "testing"

func TestSetAfterSetExpires(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))
	if err := s.SetExpires(KeyOpenSubtitlesToken, "for now", -1000); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(KeyOpenSubtitlesToken, "for good"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get(KeyOpenSubtitlesToken); err != nil || v != "for good" {
		t.Fatalf("%v %v, want the value that was set for good", v, err)
	}
}

func TestExpiredSettingIsTheDefault(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))
	if err := s.SetExpires(KeyPlaylistRepeatMode, "one", -1000); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the first Get removes it
		if v, err := s.Get(KeyPlaylistRepeatMode); err != nil || v != "off" {
			t.Fatalf("%v %v, want off", v, err)
		}
	}
}

func TestBrokenSettingIsAnError(t *testing.T) {
	s := NewSettings(testDB(t).Collection("settings"))
	if _, err := s.c.Insert(Doc{"key": KeyOpenSubtitlesToken, "value": "{"}); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get(KeyOpenSubtitlesToken); err == nil {
		t.Fatalf("got %v and no error", v)
	}
}
