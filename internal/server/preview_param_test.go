package server

import (
	"net/http/httptest"
	"testing"
)

func TestParsePreviewParam(t *testing.T) {
	for q, want := range map[string]struct {
		from float64
		ok   bool
	}{
		"": {0, false}, "auto": {-1, true}, "0": {0, true}, "812": {812, true}, "12.5": {12.5, true},
		"-5": {0, false}, "NaN": {0, false}, "Inf": {0, false}, "x": {0, false},
	} {
		from, ok := parsePreviewParam(httptest.NewRequest("GET", "/a.mkv?maxh=240&preview="+q, nil))
		if from != want.from || ok != want.ok {
			t.Errorf("preview=%q: %v %v, want %v %v", q, from, ok, want.from, want.ok)
		}
	}
}
