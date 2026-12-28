#!/usr/bin/env node
// PWA local-player UX assertion runner - invoked by TestPlayerUXJS
// (player_ux_test.go) with the path to the embedded app.js. It extracts the
// self-contained local-playback handlers added for the "This device" player
// fixes and asserts their logic against a tiny DOM/media stub - no browser, no
// toolchain, no dependencies (same approach as tile_art_test.js):
//
//   • audio-on-by-default (issue #114): applyLocalAudioDefaults / enableLocalAudioTracks
//       - unmute, apply the slider volume, and enable a disabled audio track
//         WITHOUT fighting a real multi-track selection.
//   • tap-to-pause (#2): onLocalSurfaceTap / toggleLocalPlay / flashLocalPlayPause
//       - a surface tap toggles play/pause and flashes the correct center glyph.
//   • mute toggle (#112): toggleLocalMute / setMuteIcon (+ setGlyphHidden)
//       - flip mute without zeroing the volume that unmute must restore, and
//         swap the speaker glyph + aria state. The glyph swap goes through
//         setGlyphHidden (issue #118): SVGElement never reflected the .hidden
//         IDL property, so glyph pairs must toggle the attribute to hide/show.
//
// Deliberately no 'use strict': definitions are applied via direct eval, and in
// strict mode eval keeps let/const/function in its own scope (see tile_art_test.js).

const fs = require('fs');
const src = fs.readFileSync(process.argv[2], 'utf8');

function extractFunction(name) {
  const start = src.indexOf('function ' + name + '(');
  if (start < 0) throw new Error('app.js: function ' + name + ' not found');
  const brace = src.indexOf('{', start);
  if (brace < 0) throw new Error('app.js: no body for ' + name);
  let depth = 0;
  for (let i = brace; i < src.length; i++) {
    if (src[i] === '{') depth++;
    else if (src[i] === '}') {
      depth--;
      if (depth === 0) return src.slice(start, i + 1);
    }
  }
  throw new Error('app.js: unbalanced body for ' + name);
}

let failures = 0;
function check(cond, msg) {
  if (cond) console.log('ok: ' + msg);
  else { console.error('FAIL: ' + msg); failures++; }
}

// ---- minimal DOM / media stubs ---------------------------------------------
function makeEl() {
  const classes = new Set();
  return {
    hidden: false, value: '', textContent: '', title: '', className: '',
    offsetWidth: 0, attrs: {},
    classList: {
      add: (c) => classes.add(c),
      remove: (c) => classes.delete(c),
      contains: (c) => classes.has(c),
      toggle: (c, on) => {
        const want = on === undefined ? !classes.has(c) : !!on;
        if (want) classes.add(c); else classes.delete(c);
        return want;
      },
    },
    setAttribute(k, v) { this.attrs[k] = String(v); },
    getAttribute(k) { return this.attrs[k]; },
    hasAttribute(k) { return k in this.attrs; },
    // Model a real element where the [hidden] attribute and .hidden property are
    // reflected (issue #118: SVG glyph swaps go through toggleAttribute, since
    // SVGElement never reflected the .hidden IDL property).
    toggleAttribute(k, force) {
      const want = force === undefined ? !(k in this.attrs) : !!force;
      if (want) this.attrs[k] = ''; else delete this.attrs[k];
      if (k === 'hidden') this.hidden = want;
      return want;
    },
    style: { setProperty() {} },
  };
}
function makeVideo(tracks) {
  return {
    muted: false, volume: 1, paused: true, audioTracks: tracks,
    play() { this.paused = false; return { catch() {} }; },
    pause() { this.paused = true; },
  };
}
function tracks(states) { return states.map((e) => ({ enabled: e })); }

