package server

// clientcaps.go: the browser capability handshake (refs #47). The PWA builds
// a capability descriptor from MediaSource.isTypeSupported / video.canPlayType
// over a fixed codec matrix (h264/hevc/vp9/av1 + aac/ac3/eac3/opus/flac/...)
// plus navigator.connection (effectiveType/saveData) and screen size/DPR, and
// POSTs it to /client-caps together with the media basename. The server
// converts the matrix into a source.Profile and runs the SAME
// MediaSourceFactory the cast path uses, answering with the decision -
// replacing the local player's react-after-error flow with a pre-flight check.
//
// Endpoint tier: /client-caps sits beside serveLibraryFile and
// /local-subtitle - a session-independent surface under the app middleware,
// reachable by localhost/paired clients only, and it resolves `name` through
// ResolveFile (library-scoped, basename only - no arbitrary paths).

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/encoder"
	"github.com/DigitalCyberSoft/upcast/internal/media/source"
)

const capsNS = "upcast:server:clientcaps"
const clientLogNS = "upcast:server:clientlog"

// clientCapsRequest is the browser capability descriptor (the requirement
// comment's { resolution, dpr, netType, effectiveType, saveData, maxBitrate?,
// qualityPref } + the codec matrix).
type clientCapsRequest struct {
	Codecs struct {
		Video []string `json:"video"`
		Audio []string `json:"audio"`
	} `json:"codecs"`
	// Formats are container names the browser can demux (probe
	// format_name strings, e.g. "matroska,webm").
	Formats []string `json:"formats"`
	// MSE lists the video codecs the client's MediaSource plays from fragmented
	// MP4 (MediaSource.isTypeSupported): "h264", "hevc", "hevc10", "av1",
	// "av1_10". Codecs only says the device DECODES a codec; hls.js feeds the
	// stream through MSE, so an HEVC/AV1 source is stream-copied (fMP4) instead
	// of re-encoded only when it is listed here. Absent on older clients.
	MSE struct {
		Video []string `json:"video,omitempty"`
	} `json:"mse,omitempty"`
	Screen struct {
		Width  int `json:"width,omitempty"`
		Height int `json:"height,omitempty"`
		DPR    int `json:"dpr,omitempty"`
	} `json:"screen,omitempty"`
	Net struct {
		Type          string `json:"type,omitempty"`
		EffectiveType string `json:"effectiveType,omitempty"`
		SaveData      bool   `json:"saveData,omitempty"`
	} `json:"net,omitempty"`
	MaxBitrate int `json:"maxBitrate,omitempty"`
	// AudioLang is the language the viewer listens in ("en", or "orig" for the
	// file's own first track); "" leaves it to the server (App.wantsAudio).
	AudioLang   string `json:"audioLang,omitempty"`
	QualityPref string `json:"qualityPref,omitempty"`
}

// clientCapsResponse is the server's decision for one (media, browser)
// pair. transcodeNeeded is true when the factory wants a VIDEO or AUDIO
// re-encode (hls-av/hls-vo/hls-ao); a remux-only plan (hls-fo) means the
// codecs are decodable and the client should still try direct playback.
type clientCapsResponse struct {
	Success          bool     `json:"success"`
	Reason           string   `json:"reason,omitempty"`
	Name             string   `json:"name"`
	Direct           bool     `json:"direct"`
	HLS              bool     `json:"hls"`
	TranscodeVideo   bool     `json:"transcodeVideo"`
	TranscodeAudio   bool     `json:"transcodeAudio"`
	Remux            bool     `json:"remux"`
	HLSRequiredTypes []string `json:"hlsRequiredTypes,omitempty"`
	TranscodeNeeded  bool     `json:"transcodeNeeded"`
	SourceCodec      string   `json:"sourceCodec,omitempty"`
	SourceContainer  string   `json:"sourceContainer,omitempty"`
	// Host capability record (encoder.Capability): what the server COULD
	// transcode with. Hardware-encode args are a deferred milestone - the
	// pipeline still emits libx264 today.
	Encoder            string `json:"encoder,omitempty"`
	EncoderTier        string `json:"encoderTier,omitempty"`
	HardwareEncoder    string `json:"hardwareEncoder,omitempty"`
	HardwareTier       string `json:"hardwareTier,omitempty"`
	TranscodeAvailable bool   `json:"transcodeAvailable"`
	// LocalTranscode is true when the server WILL deliver a seekable H.264/AAC
	// HLS transcode at the media URL for this (file, browser) pair (issue
	// #104): a transcode is needed and a usable encoder is present. The PWA
	// plays mediaUrl(path) via hls.js (native HLS in Safari) instead of
	// showing the honest overlay. False with transcodeNeeded means no usable
	// encoder - the overlay still applies.
	LocalTranscode bool `json:"localTranscode"`
	// Message is the human string for the local-player overlay.
	Message string `json:"message,omitempty"`
}

