package keystone

// torrents.go implements the /torrents endpoints (issue #42, epic milestone
// 1): add a magnet URI or upload a .torrent, list the managed items with
// their per-item state, remove an item, and serve media through the
// piece-blocking, capped Range reader. The controller is wired by the
// integration layer (internal/session) only when the build-tagged engine is
// enabled; nil unmounts every route.
//
// Security tiers (#41) are NOT implemented yet, so the mutating routes carry
// an explicit localhost-only check (requireLoopback) instead of inheriting
// the permissive keystone default - this endpoint surface is the forcing
// function for the future tier middleware. The media route stays open: the
// cast device pulls it over the LAN, like the /<basename> library files.

import (
	"io"
	"net"
	"net/http"
	"strconv"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// TorrentsList serves GET /torrents: the managed items with their per-item
// state (the same additive array /status carries).
func (ks *KeystoneServer) TorrentsList(w http.ResponseWriter, r *http.Request) {
	if ks.Torrents == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, map[string]interface{}{
		"success":  true,
		"torrents": ks.Torrents.List(),
	})
}

// TorrentsAdd serves POST /torrents/add: a "magnet" query/form value, or a
// multipart "file" upload of a .torrent (bencoded metainfo). Mutating and
// content-fetching, so the interim localhost-only gate applies (the #41
// tier seam; see requireLoopback).
func (ks *KeystoneServer) TorrentsAdd(w http.ResponseWriter, r *http.Request) {
	if ks.Torrents == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, basicResponse{Success: false, Reason: "POST required"})
		return
	}
	if !requireLoopback(w, r) {
		return
	}
	if err := r.ParseMultipartForm(16 << 20); err != nil && err != http.ErrNotMultipart {
		writeJSON(w, basicResponse{Success: false, Reason: "bad form: " + err.Error()})
		return
	}

	var (
		doc  TorrentDoc
		err  error
		kind string
	)
	switch {
	case r.FormValue("magnet") != "":
		kind = "magnet"
		doc, err = ks.Torrents.AddMagnet(r.FormValue("magnet"))
	case hasFile(r):
		file, header, ferr := r.FormFile("file")
		if ferr != nil {
			writeJSON(w, basicResponse{Success: false, Reason: "file: " + ferr.Error()})
			return
		}
		defer file.Close()
		data, rerr := io.ReadAll(io.LimitReader(file, maxTorrentUploadBytes+1))
		if rerr != nil {
			writeJSON(w, basicResponse{Success: false, Reason: "read file: " + rerr.Error()})
			return
		}
		if len(data) > maxTorrentUploadBytes {
			writeJSON(w, basicResponse{Success: false, Reason: "file too large (max " + strconv.Itoa(maxTorrentUploadBytes) + " bytes)"})
			return
		}
		kind = "torrent"
		doc, err = ks.Torrents.AddTorrentFile(header.Filename, data)
	default:
		writeJSON(w, basicResponse{Success: false, Reason: "provide a magnet URI (magnet=...) or a .torrent file (file=...)"})
		return
	}
	if err != nil {
		log.Infof(ns, "/torrents/add (%s): %v", kind, err)
		writeJSON(w, basicResponse{Success: false, Reason: err.Error()})
		return
	}
	log.Infof(ns, "/torrents/add (%s): %s (%s)", kind, doc.Name, doc.State)
	writeJSON(w, map[string]interface{}{"success": true, "torrent": doc})
}

// TorrentsRemove serves POST /torrents/remove?id=<id>[&deleteData=1].
// Mutating, so the interim localhost-only gate applies.
func (ks *KeystoneServer) TorrentsRemove(w http.ResponseWriter, r *http.Request) {
	if ks.Torrents == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, basicResponse{Success: false, Reason: "POST required"})
		return
	}
	if !requireLoopback(w, r) {
		return
	}
	id := r.FormValue("id")
	if id == "" {
		writeJSON(w, basicResponse{Success: false, Reason: "id required"})
		return
	}
	deleteData := r.FormValue("deleteData") == "1" || r.FormValue("deleteData") == "true"
	if err := ks.Torrents.Remove(id, deleteData); err != nil {
		writeJSON(w, basicResponse{Success: false, Reason: err.Error()})
		return
	}
	writeJSON(w, basicResponse{Success: true})
}

// TorrentsMedia serves GET /torrents/media?id=<id> through the controller's
// piece-blocking Range reader. Read-only data plane (the TV pulls over the
// LAN), so it is NOT loopback-gated.
func (ks *KeystoneServer) TorrentsMedia(w http.ResponseWriter, r *http.Request) {
	if ks.Torrents == nil {
		http.NotFound(w, r)
		return
	}
	ks.Torrents.ServeMedia(w, r, r.URL.Query().Get("id"))
}

// maxTorrentUploadBytes caps .torrent uploads at the HTTP layer (the engine
// enforces its own limit too).
const maxTorrentUploadBytes = 8 << 20

// hasFile reports whether the request carries a multipart file part (a
// plain form POST with no file yields ErrMissingFile).
func hasFile(r *http.Request) bool {
	f, _, err := r.FormFile("file")
	if err != nil {
		return false
	}
	f.Close()
	return true
}

// requireLoopback enforces the interim localhost-only tier on the mutating
// /torrents routes. Issue #41's endpoint tiers are not implemented yet; the
// engine fetches arbitrary content and consumes disk/bandwidth, so these
// routes must never inherit the permissive keystone default (only the "/"
// redirect at internal/server/app.go covers "/", not the API routes). This
// explicit remote-address check is the forcing function the #41 middleware
// will replace.
func requireLoopback(w http.ResponseWriter, r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if host == "127.0.0.1" || host == "::1" || host == "localhost" {
		return true
	}
	writeJSON(w, basicResponse{
		Success: false,
		Reason:  "localhost-only: the /torrents management routes are loopback-gated until the #41 endpoint tiers land",
	})
	return false
}
