package main

import (
	"testing"

	"gioui.org/layout"
)

// The App constructor must pin every vertical list to layout.Vertical: a bare
// layout.List defaults to a horizontal axis, which lays rows side-by-side with
// unbounded width (the Bug A fix — see issue #9). recentList is the exception:
// it is the continue-watching strip, deliberately horizontal.
func TestNewAppListAxes(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // don't read/write the real ~/.upcast prefs
	a := newApp("http://127.0.0.1:0")

	for _, tc := range []struct {
		name string
		list layout.List
	}{
		{"dirList", a.dirList},   // settings → watched folders
		{"fileList", a.fileList}, // file browser entry list
		{"devList", a.devList},   // device picker rows
		{"plList", a.plList},     // playlist queue rows
	} {
		if tc.list.Axis != layout.Vertical {
			t.Errorf("%s.Axis = %v, want layout.Vertical", tc.name, tc.list.Axis)
		}
	}

	// Continue-watching strip: must stay horizontal.
	if a.recentList.Axis != layout.Horizontal {
		t.Errorf("recentList.Axis = %v, want layout.Horizontal (continue-watching strip)", a.recentList.Axis)
	}
}