// handleClientCaps answers POST /client-caps?name=<basename> with the
// factory decision for the browser's codec matrix.
func (a *App) handleClientCaps(w http.ResponseWriter, r *http.Request) {
	// The receiver patch may POST this cross-origin (the hover-preview inline
	// player on the CDN receiver page), which preflights. Allow the read + answer
	// the OPTIONS preflight so the cross-origin POST is not rejected.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if a.ResolveFile == nil {
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	path, ok := a.ResolveFile(name)
	if !ok {
		http.NotFound(w, r)
		return
	}

	var req clientCapsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, clientCapsResponse{Success: false, Reason: "bad-caps", Name: name})
		return
	}
	if len(req.Codecs.Video) == 0 {
		// No decode matrix: the browser can play nothing we can verify -
		// answer honestly (a transcode would still be needed) rather than
		// pretending direct play works.
		writeJSON(w, clientCapsResponse{Success: false, Reason: "no-codecs", Name: name})
		return
	}
	// Remember this browser's codec matrix (keyed by caller IP) so the media
	// serve path can decide direct-vs-transcode from it without a new URL
	// param (issue #104). The contract is: the PWA posts here before pointing
	// its player at mediaUrl(path), so the GET that follows finds the caps.
	a.storeCaps(r, req)
	resp := a.decideClientCaps(path, name, req)
	writeJSON(w, resp)
}

// handleClientLog records a small JSON diagnostic the PWA beacons about a local
// playback (the "log everything" ask). It writes one host-log line per event so
// the server shows, per browser, the delivery path the client chose (mode) plus
// a later decode-counter sample. The silent-audio case (video decoding while
// zero audio has decoded) is elevated to a clear line so "video plays, no audio"
// is visible in the host log instead of only in the user's browser. The body is
// capped and best-effort: a bad or oversized post is dropped with 204, never an
// error, so the beacon can fire on unload without surfacing anything.
func (a *App) handleClientLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var m map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&m); err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ipStr := "?"
	if ip, ok := a.callerIP(r); ok {
		ipStr = ip.String()
	}
	line, _ := json.Marshal(m)
	ev, _ := m["ev"].(string)
	switch {
	case ev == "localplay-health":
		if silent, _ := m["silent"].(bool); silent {
			log.Infof(clientLogNS, "client-log %s SILENT-AUDIO (video decoding, zero audio decoded): %s", ipStr, string(line))
		} else {
			log.Infof(clientLogNS, "client-log %s health: %s", ipStr, string(line))
		}
	default:
		log.Infof(clientLogNS, "client-log %s %s: %s", ipStr, ev, string(line))
	}
	w.WriteHeader(http.StatusNoContent)
}

// capsEntry is one client's stored /client-caps codec matrix.
type capsEntry struct {
	req clientCapsRequest
	at  time.Time
}

const (
	capsTTL        = 6 * time.Hour // a browser's codecs are stable within a session
	maxCapsClients = 256
)

// storeCaps remembers req for the caller's IP (issue #104). Unparseable
// callers are skipped (they simply get direct serving).
func (a *App) storeCaps(r *http.Request, req clientCapsRequest) {
	ip, ok := a.callerIP(r)
	if !ok {
		return
	}
	key := ip.String()
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	if a.capsSeen == nil {
		a.capsSeen = map[string]capsEntry{}
	}
	if len(a.capsSeen) >= maxCapsClients {
		a.pruneCapsLocked()
	}
	a.capsSeen[key] = capsEntry{req: req, at: time.Now()}
}

// lookupCaps returns the caller's stored codec matrix, if any and not expired.
func (a *App) lookupCaps(r *http.Request) (clientCapsRequest, bool) {
	ip, ok := a.callerIP(r)
	if !ok {
		return clientCapsRequest{}, false
	}
	key := ip.String()
	a.capsMu.Lock()
	defer a.capsMu.Unlock()
	e, ok := a.capsSeen[key]
	if !ok || time.Since(e.at) >= capsTTL {
		return clientCapsRequest{}, false
	}
	return e.req, true
}