// Harness globals the extracted handlers close over (var so eval'd free
// references resolve here; see tile_art_test.js).
var els = {};
var $ = (id) => (els[id] || (els[id] = makeEl()));
var localMode = true;
var localMuted = false;
var volDragging = false;
var localVideo = makeVideo(null);
// Volume-boost stubs: applyLocalAudioDefaults re-asserts any active boost, but
// Web Audio does not exist in Node. Default off (1x) so the no-op path runs.
var localBoost = 1;
var ensureBoostGraph = (cb) => { if (cb) cb(false); };
var applyLocalBoost = () => {};
var showControls = () => { showControls._n = (showControls._n || 0) + 1; };
var _pendingTimeout = null;
var setTimeout = (fn) => { _pendingTimeout = fn; return 1; };
var clearTimeout = () => { _pendingTimeout = null; };
function fireTimeout() { const f = _pendingTimeout; _pendingTimeout = null; if (f) f(); }
function resetEls() { els = {}; }

// Pull the REAL handlers out of app.js and evaluate them in this scope.
eval(
  extractFunction('enableLocalAudioTracks') + '\n' +
  extractFunction('applyLocalAudioDefaults') + '\n' +
  extractFunction('toggleLocalPlay') + '\n' +
  extractFunction('localPlayPauseToggle') + '\n' + // onLocalSurfaceTap delegates the toggle here
  extractFunction('onLocalSurfaceTap') + '\n' +
  extractFunction('isControlsHidden') + '\n' + // onLocalSurfaceTap consults it (reveal-when-hidden)
  extractFunction('flashLocalPlayPause') + '\n' +
  extractFunction('setGlyphHidden') + '\n' + // SVG glyph swap helper (#118)
  extractFunction('setMuteIcon') + '\n' +
  extractFunction('toggleLocalMute'));

// ---- enableLocalAudioTracks -------------------------------------------------
// A silent transcode leaves EVERY audio track disabled → enable them all.
localVideo = makeVideo(tracks([false, false]));
enableLocalAudioTracks();
check(localVideo.audioTracks.every((t) => t.enabled), 'all-disabled tracks get enabled');

// A real multi-track selection (one already enabled) must NOT be overridden.
localVideo = makeVideo(tracks([false, true, false]));
enableLocalAudioTracks();
check(localVideo.audioTracks[1].enabled && !localVideo.audioTracks[0].enabled && !localVideo.audioTracks[2].enabled,
  'an existing track selection is left untouched');

// No audioTracks API (Chrome default) / empty list → no throw, no-op.
localVideo = makeVideo(null);
enableLocalAudioTracks();
check(true, 'undefined audioTracks does not throw');
localVideo = makeVideo(tracks([]));
enableLocalAudioTracks();
check(true, 'empty audioTracks does not throw');

// ---- applyLocalAudioDefaults ------------------------------------------------
// Default: unmuted, slider 40 → element unmuted at 0.4 with the track enabled.
resetEls(); localMuted = false; $('volume').value = '40';
localVideo = makeVideo(tracks([false]));
localVideo.muted = true; localVideo.volume = 0; // simulate hls.js leaving it silent
applyLocalAudioDefaults();
check(localVideo.muted === false, 'default load leaves the element UNMUTED (#114)');
check(Math.abs(localVideo.volume - 0.4) < 1e-9, 'default load applies the slider volume (40 → 0.4)');
check(localVideo.audioTracks[0].enabled === true, 'default load enables the audio track (#114)');

// Muted state: honor the mute, and do NOT zero the underlying volume.
resetEls(); localMuted = true; $('volume').value = '40';
localVideo = makeVideo(tracks([false])); localVideo.volume = 0.7;
applyLocalAudioDefaults();
check(localVideo.muted === true, 'muted state keeps the element muted');
check(Math.abs(localVideo.volume - 0.7) < 1e-9, 'muted state does not zero the volume to restore later');

// Guard: nothing happens when not in local mode.
localMode = false; localVideo = makeVideo(tracks([false])); localVideo.muted = true;
applyLocalAudioDefaults();
check(localVideo.muted === true && localVideo.audioTracks[0].enabled === false, 'no-op outside local mode');
localMode = true;

// ---- toggleLocalPlay / onLocalSurfaceTap (tap-to-pause, #2) ------------------
localVideo = makeVideo(null); localVideo.paused = true;
toggleLocalPlay();
check(localVideo.paused === false, 'toggleLocalPlay resumes a paused element');
toggleLocalPlay();
check(localVideo.paused === true, 'toggleLocalPlay pauses a playing element');

