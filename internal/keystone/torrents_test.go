package keystone

// Torrents-route tests (issue #42): the endpoints, the interim
// localhost-only gate on the mutating routes, and the additive /status
// surface. The controller is a recording fake - no engine involved.

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// stubTorrents records controller calls and returns canned docs.
type stubTorrents struct {
	mu        sync.Mutex
	addedMag  []string
	addedFile []string
	removed   []string
	deleted   []string
	served    []string
	docs      []TorrentDoc
}

func (s *stubTorrents) AddMagnet(magnet string) (TorrentDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addedMag = append(s.addedMag, magnet)
	return TorrentDoc{ID: "m1", Name: "magnet-movie", State: "queued"}, nil
}

func (s *stubTorrents) AddTorrentFile(fileName string, data []byte) (TorrentDoc, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addedFile = append(s.addedFile, fileName)
	return TorrentDoc{ID: "t1", Name: "file-movie", State: "downloading", Progress: 42.5, Streamable: false}, nil
}

func (s *stubTorrents) List() []TorrentDoc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.docs
}

func (s *stubTorrents) Remove(id string, deleteData bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, id)
	if deleteData {
		s.deleted = append(s.deleted, id)
	}
	return nil
}

func (s *stubTorrents) ServeMedia(w http.ResponseWriter, r *http.Request, id string) {
	s.mu.Lock()
	s.served = append(s.served, id)
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// newTorrentsHarness builds a server with the fake controller wired.
func newTorrentsHarness(t *testing.T, st *stubTorrents) *harness {
	t.Helper()
	h := &harness{
		settings: newStubSettings(),
		devices:  newStubDeviceStore(),
		library:  &stubLibrary{},
		reg:      &stubReg{},
	}
	h.ks = NewWithOptions(h.settings, h.devices, h.library, h.reg, Options{AutoPair: false})
	h.ks.Torrents = st
	h.srv = httptest.NewServer(h.ks.Handler())
	t.Cleanup(func() {
		h.srv.Close()
		h.ks.Close()
	})
	return h
}

// serveRemote runs a request against the handler directly with a
// chosen RemoteAddr (the httptest server always reports 127.0.0.1, so the
// gate's non-loopback branch needs a hand-built request).
func serveRemote(t *testing.T, ks *KeystoneServer, method, target string, body []byte, addr string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.RemoteAddr = addr
	rec := httptest.NewRecorder()
	ks.Handler().ServeHTTP(rec, r)
	return rec
}

func TestTorrentsRoutesNotMountedWithoutController(t *testing.T) {
	h := newHarness(t, nil) // no Torrents wired
	for _, p := range []string{"/torrents", "/torrents/add", "/torrents/remove", "/torrents/media"} {
		if rec := serveRemote(t, h.ks, http.MethodGet, p, nil, "127.0.0.1:1"); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s without controller: status = %d, want 404", p, rec.Code)
		}
	}
}

func TestTorrentsAddMagnetFromLoopback(t *testing.T) {
	st := &stubTorrents{}
	h := newTorrentsHarness(t, st)

	rec := serveRemote(t, h.ks, http.MethodPost, "/torrents/add?magnet=magnet:%3Fxt%3Durn%3Abtih%3Aabc", nil, "127.0.0.1:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("add magnet: status = %d, want 200", rec.Code)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["success"] != true {
		t.Fatalf("add magnet: success = %v, want true (body %s)", out["success"], rec.Body.String())
	}
	if len(st.addedMag) != 1 || st.addedMag[0] != "magnet:?xt=urn:btih:abc" {
		t.Fatalf("controller.AddMagnet calls = %v, want [magnet:?xt=urn:btih:abc]", st.addedMag)
	}
}

func TestTorrentsAddRefusedFromRemote(t *testing.T) {
	st := &stubTorrents{}
	h := newTorrentsHarness(t, st)

	// A remote LAN client with no manage key is refused by the outer TierManage
	// gate (issue #101) BEFORE the handler runs: 401 with a success:false JSON
	// body, and the torrent controller is never reached. (The handler also
	// self-checks loopback as defense in depth, but the tier gate short-circuits
	// first, so the older 200 + "localhost-only" body no longer applies.)
	rec := serveRemote(t, h.ks, http.MethodPost, "/torrents/add?magnet=magnet:%3Fxt%3Durn%3Abtih%3Aabc", nil, "192.168.1.5:5555")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("remote add: status = %d, want 401 (refused by the TierManage gate)", rec.Code)
	}
	var out map[string]interface{}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out["success"] != false {
		t.Fatalf("remote add: success = %v, want false", out["success"])
	}
	if reason, _ := out["reason"].(string); reason == "" {
		t.Fatalf("remote add: reason is empty, want a refusal reason")
	}
	if len(st.addedMag) != 0 {
		t.Fatalf("remote add reached the controller (%d calls), want 0", len(st.addedMag))
	}
}