// pruneCapsLocked drops expired entries, then the oldest if still at capacity.
// The caller holds a.capsMu.
func (a *App) pruneCapsLocked() {
	oldestKey, oldest := "", time.Now()
	for k, e := range a.capsSeen {
		if time.Since(e.at) >= capsTTL {
			delete(a.capsSeen, k)
			continue
		}
		if e.at.Before(oldest) {
			oldest, oldestKey = e.at, k
		}
	}
	if len(a.capsSeen) >= maxCapsClients && oldestKey != "" {
		delete(a.capsSeen, oldestKey)
	}
}

// profileFromCaps converts a browser codec matrix into the source.Profile the
// factory consumes. The codec entries are lenient (no level/FourCC/pixel-format
// bounds): the browser already verified them via canPlayType, so the factory
// must not second-guess with cast-receiver rules.
func profileFromCaps(req clientCapsRequest) source.Profile {
	profile := source.Profile{
		Protocols: source.Protocols{
			Direct:    []string{"http"},
			Transcode: []string{"hls-av", "hls-vo", "hls-ao", "hls-fo"},
		},
		Video:    source.VideoProfile{Supported: true},
		Audio:    source.AudioProfile{Supported: true},
		Subtitle: source.SubtitleProfile{Supported: false},
		Format: source.FormatProfile{
			Formats:                     req.Formats,
			MaxTrackInterlacementSpread: 1 << 20, // 1MB track drift (the receiver default)
		},
	}
	for _, v := range req.Codecs.Video {
		profile.Video.Codecs = append(profile.Video.Codecs, source.VideoCodec{Name: v})
	}
	for _, au := range req.Codecs.Audio {
		// Never trust a browser's claim that it can decode ac3/eac3/dts/truehd
		// for LOCAL playback (issue #114): canPlayType frequently answers
		// "probably" for ec-3/ac-3 (Chrome ships the decoders) yet the audio is
		// silently dropped through MSE/hls.js or a Matroska <video> demux,
		// giving video-but-no-audio. Treat them as unsupported so the factory
		// always transcodes them to stereo AAC (which the HLS pipeline delivers
		// and every browser decodes). The cast path is unaffected: it uses the
		// receiver profile, where AC-3 5.1 passthrough to the TV is still kept.
		switch au {
		case "ac3", "eac3", "dts", "truehd":
			continue
		}
		profile.Audio.Codecs = append(profile.Audio.Codecs, source.AudioCodec{Name: au, Surround: true})
	}
	return profile
}

// factoryDecision runs the MediaSourceFactory for the browser profile derived
// from req, returning the analyzed media source (whose Decision() reports
// direct-vs-transcode). Shared by the /client-caps preflight (decideClientCaps)
// and the media serve path (serveTranscode) so both make the identical call.
// The caller owns the returned source and must Stop() it to release any scratch
// dirs the transcode decision created.
func (a *App) factoryDecision(path string, req clientCapsRequest) (source.MediaSource, error) {
	policies := source.DefaultPolicies()
	// Multichannel audio: the browser plays AAC/Opus multichannel fine, so
	// the cast-receiver surround-passthrough policy (disabled → downmix
	// any >2ch stream) must not force an audio transcode. "aac" marks every
	// supported codec surround-capable; unsupported codecs (ac3/eac3/dts)
	// still transcode.
	policies.FivePointOne = source.FivePointOneAACPassthrough

	f := source.NewMediaSourceFactory(path, profileFromCaps(req), policies)
	src, _, _, err := f.Run()
	return src, err
}