// Tap while playing → pauses, flashes the PAUSE glyph, reveals controls.
resetEls(); showControls._n = 0; localVideo = makeVideo(null); localVideo.paused = false;
onLocalSurfaceTap();
check(localVideo.paused === true, 'tap while playing pauses');
check($('local-flash').className.indexOf('is-pause') >= 0, 'tap-pause flashes the pause glyph');
check(showControls._n >= 1, 'a tap reveals the transport (showControls)');

// Tap while paused → plays, flashes the PLAY glyph.
resetEls(); localVideo = makeVideo(null); localVideo.paused = true;
onLocalSurfaceTap();
check(localVideo.paused === false, 'tap while paused resumes');
check($('local-flash').className.indexOf('is-play') >= 0, 'tap-resume flashes the play glyph');

// Guard: taps do nothing outside local mode.
localMode = false; localVideo = makeVideo(null); localVideo.paused = false;
onLocalSurfaceTap();
check(localVideo.paused === false, 'tap is a no-op outside local mode');
localMode = true;

// ---- flashLocalPlayPause lifecycle ------------------------------------------
resetEls();
flashLocalPlayPause(true);
check($('local-flash').hidden === false, 'flash is shown (hidden=false) on tap');
check($('local-flash').classList.contains('show'), 'flash gets the .show animation class');
fireTimeout();
check($('local-flash').hidden === true, 'flash hides itself after the timeout');
check($('local-flash').classList.contains('show') === false, 'flash drops .show after the timeout');

// ---- setMuteIcon / toggleLocalMute (mute toggle, #112) ----------------------
resetEls();
setMuteIcon(true);
check($('vol-ico-on').hidden === true && $('vol-ico-off').hidden === false, 'muted icon shows the muted speaker glyph');
check($('vol-btn').classList.contains('muted'), 'muted icon tints the button');
check($('vol-btn').getAttribute('aria-pressed') === 'true' && $('vol-btn').getAttribute('aria-label') === 'Unmute',
  'muted icon updates aria state');
setMuteIcon(false);
check($('vol-ico-on').hidden === false && $('vol-ico-off').hidden === true, 'unmuted icon shows the normal speaker glyph');
check($('vol-btn').getAttribute('aria-label') === 'Mute', 'unmuted icon aria-label is Mute');

// toggleLocalMute: mute, then unmute RESTORES the prior volume (never zeroed).
resetEls(); localMuted = false; localVideo = makeVideo(null); localVideo.volume = 0.5; localVideo.muted = false;
toggleLocalMute();
check(localMuted === true && localVideo.muted === true, 'mute button mutes');
check(Math.abs(localVideo.volume - 0.5) < 1e-9, 'mute keeps the underlying volume for restore');
toggleLocalMute();
check(localMuted === false && localVideo.muted === false, 'mute button unmutes');
check(Math.abs(localVideo.volume - 0.5) < 1e-9, 'unmute restores the prior volume');

// Unmuting when the volume is 0 (dragged to 0) bumps to a sensible default.
resetEls(); localMuted = true; localVideo = makeVideo(null); localVideo.volume = 0; localVideo.muted = true;
toggleLocalMute();
check(localVideo.muted === false && localVideo.volume > 0, 'unmute with 0 volume restores an audible level');

// ---- guard against renames (the wiring must still reference these) ----------
check(src.includes("addEventListener('playing', applyLocalAudioDefaults)"), 'app.js re-asserts audio on the playing event');
check(src.includes("'addtrack', applyLocalAudioDefaults"), 'app.js enables late-arriving audio tracks');
check(src.includes("$('local-tap').addEventListener('click', onLocalSurfaceTap)"), 'app.js wires tap-to-pause on the surface');
// The #112 vertical-volume rework wraps the click in an arrow (touch opens the
// popup first), so match the wiring + the toggle call, not the old direct ref.
check(src.includes("$('vol-btn').addEventListener('click'") && src.includes('toggleLocalMute()'), 'app.js wires the mute button');

if (failures) {
  console.error(failures + ' assertion(s) failed');
  process.exit(1);
}
console.log('all local-player UX assertions passed');
