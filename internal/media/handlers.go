package media

import "net/http"

// What a client asks for under /<session>/, as functions.

// HandleMediaRequest is /media?id=...
func HandleMediaRequest(pc *PlaybackController, w http.ResponseWriter, r *http.Request) {
	pc.HandleMediaRequest(w, r)
}

// HandleScreenshotRequest is /screenshot?id=...
func HandleScreenshotRequest(pc *PlaybackController, w http.ResponseWriter, r *http.Request) {
	pc.HandleScreenshotRequest(w, r)
}

// HandleFontRequest is /font?name=...
func HandleFontRequest(pc *PlaybackController, w http.ResponseWriter, r *http.Request) {
	pc.HandleFontRequest(w, r)
}