// decideClientCaps runs the factory for the browser profile. It never
// returns an error to the client without a reason (probe failures surface
// as success:false with a human reason, never a black screen).
func (a *App) decideClientCaps(path, name string, req clientCapsRequest) clientCapsResponse {
	src, err := a.factoryDecision(path, req)
	if err != nil {
		log.Debugf(capsNS, "client-caps %s: factory: %v", name, err)
		return clientCapsResponse{
			Success:            false,
			Reason:             "cannot-analyze",
			Name:               name,
			TranscodeNeeded:    true,
			TranscodeAvailable: encoder.Cached().Available,
			Message:            "This file could not be analyzed for local playback.",
		}
	}
	// Release any scratch dirs the transcode decision created; we only read
	// the decision + metadata below (delivery is served by serveTranscode).
	defer src.Stop(nil)

	d, ok := browserDecision(src)
	if !ok {
		return clientCapsResponse{Success: false, Reason: "cannot-analyze", Name: name}
	}
	resp := clientCapsResponse{
		Success:          true,
		Name:             name,
		Direct:           d.Direct,
		HLS:              d.HLS,
		TranscodeVideo:   d.TranscodeVideo,
		TranscodeAudio:   d.TranscodeAudio,
		Remux:            d.Remux,
		HLSRequiredTypes: d.HLSRequiredTypes,
	}
	for _, t := range d.HLSRequiredTypes {
		if t == "hls-av" || t == "hls-vo" || t == "hls-ao" {
			resp.TranscodeNeeded = true
			break
		}
	}
	filled := d.HLS && d.MissingAudio > maxMissingAudio
	if filled {
		resp.TranscodeNeeded = true // the audio alone; the video is copied
	}
	if md := src.Metadata(); md != nil {
		resp.SourceContainer = md.Source.FormatName
		if len(md.Source.VideoTracks) > 0 {
			resp.SourceCodec = md.Source.VideoTracks[0].Codec
		} else if len(md.Source.AudioTracks) > 0 {
			resp.SourceCodec = md.Source.AudioTracks[0].Codec
		}
	}
	cap := encoder.Cached()
	resp.TranscodeAvailable = cap.Available
	// Issue #104: the server now delivers a seekable H.264/AAC HLS transcode
	// at the media URL, so a needed transcode with a usable encoder is
	// playable locally (the PWA plays mediaUrl(path) via hls.js / native HLS).
	resp.LocalTranscode = resp.TranscodeNeeded && cap.Available
	// Encoder is what the pipeline actually emits today (libx264 - the
	// hardware-encode args are a deferred milestone); the capability
	// record (what the host CAN do) rides in hardwareEncoder/hardwareTier.
	resp.Encoder = "libx264"
	resp.EncoderTier = string(encoder.TierSoftware)
	if cap.Available && cap.Tier == encoder.TierGPU {
		resp.HardwareEncoder = cap.PreferredH264Encoder
		resp.HardwareTier = string(cap.Tier)
	}
	resp.Message = clientCapsMessage(&resp)
	if filled && resp.TranscodeAvailable {
		resp.Message = "Parts of this file's sound are missing, so the server fills the gaps to keep it in sync."
		log.Infof(capsNS, "client-caps %q: %.2fs of audio is missing from the file, delivering HLS to keep it in sync", name, d.MissingAudio)
	}
	// Diagnostic: make the local-playback decision visible in the log. Without
	// this it is impossible to tell why a file plays with no audio (browser
	// claimed it could decode the codec, so no transcode was chosen) vs a real
	// transcode path. Logs the browser's REPORTED codecs and the verdict.
	log.Infof(capsNS, "client-caps %q: browser audio=%v video=%v mse=%v → direct=%v remux=%v transcodeVideo=%v transcodeAudio=%v transcodeNeeded=%v localTranscode=%v (src=%s/%s)",
		name, req.Codecs.Audio, req.Codecs.Video, req.MSE.Video, resp.Direct, resp.Remux, resp.TranscodeVideo, resp.TranscodeAudio, resp.TranscodeNeeded, resp.LocalTranscode, resp.SourceCodec, resp.SourceContainer)
	return resp
}

// clientCapsMessage renders the honest local-player message. With a usable
// encoder the transcode is delivered locally (issue #104), so the message is a
// short "transcoding" note the badge can show; without one it degrades
// honestly (install ffmpeg, or cast to a TV that plays the codec natively).
func clientCapsMessage(r *clientCapsResponse) string {
	if r.Direct {
		return ""
	}
	if !r.TranscodeNeeded {
		return "Remuxing: codecs direct, container re-wrapped"
	}
	src := source.CodecLabel(r.SourceCodec)
	if src == "" {
		src = "the source"
	}
	if !r.TranscodeAvailable {
		return "This browser can't play " + src + ", and this server has no usable ffmpeg encoder. Install ffmpeg, or cast to a TV that plays it natively."
	}
	return "This browser can't play " + src + " directly, so the server is transcoding it to H.264/AAC for local playback."
}