func TestTorrentsAddTorrentFileMultipart(t *testing.T) {
	st := &stubTorrents{}
	h := newTorrentsHarness(t, st)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "movie.torrent")
	if err != nil {
		t.Fatal(err)
	}
	fw.Write([]byte("d4:infod4:name6:moviee4:piec0:e"))
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/torrents/add", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	h.ks.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("file add: status = %d, want 200", rec.Code)
	}
	if len(st.addedFile) != 1 || st.addedFile[0] != "movie.torrent" {
		t.Fatalf("controller.AddTorrentFile calls = %v, want [movie.torrent]", st.addedFile)
	}
}

func TestTorrentsAddMissingParams(t *testing.T) {
	h := newTorrentsHarness(t, &stubTorrents{})
	rec := serveRemote(t, h.ks, http.MethodPost, "/torrents/add", nil, "127.0.0.1:1")
	var out map[string]interface{}
	json.NewDecoder(rec.Body).Decode(&out)
	if out["success"] != false {
		t.Fatalf("missing params: success = %v, want false", out["success"])
	}
}

func TestTorrentsList(t *testing.T) {
	st := &stubTorrents{docs: []TorrentDoc{
		{ID: "t1", Name: "movie", State: "ready", Progress: 60, RateBps: 200000, ETASeconds: 0, Streamable: true},
		{ID: "t2", Name: "series", State: "downloading", Progress: 12.5, RateBps: 50000, ETASeconds: 1800, Streamable: false},
	}}
	h := newTorrentsHarness(t, st)

	rec := serveRemote(t, h.ks, http.MethodGet, "/torrents", nil, "192.168.1.5:5555") // read-only: not gated
	if rec.Code != http.StatusOK {
		t.Fatalf("list: status = %d, want 200", rec.Code)
	}
	var out struct {
		Success  bool         `json:"success"`
		Torrents []TorrentDoc `json:"torrents"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !out.Success || len(out.Torrents) != 2 {
		t.Fatalf("list: %+v, want 2 items", out)
	}
	first := out.Torrents[0]
	if first.ID != "t1" || !first.Streamable || first.Progress != 60 {
		t.Fatalf("list item 0 = %+v, want the ready doc", first)
	}
}

func TestTorrentsRemoveLoopbackAndRemote(t *testing.T) {
	st := &stubTorrents{}
	h := newTorrentsHarness(t, st)

	rec := serveRemote(t, h.ks, http.MethodPost, "/torrents/remove?id=t1&deleteData=1", nil, "127.0.0.1:1")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: status = %d, want 200", rec.Code)
	}
	if len(st.removed) != 1 || st.removed[0] != "t1" || len(st.deleted) != 1 {
		t.Fatalf("controller.Remove calls = removed %v deleted %v, want t1 with deleteData", st.removed, st.deleted)
	}

	rec = serveRemote(t, h.ks, http.MethodPost, "/torrents/remove?id=t2", nil, "10.0.0.9:5555")
	var out map[string]interface{}
	json.NewDecoder(rec.Body).Decode(&out)
	if out["success"] != false {
		t.Fatalf("remote remove: success = %v, want false", out["success"])
	}
	if len(st.removed) != 1 {
		t.Fatalf("remote remove reached the controller (%d calls), want 1", len(st.removed))
	}
}

func TestTorrentsMediaRoutesToController(t *testing.T) {
	st := &stubTorrents{}
	h := newTorrentsHarness(t, st)

	// Not loopback-gated: the cast device pulls media over the LAN.
	rec := serveRemote(t, h.ks, http.MethodGet, "/torrents/media?id=t1", nil, "192.168.1.5:5555")
	if rec.Code != http.StatusOK {
		t.Fatalf("media: status = %d, want 200", rec.Code)
	}
	if len(st.served) != 1 || st.served[0] != "t1" {
		t.Fatalf("controller.ServeMedia calls = %v, want [t1]", st.served)
	}
}

func TestStatusCarriesTorrentsWhenControllerPresent(t *testing.T) {
	st := &stubTorrents{docs: []TorrentDoc{
		{ID: "t1", Name: "movie", State: "downloading", Progress: 30, Streamable: false},
	}}
	h := newTorrentsHarness(t, st)

	out := h.get(t, "/status?keystoneId=dev-1&keystoneVersion=2")
	torrents, ok := out["torrents"].([]interface{})
	if !ok || len(torrents) != 1 {
		t.Fatalf("/status torrents = %v, want one item", out["torrents"])
	}
	first := torrents[0].(map[string]interface{})
	if first["id"] != "t1" || first["state"] != "downloading" || first["streamable"] != false {
		t.Fatalf("/status torrent item = %v, want the downloading doc", first)
	}
}

func TestStatusOmitsTorrentsWithoutController(t *testing.T) {
	h := newHarness(t, nil) // no controller
	out := h.get(t, "/status")
	if _, ok := out["torrents"]; ok {
		t.Fatalf("/status without controller carries a torrents key: %v", out["torrents"])
	}
}
