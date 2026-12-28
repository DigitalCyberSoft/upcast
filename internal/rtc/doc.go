// Package rtc is the WebRTC peer surface for issue #49 - streaming video to
// a phone from anywhere over WebRTC, with Nostr relays as the zero-infra
// discovery + signaling transport. This is milestone 1: the peer skeleton
// and both signaling paths. The media leg (H.264/Opus tracks fed by the #47
// transcode pipeline) is deliberately deferred - neither reference
// implementation (eduke32-wasm, tasktank) carries media tracks, so it is the
// primary implementation risk of the epic and gets its own milestone.
//
// Milestone 1 delivers:
//
//   - peer.go - a pion/webrtc PeerConnection factory with a reliable/ordered
//     control data channel (the seek/transport channel of the media
//     milestone), non-trickle ICE (one self-contained SDP per signaling
//     event, via GatheringCompletePromise) and the ICE port-range seam for
//     #48's UPnP mapping.
//   - config.go - the ICE exposure dial: hardcoded public STUN set (Google +
//     Cloudflare), opt-in TURN (empty by default), empty iceServers ⇒
//     LAN-only pairs.
//   - crypto.go / identity.go - the shared-key AES-256-GCM signaling channel
//     (NOT NIP-04/44; both references converge on this) and the server's
//     persisted Nostr identity (npub for the #50 QR payload).
//   - auth.go - the authorized-pubkey allow-list, the only gate for remote
//     peers (#32's localhost-default does not apply to P2P media).
//   - registry.go - the stale-offer guard: offers carry their ICE ufrag and
//     a generation; a relay-redelivered answer for a different ufrag/gen is
//     rejected (relays redeliver stale signaling for minutes).
//   - signaling_http.go - the keystone /rtc/* LAN path (config/offer/
//     candidate), with authorization verified BEFORE any PeerConnection is
//     allocated.
//   - signaling_nostr.go - the relay path: NIP-01 events, ephemeral kind
//     20079 for encrypted offer/answer/presence, NIP-78 kind 30078 for the
//     discovery record, verify-then-act (event id + signature + author +
//     allow-list) before a peer is allocated.
//
// Design provenance: the wire decisions (shared-key channel, ephemeral
// signaling kind, NIP-78 discovery, STUN/TURN exposure dial, non-trickle
// ICE, ufrag/gen stale-offer guard, 2s→60s reconnect backoff) are adopted
// from the two reference implementations mined in issue #49's comments
// (eduke32-wasm netcode and tasktank PWA sync), which converge on them.
// Where they differ, the more hardened eduke32 behavior is followed.
package rtc
