// receiver-patch.js - the SHARED receiver UI for the Videostream custom
// receiver (0A11BFA7). Loaded by the bootstrap prepended to the LOAD title on
// the real TV, AND loaded by the desktop mock. This is the ONE codebase both
// run: the BROWSE UI (home / library / kids / episodes / movie detail / hover
// preview) AND the control overlay (transport, subtitle/audio panels, volume)
// live here, so what is built here appears on the real receiver and in the mock
// identically. The mock is a thin HARNESS: it provides a <video> + the media
// engine + a beacon shim, and loads this patch.
//
// HARD RULE: every network beacon goes through the throttled send()/act() - a
// beacon per waiting/stalled event once flooded the receiver and broke playback.
// Everything is wrapped so a patch bug can never disturb the receiver.
//
// BASE vs PATCH. The patch owns all UI and NOTHING media-engine. Every media
// action is a beacon the BASE executes:
//   play/pause  - directly on the <video> (universal)
//   seek        - /seek?seconds=
//   pick a title- /load-media?mediaId=&startTime=   (the browse UI selecting)
//   next / back - /next-now , /stop
//   subtitles   - /select-subtitle?index= | ?identifier=off
//   audio       - /select-audio?index=
//   volume      - /volume?level=  (+ /audio-boost?gain= above 100%)
// On the real TV the server drives the cast session for those beacons; on the
// mock the harness beacon shim drives its own <video>. Track lists + browse data
// come from BASE endpoints (/track-list, /progress, /mock-receiver/library,
// /art, /mock-receiver/scores, /mock-receiver/certs) - fetch cross-origin works
// in the receiver environment (already used for /track-list).
//
// KEY INTERCEPTION: remote keys reach this page, so we intercept them
// (preventDefault + stopImmediatePropagation) and drive our own UI: the browse
// screen when no media is playing, the control overlay when it is.
(function () {
  'use strict';
  // Version-aware mount so a newly deployed patch hot-swaps a live receiver with
  // no page relaunch: the same version is a no-op (never double-mounts); an
  // older/different version already live is torn down first, then this one mounts
  // into a clean slate. The served file has `var UPCAST_PATCH_VER=...` prepended.
  var VER = (typeof UPCAST_PATCH_VER === 'string' && UPCAST_PATCH_VER) ? UPCAST_PATCH_VER : '';
  if (window.__upcastPatchMounted && window.__upcastPatchMounted === VER) return;
  // Bootstrap for a host page served BEFORE asset-versioning: it carries no
  // __UPCAST_HOST_VER, so the idle probe cannot tell that mock-receiver.html changed
  // and reload it. When this newer patch hot-swaps onto such a page, reload ONCE to
  // land on the versioned page (which then auto-refreshes host changes on its own).
  // Only the APK/mock host (/mock-receiver), never the CDN receiver; a sessionStorage
  // one-shot guards against a loop if the version stamp is ever absent.
  try {
    if (!window.__UPCAST_HOST_VER && /\/mock-receiver(\?|$)/.test(location.pathname + location.search)) {
      var _booted = false; try { _booted = sessionStorage.getItem('upcastHostBoot') === '1'; } catch (e) {}
      if (!_booted) {
        try { sessionStorage.setItem('upcastHostBoot', '1'); } catch (e) {}
        if (window.__UPCAST_RELOAD) window.__UPCAST_RELOAD(); else location.reload();
        return;
      }
    }
  } catch (e) {}
  if (window.__upcastPatchTeardown) { try { window.__upcastPatchTeardown(); } catch (e) {} }
  window.__upcastPatchMounted = VER;
  window.__upcastPatchLoaded = true; // kept for the mock harness's existing check

  // Everything the patch mounts is tracked so teardown can remove it wholesale.
  var NODES = [], tickInt = null, clockInt = null, patchPollInt = null, browseRefreshInt = null;
  var pickId = '', lastProgAt = 0;   // client-side progress reporting (the receiver is the source of truth)
  function mount(n) { try { NODES.push(n); } catch (e) {} return n; }

  var BASE = (typeof UPCAST_BASE === 'string') ? UPCAST_BASE : '';
  var AUTH = 'keystoneId=receiver&keystoneVersion=2';
  var MOCK = !!window.UPCAST_MOCK;
  var lastAt = {};

  // PLOG rings EVERY telemetry line (even throttled-out ones), so the debug bundle
  // carries the receiver's real log - takeover, screen-state, key-intercept, errors,
  // env, caf-state. Crucial on the REAL cast, where window.UPCAST_DEVLOG (the mock's
  // console) does not exist, so playbackLog was empty.
  var PLOG = [];
  function send(lvl, msg, gapMs) {
    try {
      var now = Date.now();
      try { PLOG.push({ t: now, lvl: lvl, msg: ('' + msg).slice(0, 300) }); if (PLOG.length > 90) PLOG.shift(); } catch (e) {}
      if (lastAt[lvl] && now - lastAt[lvl] < (gapMs || 4000)) return;
      lastAt[lvl] = now;
      new Image().src = BASE + '/receiver-log?' + AUTH + '&lvl=' + encodeURIComponent(lvl) +
        '&msg=' + encodeURIComponent(('' + msg).slice(0, 1200)) + '&_=' + now;
    } catch (e) {}
  }
  // A short ring of the most recent control actions the patch fired, for the debug
  // bundle ("last few recent actions regarding playback", user).
  var RECENT = [];
  function recordAct(path) { try { RECENT.push({ t: Date.now(), a: ('' + path).split('?')[0], q: ('' + path).split('?')[1] || '' }); if (RECENT.length > 60) RECENT.shift(); } catch (e) {} }
  function act(path) { recordAct(path); try { var s = path.indexOf('?') > -1 ? '&' : '?'; new Image().src = BASE + path + s + AUTH + '&_=' + Date.now(); } catch (e) {} }
  function safe(lvl, fn) { return function () { try { return fn.apply(this, arguments); } catch (e) { send('patch-' + lvl, (e && e.stack) || ('' + e), 3000); } }; }
  function blog(lvl, msg) { send(lvl, msg, 800); }  // browse-nav logging (bridged to the mock console via the shim)

  function errHandler(e) {
    try {
      if (e && e.target && e.target !== window && (e.target.src || e.target.href)) { send('resource', 'load-fail ' + (e.target.src || e.target.href), 2000); return; }
      send('error-' + ((e && e.lineno) || 0), (e && e.message) + ' @' + (e && e.filename) + ':' + (e && e.lineno), 2000);
    } catch (x) {}
  }
  function rejHandler(e) { try { send('promise', '' + (e && e.reason), 2000); } catch (x) {} }
  window.addEventListener('error', errHandler, true);
  window.addEventListener('unhandledrejection', rejHandler);

  var $ = function (s) { try { return document.querySelector(s); } catch (e) { return null; } };
  var $$ = function (s) { try { return Array.prototype.slice.call(document.querySelectorAll(s)); } catch (e) { return []; } };

  // ---- <video> handle + telemetry -----------------------------------------
  var MEDIA_ERR = { 1: 'ABORTED', 2: 'NETWORK', 3: 'DECODE', 4: 'SRC_UNSUPPORTED' };
  var wired = false, lastT = -1, lastAdvance = 0, lastDropped = 0;
  function videoEl() { return document.querySelector('#video') || document.querySelector('video'); }
  function state(v, tag) {
    var s = tag + ' t=' + (v.currentTime || 0).toFixed(1) + ' ready=' + v.readyState + ' net=' + v.networkState;
    try { if (v.buffered && v.buffered.length) s += ' buf=' + v.buffered.start(0).toFixed(1) + '-' + v.buffered.end(v.buffered.length - 1).toFixed(1); } catch (e) {}
    if (v.error) s += ' ERROR=' + v.error.code + '(' + (MEDIA_ERR[v.error.code] || '?') + ')';
    if (v.videoWidth) s += ' vres=' + v.videoWidth + 'x' + v.videoHeight;
    return s;
  }
  function wireVideo() {
    if (wired) return; var v = videoEl(); if (!v) return; wired = true;
    v.addEventListener('error', function () { send('video-error', state(v, 'error'), 1000); });
    v.addEventListener('stalled', function () { send('video-stalled', state(v, 'stalled'), 10000); });
    v.addEventListener('waiting', function () { send('video-waiting', state(v, 'waiting'), 10000); });
    v.addEventListener('playing', function () { send('video-playing', state(v, 'playing'), 5000); });
    v.addEventListener('ended', function () { send('video-ended', state(v, 'ended'), 1000); });
    send('info', state(v, 'video-wired'), 0);
  }
  function videoChecks(v) {
    var now = Date.now();
    if (!v || v.paused || v.ended || v.readyState === 0) { lastT = -1; lastAdvance = now; return; }
    if (lastT < 0 || Math.abs(v.currentTime - lastT) > 0.04) { lastT = v.currentTime; lastAdvance = now; }
    else if (now - lastAdvance > 3000) { send('stall', state(v, 'currentTime-frozen ' + Math.round((now - lastAdvance) / 1000) + 's'), 8000); }
    try { var q = v.getVideoPlaybackQuality ? v.getVideoPlaybackQuality() : null; var d = q ? q.droppedVideoFrames : (v.webkitDroppedFrameCount || 0); if (d - lastDropped > 40) send('frames', 'dropped +' + (d - lastDropped), 8000); lastDropped = d; } catch (e) {}
  }

  // ---- media context published by the base (mock or real receiver) ---------
  function media() { return window.UPCAST_MEDIA || null; }
  function mediaName() { var m = media(); return (m && m.name) || ''; }
  // Fallback media basename from the <video> source, for the scrub preview on the REAL
  // cast where the base publishes no window.UPCAST_MEDIA (so mediaName() is empty and
  // the preview showed a black box). A blob: src (MSE) carries no path, so no name.
  function srcBasename() {
    try {
      var v = videoEl(); var s = (v && v.currentSrc) || '';
      if (!s || s.indexOf('blob:') === 0) return '';
      var b = s.split('#')[0].split('?')[0].split('/').pop();
      return b ? decodeURIComponent(b) : '';
    } catch (e) { return ''; }
  }
  function mediaTitle() { var m = media(); if (m && m.title) return m.title; var t = document.querySelector('#video-view .title'); return (t && t.textContent) || document.title || 'Upcast'; }

  // ---- styles --------------------------------------------------------------
  var FONT = '"Segoe UI",system-ui,sans-serif';
  // Heavier subtitle-cue shadow so text reads over bright video (user request,
  // strengthened again): two tight fully-opaque layers form a crisp dark outline,
  // two mid-blur layers a halo, and a soft drop shadow gives depth - so the text
  // stays legible even over white/blown-out frames.
  var SUB_CUE_CSS = '::cue{text-shadow:0 0 2px rgba(0,0,0,1),0 0 3px rgba(0,0,0,1),0 0 6px rgba(0,0,0,.98),0 0 12px rgba(0,0,0,.94),0 2px 7px rgba(0,0,0,1),0 3px 15px rgba(0,0,0,.85);}';
  // Hide the WebView's native <video> chrome (the big gray overlay play button /
  // loading UI). This MUST be injected into the player's shadow root too, not just
  // the document: on the real cast receiver the <video> lives in the CAF player's
  // shadow root, so a document-level rule never reaches it and the play button
  // shows through. Same shadow-reach reason as the ::cue rule above.
  var NATIVE_CTRL_CSS = 'video::-webkit-media-controls-overlay-play-button,video::-webkit-media-controls-start-playback-button,video::-webkit-media-controls,video::-webkit-media-controls-enclosure,video::-webkit-media-controls-panel{display:none !important;-webkit-appearance:none !important;opacity:0 !important;}';
  // The receiver renders subtitles AND the native <video> chrome inside the
  // player's shadow root, where a document-level rule cannot reach, so also inject
  // the cue-shadow + native-controls-hiding rules into the media element's own
  // root once it exists.
  function styleSubtitles() {
    try {
      var v = castMediaEl(); if (!v || !v.getRootNode) return;
      var root = v.getRootNode();
      if (!(root && root !== document && root.appendChild)) return;
      var ex = root.getElementById ? root.getElementById('upcast-cue-style') : root.querySelector('#upcast-cue-style');
      var css = SUB_CUE_CSS + NATIVE_CTRL_CSS;   // subtitle shadow + native-video-chrome hiding: both need shadow-root reach
      if (!ex) { var s = document.createElement('style'); s.id = 'upcast-cue-style'; s.textContent = css; root.appendChild(s); }
      else if (ex.textContent !== css) { ex.textContent = css; }   // refresh in place when the rule changes (hot-swap)
    } catch (e) {}
  }
  try {
    var css = [
      // Subtitle cues need a heavier shadow to read over bright video.
      SUB_CUE_CSS,
      '.upcast-flash{position:fixed;left:50%;top:7%;transform:translateX(-50%);z-index:100002;font:700 22px/1 ' + FONT + ';color:#fff;padding:13px 24px;border-radius:999px;background:rgba(255,122,24,.92);opacity:0;transition:opacity .2s;pointer-events:none;}',
      '.upcast-flash.on{opacity:1;}',
      '.upcast-key{position:fixed;left:50%;bottom:6%;transform:translateX(-50%);z-index:100002;font:600 16px/1 monospace;color:#111;padding:8px 14px;border-radius:10px;background:rgba(255,255,255,.9);opacity:0;transition:opacity .15s;pointer-events:none;}',
      '.upcast-key.on{opacity:1;}',
      '@keyframes ucppflash{0%{opacity:.95;transform:translate(-50%,-50%) scale(.75);}28%{opacity:.95;transform:translate(-50%,-50%) scale(1);}100%{opacity:0;transform:translate(-50%,-50%) scale(1.4);}}',
      '.upcast-pp{position:fixed;left:50%;top:50%;z-index:100002;width:124px;height:124px;border-radius:50%;background:rgba(0,0,0,.58);color:#fff;display:flex;align-items:center;justify-content:center;font-size:56px;opacity:0;pointer-events:none;}',
      '.upcast-pp.on{animation:ucppflash .62s ease-out;}',
      '#upcast-loading{position:fixed;inset:0;z-index:99995;display:flex;opacity:0;visibility:hidden;transition:opacity .3s;background:#07080c;font-family:' + FONT + ';}',
      '#upcast-loading.on{opacity:1;visibility:visible;}',
      '#upcast-loading .uld-bd{position:absolute;inset:0;background:#0a0c12 center/cover no-repeat;filter:blur(45px) brightness(.45);transform:scale(1.12);}',
      '#upcast-loading .uld-scrim{position:absolute;inset:0;background:radial-gradient(120% 110% at 42% 45%,rgba(7,8,12,.35),rgba(7,8,12,.9));}',
      '#upcast-loading .uld-center{position:relative;margin:auto;display:flex;align-items:center;gap:46px;padding:40px 70px;max-width:1100px;}',
      '#upcast-loading .uld-poster{position:relative;width:214px;height:321px;border-radius:16px;overflow:hidden;box-shadow:0 30px 72px rgba(0,0,0,.72);flex:none;}',
      '#upcast-loading .uld-ph{position:absolute;inset:0;background:center/cover no-repeat;}',
      '#upcast-loading .uld-art{position:absolute;inset:0;background:#12151d center/cover no-repeat;opacity:0;transition:opacity .3s;}',
      '#upcast-loading .uld-art.on{opacity:1;}',
      '#upcast-loading .uld-meta{min-width:0;}',
      '#upcast-loading .uld-title{font:800 46px/1.05 ' + FONT + ';color:#f4f6fb;text-shadow:0 2px 18px rgba(0,0,0,.6);}',
      '#upcast-loading .uld-sub{margin-top:15px;font:600 21px/1.3 ' + FONT + ';color:#c4cad8;display:flex;align-items:center;gap:15px;flex-wrap:wrap;}',
      '#upcast-loading .uld-sub .uld-st{color:#ffcf5c;font-weight:800;}',
      '#upcast-loading .uld-sub .uld-cert{border:1.5px solid rgba(255,255,255,.42);border-radius:6px;padding:2px 9px;font-size:16px;color:#eef1f7;}',
      '#upcast-loading .uld-sub .uld-cert.kids{border-color:rgba(84,209,140,.7);color:#8fe6b3;}',
      '#upcast-loading .uld-row{margin-top:36px;display:flex;align-items:center;gap:16px;}',
      '#upcast-loading .uld-spin{width:30px;height:30px;border:3px solid rgba(255,255,255,.2);border-top-color:#ff7a18;border-radius:50%;flex:none;}',
      '#upcast-loading.on .uld-spin{animation:ucspin 1s linear infinite;}',   // a spinner turns only while shown: unseen, it restyles the page on every frame
      '#upcast-loading .uld-status{font:700 18px/1 ' + FONT + ';color:#9aa1b0;letter-spacing:1px;text-transform:uppercase;}',
      '#upcast-ctl{position:fixed;left:0;right:0;bottom:0;z-index:100001;padding:34px 6.5vw 7vh;box-sizing:border-box;background:linear-gradient(to top,rgba(0,0,0,.85),rgba(0,0,0,0));color:#fff;font-family:' + FONT + ';opacity:0;transform:translateY(12px);transition:opacity .18s,transform .18s;pointer-events:none;}',
      '#upcast-ctl.on{opacity:1;transform:none;}',
      '#upcast-ctl .uc-title{font-weight:700;font-size:30px;text-shadow:0 2px 14px rgba(0,0,0,.6);margin-bottom:16px;}',
      '#upcast-ctl .uc-row{display:flex;align-items:center;gap:18px;}',
      '#upcast-ctl .uc-bar{position:relative;flex:1;height:10px;border-radius:6px;background:rgba(255,255,255,.2);overflow:visible;transition:height .12s;}',
      '#upcast-ctl .uc-bar.focus{height:14px;box-shadow:0 0 0 3px rgba(255,122,24,.35);}',
      '#upcast-ctl .uc-buf{position:absolute;left:0;top:0;bottom:0;border-radius:6px;background:rgba(255,255,255,.28);width:0;}',
      '#upcast-ctl .uc-fill{position:absolute;left:0;top:0;bottom:0;border-radius:6px;background:linear-gradient(90deg,#ff7a18,#ffb347);box-shadow:0 0 12px rgba(255,122,24,.6);width:0;}',
      '#upcast-ctl .uc-knob{position:absolute;top:50%;left:0;width:16px;height:16px;margin:-8px 0 0 -8px;border-radius:50%;background:#fff;box-shadow:0 2px 8px rgba(0,0,0,.55);opacity:0;transition:opacity .12s;}',
      '#upcast-ctl .uc-bar.focus .uc-knob{opacity:1;}',
      '#upcast-ctl .uc-thumb{position:absolute;bottom:26px;left:0;transform:translateX(-50%);z-index:5;opacity:0;visibility:hidden;transition:opacity .12s;pointer-events:none;text-align:center;}',
      '#upcast-ctl .uc-thumb.on{opacity:1;visibility:visible;}',
      '#upcast-ctl .uc-thumb-img{width:224px;height:126px;border-radius:8px;background:#05060a center/cover no-repeat;box-shadow:0 10px 28px rgba(0,0,0,.65);border:2px solid rgba(255,255,255,.85);}',
      '#upcast-ctl .uc-thumb-t{margin-top:6px;font:800 15px/1 monospace;color:#fff;text-shadow:0 1px 6px rgba(0,0,0,.85);font-variant-numeric:tabular-nums;}',
      '#upcast-ctl .uc-thumb-hint{margin-top:5px;font:600 12px/1 ' + FONT + ';color:rgba(255,255,255,.72);text-shadow:0 1px 6px rgba(0,0,0,.85);white-space:nowrap;}',
      '#upcast-ctl .uc-thumb-hint b{color:#ff9a3c;font-weight:800;}',
      '#upcast-ctl .uc-t{font-variant-numeric:tabular-nums;font-weight:600;font-size:20px;min-width:64px;text-align:center;}',
      '#upcast-ctl .uc-opts{display:flex;gap:12px;margin:2px 0 20px;}',
      '#upcast-ctl .uc-btn{display:flex;align-items:center;justify-content:center;gap:8px;min-width:60px;height:52px;padding:0 16px;border-radius:12px;background:rgba(255,255,255,.09);border:1px solid rgba(255,255,255,.15);color:#eef1f7;font:800 17px/1 ' + FONT + ';}',
      '#upcast-ctl .uc-btn .i{display:inline-flex;align-items:center;justify-content:center;width:24px;height:24px;opacity:.95;flex:none;}',
      '#upcast-ctl .uc-btn .i svg{width:100%;height:100%;display:block;}',
      '#upcast-ctl .uc-btn .uc-hd{font-weight:800;font-size:18px;letter-spacing:1px;}',
      '#upcast-ctl .uc-btn.act{color:#ffce9a;border-color:rgba(255,122,24,.55);background:rgba(255,122,24,.16);}',
      '#upcast-ctl .uc-btn.focus{background:#fff;color:#161616;border-color:#fff;box-shadow:0 8px 22px rgba(0,0,0,.45);}',
      '#upcast-ctl .uc-btn.uc-pp{color:#fff;}',
      '#upcast-ctl .uc-btn.uc-pp.focus{background:rgba(255,255,255,.2);border-color:#fff;color:#fff;box-shadow:0 8px 22px rgba(0,0,0,.45);}',
      '#upcast-ctl .uc-hint{margin-top:16px;font-size:15px;color:rgba(255,255,255,.65);letter-spacing:.3px;display:flex;gap:20px;}',
      '#upcast-ctl .uc-hint b{color:#ff9a3c;}',
      '#upcast-panel{position:fixed;top:0;right:0;bottom:0;width:min(440px,44%);z-index:100003;box-sizing:border-box;background:linear-gradient(to left,rgba(6,8,12,.97) 0%,rgba(6,8,12,.9) 66%,rgba(6,8,12,0) 100%);color:#fff;font-family:' + FONT + ';opacity:0;visibility:hidden;transform:translateX(30px);transition:opacity .2s,transform .2s;display:flex;flex-direction:column;padding:52px 44px 40px;}',
      '#upcast-panel.on{opacity:1;visibility:visible;transform:none;}',
      '#upcast-panel .up-title{font-weight:800;font-size:27px;}',
      '#upcast-panel .up-sub{margin-top:7px;font-size:14px;color:rgba(255,255,255,.6);margin-bottom:22px;}',
      '#upcast-panel .up-list{flex:1 1 auto;min-height:0;display:flex;flex-direction:column;gap:9px;overflow-y:auto;overflow-x:hidden;padding:4px 4px 14px 10px;margin:0 -4px 0 -10px;scrollbar-width:none;}',
      '#upcast-panel .up-list::-webkit-scrollbar{display:none;}',
      '#upcast-panel .up-row{flex:none;display:flex;align-items:center;gap:14px;padding:13px 16px;border-radius:12px;background:rgba(255,255,255,.05);border:1px solid transparent;}',
      '#upcast-panel .up-row.focus{background:#fff;border-color:#fff;transform:translateX(-5px);box-shadow:0 12px 30px rgba(0,0,0,.55);}',
      '#upcast-panel .up-ck{flex:none;width:20px;text-align:center;font-weight:800;font-size:16px;color:#ffb347;}',
      '#upcast-panel .up-row.focus .up-ck{color:#c2410c;}',
      '#upcast-panel .up-body{flex:1;min-width:0;}',
      '#upcast-panel .up-lb{font-weight:700;font-size:17px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '#upcast-panel .up-row.focus .up-lb{color:#161616;}',
      '#upcast-panel .up-mt{margin-top:3px;font-size:13px;color:rgba(255,255,255,.6);white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '#upcast-panel .up-row.focus .up-mt{color:#454545;}',
      '#upcast-panel .up-hint{margin-top:20px;font-size:13px;color:rgba(255,255,255,.55);display:flex;gap:18px;}',
      '#upcast-panel .up-hint b{color:#ff9a3c;}',
      '#upcast-vol{position:fixed;right:7vw;top:50%;transform:translateY(-50%);z-index:100003;display:flex;flex-direction:column;align-items:center;gap:14px;padding:22px 18px;border-radius:16px;background:rgba(10,12,16,.9);border:1px solid rgba(255,255,255,.12);box-shadow:0 12px 40px rgba(0,0,0,.5);color:#fff;font-family:' + FONT + ';opacity:0;visibility:hidden;transition:opacity .15s;pointer-events:none;}',
      '#upcast-vol.on{opacity:1;visibility:visible;}',
      '#upcast-vol .uv-ic{font-size:24px;height:30px;line-height:30px;text-align:center;}',
      '#upcast-vol .uv-bar{position:relative;width:10px;height:220px;border-radius:6px;background:rgba(255,255,255,.2);}',
      '#upcast-vol .uv-fill{position:absolute;left:0;right:0;bottom:0;border-radius:6px;background:#fff;height:50%;}',
      '#upcast-vol .uv-fill.boost{background:linear-gradient(0deg,#ff7a18,#ffb347);box-shadow:0 0 12px rgba(255,122,24,.6);}',
      '#upcast-vol .uv-mark{position:absolute;left:-4px;right:-4px;top:50%;height:2px;background:rgba(255,255,255,.55);}',
      '#upcast-vol .uv-num{font:800 20px/1 monospace;min-width:56px;text-align:center;font-variant-numeric:tabular-nums;}',
      '#upcast-vol .uv-num.boost{color:#ffb347;}'
    ].join('');
    var style = document.createElement('style'); style.id = 'upcast-patch-style'; style.textContent = css; mount(document.head.appendChild(style));
    var style2 = document.createElement('style'); style2.id = 'upcast-browse-style'; style2.textContent = BROWSE_CSS(); mount(document.head.appendChild(style2));
  } catch (e) { send('patch-style', '' + e, 3000); }

  function isShown(el) { try { return !!el && el.offsetParent !== null && getComputedStyle(el).display !== 'none'; } catch (e) { return false; } }
  // The player is "active" (so we claim keys for the controls) when the <video>
  // is actually visible - true on the real receiver while casting, and in the
  // mock only while its player view shows the video.
  function playerActive() {
    try {
      var v = videoEl(); if (!v) return false; var cs = getComputedStyle(v);
      if (cs.visibility === 'hidden' || cs.display === 'none' || !v.offsetWidth || !v.offsetHeight) return false;
      // Visible, but only "active" when it actually holds playable media. On the
      // CDN receiver the <video> stays on screen while IDLE (no media loaded), so
      // a visibility-only check kept the browse UI hidden there - require media.
      return !v.error && (v.readyState >= 2 || (v.duration > 0 && !isNaN(v.duration)));
    } catch (e) { return false; }
  }
  // The mock plays its startup intro in a SEPARATE #intro-video (the real <video>
  // stays hidden), so playerActive() is false during it - without this the browse
  // overlay would cover the intro and a keypress would be double-handled (harness
  // skip + patch nav). Mock-only; the real TV's intro is cast media in the real
  // <video>, which playerActive() already catches.
  function introActive() {
    try {
      if (!MOCK) return false;
      var iv = document.querySelector('#intro-video'); if (!iv) return false;
      var cs = getComputedStyle(iv);
      return cs.visibility !== 'hidden' && cs.display !== 'none' && iv.offsetWidth > 0 && iv.offsetHeight > 0 && !iv.paused && !iv.ended;
    } catch (e) { return false; }
  }
  var flashEl, keyEl, ppEl;
  function flash(m, ms) { try { if (!flashEl) { flashEl = document.createElement('div'); flashEl.className = 'upcast-flash'; mount(document.body.appendChild(flashEl)); } flashEl.textContent = m; flashEl.classList.add('on'); clearTimeout(flashEl._t); flashEl._t = setTimeout(function () { flashEl.classList.remove('on'); }, ms || 1400); } catch (e) {} }
  // A longer notice the player page can raise (e.g. a title that cannot be played), shown on the
  // same toast as flash() but long enough to read.
  window.UPCAST_NOTICE = function (m, ms) { flash('' + m, ms || 7000); };
  // A big center play/pause icon that flashes once and fades (YouTube-style), the
  // only play/pause feedback (no persistent indicator at the top of the screen).
  function flashPP(justPlayed) { try { if (!ppEl) { ppEl = document.createElement('div'); ppEl.className = 'upcast-pp'; mount(document.body.appendChild(ppEl)); } ppEl.innerHTML = justPlayed ? '&#9654;' : '&#10073;&#10073;'; ppEl.classList.remove('on'); void ppEl.offsetWidth; ppEl.classList.add('on'); clearTimeout(ppEl._t); ppEl._t = setTimeout(function () { ppEl.classList.remove('on'); }, 640); } catch (e) {} }
  function showKey() {} // debug key bullet removed

  function fmt(s) { s = Math.max(0, s | 0); var h = (s / 3600) | 0, m = ((s / 60) | 0) % 60, x = s % 60; return (h ? h + ':' + (m < 10 ? '0' : '') : '') + m + ':' + (x < 10 ? '0' : '') + x; }

  // ---- track label helpers -------------------------------------------------
  var LANGS = { en: 'English', eng: 'English', es: 'Spanish', spa: 'Spanish', fr: 'French', fra: 'French', fre: 'French', de: 'German', deu: 'German', ger: 'German',
    it: 'Italian', ita: 'Italian', ja: 'Japanese', jpn: 'Japanese', ko: 'Korean', kor: 'Korean', zh: 'Chinese', zho: 'Chinese', chi: 'Chinese', ru: 'Russian', rus: 'Russian',
    pt: 'Portuguese', por: 'Portuguese', nl: 'Dutch', nld: 'Dutch', dut: 'Dutch', sv: 'Swedish', swe: 'Swedish', no: 'Norwegian', nor: 'Norwegian', da: 'Danish', dan: 'Danish',
    fi: 'Finnish', fin: 'Finnish', pl: 'Polish', pol: 'Polish', ar: 'Arabic', ara: 'Arabic', hi: 'Hindi', hin: 'Hindi', tr: 'Turkish', tur: 'Turkish', cs: 'Czech', ces: 'Czech',
    el: 'Greek', ell: 'Greek', gre: 'Greek', he: 'Hebrew', heb: 'Hebrew', th: 'Thai', tha: 'Thai', uk: 'Ukrainian', ukr: 'Ukrainian', hu: 'Hungarian', hun: 'Hungarian', ro: 'Romanian', ron: 'Romanian', rum: 'Romanian',
    bul: 'Bulgarian', cze: 'Czech', est: 'Estonian', hrv: 'Croatian', ice: 'Icelandic', isl: 'Icelandic', lit: 'Lithuanian', lav: 'Latvian', mac: 'Macedonian', slv: 'Slovenian', srp: 'Serbian', slo: 'Slovak', slk: 'Slovak' };
  function langName(c) { if (!c) return ''; c = ('' + c).toLowerCase(); return LANGS[c] || c.toUpperCase(); }
  function chLabel(n) { return n === 1 ? 'Mono' : n === 2 ? 'Stereo' : n === 6 ? '5.1' : n === 8 ? '7.1' : (n ? n + 'ch' : ''); }
  function subLabel(r) { return r.title || langName(r.language) || (r.source === 'sidecar' ? 'External subtitles' : 'Subtitles'); }
  function subMeta(r) { return [langName(r.language), ('' + (r.codec || '')).toUpperCase(), r.source].filter(Boolean).join(' · '); }
  function audLabel(r) { return r.title || langName(r.language) || 'Audio track'; }
  function audMeta(r) { return [langName(r.language), chLabel(r.channels), ('' + (r.codec || '')).toUpperCase()].filter(Boolean).join(' · '); }
  function esc(s) { return ('' + s).replace(/[&<>"]/g, function (c) { return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]; }); }

  // Track lists: the base publishes them on window.UPCAST_MEDIA; otherwise the
  // live cast session answers /track-list. Cached per media name.
  var TRACKS = { name: null, subtitle: [], audio: [] };
  function refreshTracks(cb) {
    var m = media();
    if (m && (m.subtitle || m.audio)) { TRACKS = { name: mediaName(), subtitle: m.subtitle || [], audio: m.audio || [] }; if (cb) cb(); return; }
    try {
      fetch(BASE + '/track-list?' + AUTH).then(function (r) { return r.json(); }).then(function (j) {
        TRACKS = { name: mediaName(), subtitle: (j && j.subtitle) || [], audio: (j && j.audio) || [] };
        if (cb) cb();
      }).catch(function () { TRACKS = { name: mediaName(), subtitle: [], audio: [] }; if (cb) cb(); });
    } catch (e) { if (cb) cb(); }
  }
  function defaultAudioIdx() { var a = TRACKS.audio || []; for (var i = 0; i < a.length; i++) if (a[i].default || a[i].selected) return i; return a.length ? 0 : -1; }

  // ---- selection state (the patch owns it; the base follows via beacons) ----
  var SEL = { subIdx: -1, audIdx: -1, vol: 100 };   // subIdx -1 = Off
  var lastSrc = '';   // last <video> source, to reset SEL on a title change even when the base publishes no media name (the real TV)
  // Default-subtitle preference (Settings): when on, auto-enable subtitles on each new title,
  // preferring subLang (else the first track). Persisted per device.
  var subDefault = (function () { try { return localStorage.getItem('upcast.subDefault') === '1'; } catch (e) { return false; } })();
  var subLang = (function () { try { return localStorage.getItem('upcast.subLang') || 'en'; } catch (e) { return 'en'; } })();
  var subDefaultDone = false;   // subtitle decision applied once per title (series pref or global default)
  var audPrefDone = false;      // per-series audio decision applied once per title
  var boostPrefDone = false;    // per-series volume-boost decision applied once per title
  var SUB_LANGS = ['en', 'es', 'fr', 'de', 'it', 'pt', 'nl', 'sv', 'no', 'da', 'fi', 'pl', 'ru', 'uk', 'cs', 'el', 'tr', 'ar', 'he', 'hi', 'th', 'ja', 'ko', 'zh', 'hu', 'ro'];
  function setSubDefault(v) { subDefault = !!v; try { localStorage.setItem('upcast.subDefault', subDefault ? '1' : '0'); } catch (e) {} }
  function setSubLang(c) { subLang = c || 'en'; try { localStorage.setItem('upcast.subLang', subLang); } catch (e) {} }
  // Audio language (Settings): 'orig' plays each file's own first track. A track picked by hand is
  // kept for its series and wins over this. The page asks for it with every title it loads, so the
  // right track plays from the start.
  var audLang = (function () { try { return localStorage.getItem('upcast.audLang') || 'en'; } catch (e) { return 'en'; } })();
  function setAudLang(c) { audLang = c; try { localStorage.setItem('upcast.audLang', c); } catch (e) {} }
  function cycleAudLang(dir) { var all = SUB_LANGS.concat('orig'), i = Math.max(0, all.indexOf(audLang)); setAudLang(all[(i + (dir < 0 ? -1 : 1) + all.length) % all.length]); }
  function audLangLabel() { return audLang === 'orig' ? 'Original' : langName(audLang); }
  window.UPCAST_AUDIO_LANG = function (id) {
    var p = seriesGet('audv2', id);
    return (p && p.lang) || audLang;
  };
  function cycleSubLang(dir) { var i = SUB_LANGS.indexOf(subLang); if (i < 0) i = 0; i = (i + (dir < 0 ? -1 : 1) + SUB_LANGS.length) % SUB_LANGS.length; setSubLang(SUB_LANGS[i]); }

  // ---- per-series track memory (subtitles + audio) -------------------------
  // The subtitle on/off + language and the audio-track choice PERSIST per series,
  // not system-wide. Keyed by the media's PARENT FOLDER, which every episode
  // of a series shares (more reliable than a parsed title). Stored as JSON in
  // localStorage under 'upcast.series.<hash>.subv2' / '.audv2'. A per-series pref
  // OVERRIDES the global 'Subtitles by default'; that global default applies only to
  // a series that has no stored subtitle pref.
  var SERIES_NS = 'upcast.series.';
  function hashKey(s) { s = '' + s; var h = 5381, i = s.length; while (i) { h = (h * 33) ^ s.charCodeAt(--i); } return (h >>> 0).toString(36); }
  function curMediaId() { var id = ''; try { id = cafMediaId() || ''; } catch (e) {} return id || pickId || ''; }
  function seriesKeyFor(id) { id = '' + (id || ''); if (!isRealPath(id)) return ''; var p = id.split(/[\\/]/); p.pop(); return p.join('/'); }
  function seriesBase(id) { var k = seriesKeyFor(id || curMediaId()); return k ? (SERIES_NS + hashKey(k)) : ''; }
  function seriesGet(kind, id) { var b = seriesBase(id); if (!b) return null; try { var v = localStorage.getItem(b + '.' + kind); return v ? JSON.parse(v) : null; } catch (e) { return null; } }
  function seriesHasPref() { var b = seriesBase(); if (!b) return false; try { return !!(localStorage.getItem(b + '.subv2') || localStorage.getItem(b + '.audv2')); } catch (e) { return false; } }
  function rememberSeriesSub(idx) {
    var b = seriesBase(); if (!b) return; var val;
    if (idx < 0) val = { off: true };
    else { var r = (TRACKS.subtitle || [])[idx] || {}; val = { off: false, lang: (r.language || ''), label: (r.title || langName(r.language) || ''), idx: idx }; }
    try { localStorage.setItem(b + '.subv2', JSON.stringify(val)); } catch (e) {}
  }
  function rememberSeriesAud(idx) {
    var b = seriesBase(); if (!b) return; var r = (TRACKS.audio || [])[idx] || {};
    try { localStorage.setItem(b + '.audv2', JSON.stringify({ lang: (r.language || ''), label: (r.title || langName(r.language) || ''), idx: idx })); } catch (e) {}
  }
  // The track to use in a language: the one with this label, else the first that is the whole thing
  // (not a commentary, not subtitles for the foreign lines only), else the first; -1 when none is in
  // it. The server picks the audio by the same rule (localhls Plan.AudioStreamIn).
  function inLang(tracks, lang, label) {
    var want = langName(lang), spare = -1, first = -1;
    for (var i = 0; i < tracks.length; i++) {
      var r = tracks[i]; if (!r.language || langName(r.language) !== want) continue;
      if (label && r.title === label) return i;
      if (spare < 0) spare = i;
      if (first < 0 && !/forced|comment|descri|isolated|karaoke/i.test(r.title || '')) first = i;
    }
    return first >= 0 ? first : spare;
  }
  // Closest-match a stored pref onto THIS file's track list: language first (via
  // langName so en/eng/english resolve equal), then an exact label, then the same
  // index if still in range, else -1 (the caller falls back to first track / off).
  function matchTrackIdx(tracks, pref) {
    if (!tracks || !tracks.length || !pref) return -1;
    var i;
    if (pref.lang) { i = inLang(tracks, pref.lang, pref.label); if (i >= 0) return i; }
    if (pref.label) { var wl = ('' + pref.label).toLowerCase(); for (i = 0; i < tracks.length; i++) { var lb = ('' + (tracks[i].title || tracks[i].language || '')).toLowerCase(); if (lb && lb === wl) return i; } }
    if (typeof pref.idx === 'number' && pref.idx >= 0 && pref.idx < tracks.length) return pref.idx;
    return -1;
  }
  // Apply the per-series SUBTITLE pref for the just-loaded title. Returns true if a
  // pref existed (so the global default is skipped), false to fall through to it.
  function applySeriesSubPref() {
    if (subDefaultDone) return true;
    var p = seriesGet('subv2'); if (!p) return false;
    subDefaultDone = true;   // this series decides its own subtitles; do not also run the global default
    if (p.off) { if (SEL.subIdx !== -1) selectSub(-1); return true; }
    var subs = TRACKS.subtitle || []; if (!subs.length) return true;
    var idx = matchTrackIdx(subs, p); if (idx < 0) idx = 0;   // pref says on but no language/index match: first track (still ON)
    if (idx !== SEL.subIdx) selectSub(idx);
    return true;
  }
  function applySeriesAudPref() {
    if (audPrefDone) return; audPrefDone = true;
    var p = seriesGet('audv2'); if (!p) return;
    var a = TRACKS.audio || []; if (!a.length) return;
    var idx = matchTrackIdx(a, p); if (idx < 0) return;   // no reasonable match: leave the file's default audio
    if (idx !== SEL.audIdx) selectAud(idx);
  }
  // Per-series VOLUME BOOST (>100%): the loudness lift persists across a series' episodes, like the
  // subtitle/audio prefs. Stored as the UI percentage under '.boostv1'; 100% (no boost)
  // removes the key. Re-applied by re-beaconing the volume, which the base routes to the server gain
  // transcode (a boost cannot ride a direct-play stream). Series-specific, never system-wide.
  function rememberSeriesBoost(pct) {
    var b = seriesBase(); if (!b) return;
    try { if (pct > 100) localStorage.setItem(b + '.boostv1', JSON.stringify({ vol: pct })); else localStorage.removeItem(b + '.boostv1'); } catch (e) {}
  }
  function applySeriesBoostPref() {
    if (boostPrefDone) return; boostPrefDone = true;
    var p = seriesGet('boostv1'); if (!p || !(p.vol > 100)) return;
    setVolPct(p.vol);   // re-beacon the boost; the base (gain reset per title) switches to the gain transcode
  }
  // On a new title: apply the per-series audio pref, then the per-series subtitle
  // pref (which overrides the global default), else the global 'Subtitles by default'.
  function applyTrackPrefs() { applySeriesAudPref(); if (!applySeriesSubPref()) applyDefaultSub(); }

  // ---- control overlay -----------------------------------------------------
  var ZONE_SCRUB = 0, ZONE_OPTS = 1;
  var UI = { ctlOn: false, zone: ZONE_SCRUB, opt: 0, hideT: null, panel: null, panelFocus: 0, panelItems: [], volOpen: false, volT: null, scrubT: null, scrubCommitT: null };
  // Play/pause is the FIRST control on the opts row; the progress bar sits on its
  // own row below (uc-row). Left/Right in the opts zone steps across pp + options.
  var OPTS = [{ id: 'pp' }, { id: 'cc' }, { id: 'audio' }, { id: 'hd' }, { id: 'vol' }, { id: 'next' }];
  // Quality options for the HD control. Auto (maxh -1) plays the adaptive ladder: the
  // player moves between the original and lighter renditions by itself as the connection
  // allows. maxh 0 = the source only (Original / "HD"), else a fixed cap the local HLS
  // honors (?maxh, propagated into every segment). The base (window.UPCAST_SET_QUALITY)
  // re-requests the stream at that choice, keeping the position.
  var QUALS = [{ label: 'Auto', maxh: -1 }, { label: 'HD', maxh: 0 }, { label: '720p', maxh: 720 }, { label: '480p', maxh: 480 }, { label: '360p', maxh: 360 }, { label: '240p', maxh: 240 }];
  function curMaxH() { var m = media(); return (m && +m.maxh) || 0; }
  // Auto shows the rendition the player is on right now ("Auto 480p").
  function qualityLabel() { var h = curMaxH(); if (h < 0) { var m = media(), lh = m && +m.lvlH; return lh ? ('Auto ' + lh + 'p') : 'Auto'; } return h ? (h + 'p') : 'HD'; }
  // Default quality (Settings): the quality a title STARTS at. Persisted per device and
  // applied by adding &maxh= to the /load-media beacon, so the base sets RX.maxh before the
  // first request (no re-load). Auto is the default; the key moved from upcast.maxDefault so every device,
  // including one set to a fixed quality before Auto existed, starts on Auto once.
  var maxDefault = (function () { try { var v = localStorage.getItem('upcast.maxDefault2'); if (v == null) return -1; v = parseInt(v, 10); return isNaN(v) ? -1 : v; } catch (e) { return -1; } })();
  function setMaxDefault(h) { maxDefault = h | 0; try { localStorage.setItem('upcast.maxDefault2', String(maxDefault)); } catch (e) {} }
  function maxDefaultLabel() { for (var i = 0; i < QUALS.length; i++) if (QUALS[i].maxh === maxDefault) return QUALS[i].label; return maxDefault < 0 ? 'Auto' : maxDefault ? (maxDefault + 'p') : 'HD'; }
  function cycleMaxDefault(dir) { var i = 0; for (var k = 0; k < QUALS.length; k++) if (QUALS[k].maxh === maxDefault) { i = k; break; } i = (i + (dir < 0 ? -1 : 1) + QUALS.length) % QUALS.length; setMaxDefault(QUALS[i].maxh); }
  // Next-episode only makes sense for a series; hide it on a movie (no SxxExx /
  // "episode" in the name/title). HD only when the base can switch quality (the app;
  // a real cast receiver has no window.UPCAST_SET_QUALITY, so hide it there).
  function currentIsEpisode() {
    var s = mediaName() + ' ' + mediaTitle();
    if (/s\d{1,2}\s*[._ x-]?\s*e\d{1,3}/i.test(s) || /\bepisode\b/i.test(s)) return true;
    // Real TV cast: the base publishes no window.UPCAST_MEDIA and document.title is generic
    // ("Upcast Mock Receiver"), so the title regex misses and the in-player Next control
    // wrongly hid on a series. Fall back to the library: PATH_META carries a series ONLY for
    // a show episode (a movie has none), so a non-empty series means "this is an episode".
    try { var m = PATH_META[curMediaId()]; if (m && m.series) return true; } catch (e) {}
    return false;
  }
  function opts() {
    var list = OPTS.filter(function (o) { return o.id !== 'hd' || !!window.UPCAST_SET_QUALITY; });
    return currentIsEpisode() ? list : list.filter(function (o) { return o.id !== 'next'; });
  }
  var ctlEl;
  function ctl() {
    if (ctlEl) return ctlEl;
    ctlEl = document.createElement('div'); ctlEl.id = 'upcast-ctl';
    ctlEl.innerHTML = '<div class="uc-title" id="uc-title"></div>' +
      '<div class="uc-row"><span class="uc-t" id="uc-cur">0:00</span>' +
      '<div class="uc-bar" id="uc-bar"><div class="uc-buf" id="uc-buf"></div><div class="uc-fill" id="uc-fill"></div><div class="uc-knob" id="uc-knob"></div>' +
      '<div class="uc-thumb" id="uc-thumb"><div class="uc-thumb-img" id="uc-thumb-img"></div><div class="uc-thumb-t" id="uc-thumb-t">0:00</div><div class="uc-thumb-hint"><b>OK</b> seek &middot; <b>Back</b> cancel</div></div></div>' +
      '<span class="uc-t" id="uc-dur">0:00</span></div>' +
      '<div class="uc-opts" id="uc-opts"></div>' +
      '<div class="uc-hint"><span><b>&#9660;</b> options</span><span><b>&#9664;&#9654;</b> scrub</span><span><b>OK</b> play/pause</span><span><b>&#9650;</b> hide</span><span><b>Back</b> title</span></div>';
    mount(document.body.appendChild(ctlEl));
    return ctlEl;
  }
  // Proper video-player icons (SVG, currentColor) instead of stray unicode glyphs, so
  // the control row reads like a media player, not a web page. Material-style paths.
  var ICONS = {
    play: 'M8 5v14l11-7z',
    pause: 'M6 19h4V5H6v14zm8-14v14h4V5h-4z',
    next: 'M6 18l8.5-6L6 6v12zM16 6v12h2V6h-2z',
    shuffle: 'M10.59 9.17 5.41 4 4 5.41l5.17 5.17 1.42-1.41zM14.5 4l2.04 2.04L4 18.59 5.41 20 17.96 7.46 20 9.5V4h-5.5zm.33 9.41-1.41 1.41 3.13 3.13L14.5 20H20v-5.5l-2.04 2.04-3.13-3.13z',
    cc: 'M20 4H4c-1.1 0-2 .9-2 2v12c0 1.1.9 2 2 2h16c1.1 0 2-.9 2-2V6c0-1.1-.9-2-2-2zM4 12h4v2H4v-2zm10 6H4v-2h10v2zm6 0h-4v-2h4v2zm0-4H10v-2h10v2z',
    audio: 'M12 3v10.55c-.59-.34-1.27-.55-2-.55-2.21 0-4 1.79-4 4s1.79 4 4 4 4-1.79 4-4V7h4V3h-6z',
    vol: 'M3 9v6h4l5 5V4L7 9H3zm13.5 3c0-1.77-1.02-3.29-2.5-4.03v8.05c1.48-.73 2.5-2.25 2.5-4.02zM14 3.23v2.06c2.89.86 5 3.54 5 6.71s-2.11 5.85-5 6.71v2.06c4.01-.91 7-4.49 7-8.77s-2.99-7.86-7-8.77z',
    mute: 'M4.34 2.93 2.93 4.34 7.29 8.7 7 9H3v6h4l5 5v-6.59l4.18 4.18c-.65.49-1.38.88-2.18 1.11v2.06a8.9 8.9 0 0 0 3.61-1.75l2.05 2.05 1.41-1.41L4.34 2.93zM19 12c0 .82-.15 1.61-.41 2.34l1.53 1.53A8.9 8.9 0 0 0 21 12c0-4.28-2.99-7.86-7-8.77v2.06c2.89.86 5 3.54 5 6.71zm-7-8-1.88 1.88L12 7.76z'
  };
  function svgIcon(n) { return '<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="' + (ICONS[n] || '') + '"/></svg>'; }
  // Icon-only controls (no text labels): the row reads like a video player, not a
  // web page. The only glyph-labels are CC (the caption icon) and HD (the quality
  // level, "HD"/"480p" - a number). The volume % lives in the vertical popup.
  function optHTML(id) {
    if (id === 'pp') { var pd = isPaused(); return '<span class="i">' + svgIcon(pd ? 'play' : 'pause') + '</span>'; }
    if (id === 'cc') return '<span class="uc-hd">CC</span>'; // literal CC label, not the caption icon
    if (id === 'audio') return '<span class="i">' + svgIcon('audio') + '</span>';
    if (id === 'hd') return '<span class="uc-hd">' + esc(qualityLabel()) + '</span>';
    if (id === 'vol') return '<span class="i">' + svgIcon(SEL.vol <= 0 ? 'mute' : 'vol') + '</span>';
    if (id === 'next') return '<span class="i">' + svgIcon('next') + '</span>';
    return id;
  }
  function renderOpts() {
    var c = ctl();
    var bar = c.querySelector('#uc-bar'); if (bar) bar.classList.toggle('focus', UI.ctlOn && UI.zone === ZONE_SCRUB);
    var host = c.querySelector('#uc-opts'); if (!host) return; host.innerHTML = '';
    opts().forEach(function (b, i) {
      var el = document.createElement('div');
      var active = (b.id === 'cc' && SEL.subIdx >= 0) || (b.id === 'vol' && SEL.vol > 100) || (b.id === 'hd' && curMaxH() > 0);
      el.className = 'uc-btn' + (b.id === 'pp' ? ' uc-pp' : '') + (UI.zone === ZONE_OPTS && UI.opt === i ? ' focus' : '') + (active ? ' act' : '');
      el.innerHTML = optHTML(b.id);
      host.appendChild(el);
    });
  }
  function ctlUpdate() {
    try {
      var v = videoEl(), c = ctl();
      c.querySelector('#uc-title').textContent = mediaTitle();
      if (v && v.duration) {
        c.querySelector('#uc-dur').textContent = fmt(v.duration);
        try { var b = v.buffered; if (b && b.length) c.querySelector('#uc-buf').style.width = (100 * b.end(b.length - 1) / v.duration) + '%'; } catch (e) {}
        if (UI.scrubT == null) { // not scrubbing: reflect the real playhead
          var pct = 100 * v.currentTime / v.duration;
          c.querySelector('#uc-cur').textContent = fmt(v.currentTime);
          c.querySelector('#uc-fill').style.width = pct + '%';
          var knob = c.querySelector('#uc-knob'); if (knob) knob.style.left = pct + '%';
        }
      }
      renderOpts();
    } catch (e) {}
  }
  function scheduleHide() { clearTimeout(UI.hideT); var v = videoEl(); if (UI.ctlOn && v && !v.paused && UI.scrubT == null) UI.hideT = setTimeout(function () { var vv = videoEl(); if (vv && !vv.paused && !panelOpen() && !UI.volOpen && UI.scrubT == null) ctlShow(false); }, 4500); }
  function ctlShow(on) {
    var c = ctl(); UI.ctlOn = on !== false;
    if (UI.ctlOn) { ctlUpdate(); c.classList.add('on'); scheduleHide(); }
    else { if (UI.scrubT != null) cancelScrub(); c.classList.remove('on'); UI.zone = ZONE_OPTS; UI.opt = 0; clearTimeout(UI.hideT); } // hiding cancels a pending scrub (only OK commits); reopen on the first option
  }
  function ctlHide() { ctlShow(false); }

  // ---- selection panel (Subtitles / Audio) ---------------------------------
  var panelEl;
  function panel() {
    if (panelEl) return panelEl;
    panelEl = document.createElement('div'); panelEl.id = 'upcast-panel';
    panelEl.innerHTML = '<div class="up-title" id="up-title"></div><div class="up-sub" id="up-sub"></div>' +
      '<div class="up-list" id="up-list"></div>' +
      '<div class="up-hint"><span><b>&#9650;&#9660;</b> choose</span><span><b>OK</b> select</span><span><b>Back</b> close</span></div>';
    mount(document.body.appendChild(panelEl));
    return panelEl;
  }
  function openPanel(kind) {
    refreshTracks(function () {
      UI.panel = kind; UI.panelFocus = 0; var items = [], i;
      if (kind === 'cc') {
        items.push({ off: true });
        (TRACKS.subtitle || []).forEach(function (r, idx) { items.push({ row: r, idx: idx }); });
        for (i = 0; i < items.length; i++) { var isoff = items[i].off; if ((isoff && SEL.subIdx < 0) || (!isoff && items[i].idx === SEL.subIdx)) { UI.panelFocus = i; break; } }
        panel().querySelector('#up-title').textContent = 'Subtitles';
        var ns = items.length - 1;
        panel().querySelector('#up-sub').textContent = ns ? (ns + ' track' + (ns > 1 ? 's' : '') + ' in this file') : 'No subtitle tracks in this file';
      } else if (kind === 'hd') {
        QUALS.forEach(function (q, idx) { items.push({ q: q, idx: idx }); });
        var cm = curMaxH();
        for (i = 0; i < items.length; i++) { if (items[i].q.maxh === cm) { UI.panelFocus = i; break; } }
        panel().querySelector('#up-title').textContent = 'Quality';
        panel().querySelector('#up-sub').textContent = 'Video resolution';
      } else {
        (TRACKS.audio || []).forEach(function (r, idx) { items.push({ row: r, idx: idx }); });
        if (!items.length) items.push({ none: true });
        for (i = 0; i < items.length; i++) { if (!items[i].none && items[i].idx === SEL.audIdx) { UI.panelFocus = i; break; } }
        panel().querySelector('#up-title').textContent = 'Audio';
        var na = items.length && !items[0].none ? items.length : 1;
        panel().querySelector('#up-sub').textContent = na > 1 ? (na + ' tracks in this file') : 'Single audio track';
      }
      UI.panelItems = items; renderPanel(); panel().classList.add('on'); clearTimeout(UI.hideT);
      var ul = panel().querySelector('#up-list'); if (ul) ul.scrollTop = 0; panelReveal();
    });
  }
  function panelSelected(it) {
    if (UI.panel === 'cc') return it.off ? SEL.subIdx < 0 : it.idx === SEL.subIdx;
    if (UI.panel === 'hd') return it.q.maxh === curMaxH();
    return it.none ? true : it.idx === SEL.audIdx;
  }
  function renderPanel() {
    var list = panel().querySelector('#up-list'); if (!list) return; list.innerHTML = '';
    UI.panelItems.forEach(function (it, i) {
      var row = document.createElement('div'); row.className = 'up-row' + (i === UI.panelFocus ? ' focus' : '');
      var sel = panelSelected(it);
      var label = UI.panel === 'cc' ? (it.off ? 'Off' : subLabel(it.row)) : UI.panel === 'hd' ? it.q.label : (it.none ? 'Default' : audLabel(it.row));
      var meta = UI.panel === 'cc' ? (it.off ? '' : subMeta(it.row)) : UI.panel === 'hd' ? (it.q.maxh ? ('up to ' + it.q.maxh + 'p') : 'Original resolution') : (it.none ? '' : audMeta(it.row));
      row.innerHTML = '<div class="up-ck">' + (sel ? '&#9679;' : '') + '</div><div class="up-body"><div class="up-lb">' + esc(label) + '</div>' +
        (meta ? ('<div class="up-mt">' + esc(meta) + '</div>') : '') + '</div>';
      list.appendChild(row);
    });
  }
  // Keep the focused row inside the list's scroll box (a long subtitle list
  // runs past the bottom of the screen; the remote can only move focus).
  // One row of context is kept above/below so the next choice is visible.
  function panelReveal() {
    var list = panelEl && panelEl.querySelector('#up-list'); if (!list) return;
    var row = list.children[UI.panelFocus]; if (!row) return;
    var top = row.offsetTop - list.offsetTop, h = row.offsetHeight, pad = h + 9;
    if (top - pad < list.scrollTop) list.scrollTop = Math.max(0, top - pad);
    else if (top + h + pad > list.scrollTop + list.clientHeight) list.scrollTop = top + h + pad - list.clientHeight;
  }
  function panelMove(d) {
    if (!UI.panelItems.length) return; var n = UI.panelFocus + d; if (n < 0) n = 0; if (n >= UI.panelItems.length) n = UI.panelItems.length - 1;
    if (n === UI.panelFocus) return;
    var list = panelEl && panelEl.querySelector('#up-list');
    if (list && list.children[n]) { var old = list.children[UI.panelFocus]; if (old) old.classList.remove('focus'); list.children[n].classList.add('focus'); UI.panelFocus = n; }
    else { UI.panelFocus = n; renderPanel(); }
    panelReveal();
  }
  function panelChoose() {
    var it = UI.panelItems[UI.panelFocus];
    if (it) {
      if (UI.panel === 'cc') { var si = it.off ? -1 : it.idx; selectSub(si); rememberSeriesSub(si); }   // remember the choice for THIS series
      else if (UI.panel === 'hd') selectQuality(it.q.maxh);
      else if (!it.none) { selectAud(it.idx); rememberSeriesAud(it.idx); }   // remember the audio track for THIS series
    }
    closePanel();
  }
  function closePanel() { var was = !!UI.panel; UI.panel = null; if (panelEl) panelEl.classList.remove('on'); if (was) { UI.zone = ZONE_OPTS; UI.opt = 0; ctlShow(true); } }
  function panelOpen() { return !!UI.panel; }

  // ---- volume / boost ------------------------------------------------------
  function volShow() {
    var el = volEl(); var pct = SEL.vol, boost = pct > 100;
    el.querySelector('.uv-fill').style.height = (pct / 2) + '%'; el.querySelector('.uv-fill').classList.toggle('boost', boost);
    el.querySelector('.uv-ic').innerHTML = (pct <= 0 ? '&#128263;' : (boost ? '&#128293;' : '&#128266;'));
    var num = el.querySelector('.uv-num'); num.textContent = pct + '%'; num.classList.toggle('boost', boost);
    el.classList.add('on'); clearTimeout(UI.volT);
    UI.volT = setTimeout(function () { el.classList.remove('on'); UI.volOpen = false; }, UI.volOpen ? 2600 : 1600);
  }
  var volElRef;
  function volEl() {
    if (volElRef) return volElRef;
    volElRef = document.createElement('div'); volElRef.id = 'upcast-vol';
    volElRef.innerHTML = '<span class="uv-ic">&#128266;</span><div class="uv-bar"><div class="uv-fill"></div><div class="uv-mark"></div></div><span class="uv-num">100%</span>';
    mount(document.body.appendChild(volElRef));
    return volElRef;
  }
  function setVolPct(pct) {
    pct = Math.max(0, Math.min(200, Math.round(pct)));
    SEL.vol = pct;
    act('/volume?level=' + (Math.min(100, pct) / 100).toFixed(3));
    act('/audio-boost?gain=' + (pct > 100 ? (pct / 100) : 1).toFixed(3));
    volShow(); renderOpts();
  }
  function volBump(d) { setVolPct(SEL.vol + d); rememberSeriesBoost(SEL.vol); }   // a deliberate volume gesture persists the boost for THIS series
  // HD/quality: ask the base to re-request the transcode at the chosen height,
  // keeping position; the label + active tint follow window.UPCAST_MEDIA.maxh.
  function selectQuality(maxh) {
    try { if (window.UPCAST_SET_QUALITY) window.UPCAST_SET_QUALITY(maxh); } catch (e) {}
    setTimeout(renderOpts, 60); // no pill: the HD label + the loading screen show the change
  }

  // ---- control actions (beacons to the base) -------------------------------
  // Play/pause state is the <video> element's own .paused: the receiver's MediaManager
  // drives that element, so once we stop bypassing the MediaManager (see playpause) it
  // is the single source of truth again on a real cast, and it is the player on the APK.
  function isPaused() { var v = videoEl(); return !v || v.paused; }
  // On a REAL cast, route play/pause through the SERVER's standard Cast PLAY/PAUSE
  // (keystone /play + /pause -> media.go {"type":"PLAY"/"PAUSE"} on the media
  // namespace) - the SAME channel the phone uses - so the receiver's MediaManager and
  // EVERY sender stay in ONE state. Toggling the raw <video> here (the old code)
  // bypassed the MediaManager, so its state and the element diverged: play/pause
  // desynced and a resume took several presses on the remote AND the phone to line up.
  // These beacons reach the server exactly like /seek already does. On the mock/APK
  // (window.UPCAST_MOCK) there is no cast session and THIS is the player, so toggle it.
  //
  function playpause() {
    var paused = isPaused();
    if (MOCK) { var v = videoEl(); if (v) { try { if (v.paused) v.play(); else v.pause(); } catch (e) {} } }
    else { act(paused ? '/play' : '/pause'); reportProgress(true); }   // save the position at the pause/resume boundary
    flashPP(paused);
    setTimeout(renderOpts, 350);
  }
  function seekBy(d) { var v = videoEl(); if (v && v.duration) { var t = Math.max(0, Math.min(v.duration - 1, v.currentTime + d)); act('/seek?seconds=' + t.toFixed(1)); } }
  // ---- scrubbing: select the progress bar, step it, overlay a frame, commit ---
  var SCRUB_STEP = 10; // seconds per Left/Right step
  var thumbFetchT = null, lastThumbBucket = -1;
  function scrubStep(dir) {
    var v = videoEl(); if (!v || !v.duration) return;
    if (!UI.ctlOn) ctlShow(true);
    UI.zone = ZONE_SCRUB;
    if (UI.scrubT == null) UI.scrubT = v.currentTime;
    UI.scrubT = Math.max(0, Math.min(v.duration - 1, UI.scrubT + dir * SCRUB_STEP));
    paintScrub();
    // Confirm-to-seek: do NOT auto-commit. The preview shows the target frame; we wait
    // for OK to seek there, and Back/Up cancels. No auto-hide while deciding.
    renderOpts();
  }
  function paintScrub() {
    var v = videoEl(), c = ctl(); if (!v || !v.duration || UI.scrubT == null) return;
    var pct = UI.scrubT / v.duration;
    c.querySelector('#uc-fill').style.width = (100 * pct) + '%';
    var knob = c.querySelector('#uc-knob'); if (knob) knob.style.left = (100 * pct) + '%';
    c.querySelector('#uc-cur').textContent = fmt(UI.scrubT);
    showThumb(pct, UI.scrubT);
  }
  function commitScrub() {
    if (UI.scrubT == null) return;
    clearTimeout(UI.scrubCommitT);
    act('/seek?seconds=' + UI.scrubT.toFixed(1)); // OK confirmed the move; the bar/time/thumb already showed the target
    UI.scrubT = null; hideThumb();
  }
  // Cancel a pending scrub WITHOUT seeking: drop the target, hide the preview, snap the
  // bar back to the real playhead (ctlUpdate repaints from currentTime).
  function cancelScrub() {
    if (UI.scrubT == null) return;
    clearTimeout(UI.scrubCommitT);
    UI.scrubT = null; hideThumb(); ctlUpdate();
  }
  function showThumb(pct, t) {
    var th = ctl().querySelector('#uc-thumb'); if (!th) return;
    th.querySelector('#uc-thumb-t').textContent = fmt(t);
    th.style.left = Math.max(7, Math.min(93, 100 * pct)) + '%';
    th.classList.add('on');
    // Frame from the base's own file; skipped when the basename is unknown (a real
    // cast TV publishes no media name) or a demo clip. Debounced + bucketed so rapid
    // stepping coalesces into ~one ffmpeg screenshot per settle. Loaded straight onto
    // the element background - a real CSS fetch - because new Image() is SWALLOWED by
    // the mock/APK's window.Image beacon-shim (its .src setter routes to onBeacon and
    // never hits the network), which is why the preview was blank on the sideloaded
    // app. The CSS engine keeps the previous frame painted until the new one decodes,
    // so stepping does not flash blank.
    var name = mediaName() || srcBasename(); if (!name || name.indexOf('mock:') === 0) return;
    // Bucket by the TARGET SECOND, not a fixed 250 divisions of the whole file: at
    // pct*250 a 60-min episode buckets at ~14s and a 2-hr movie at ~29s, so a 10s
    // step often lands in the SAME bucket and the frame never refreshed - the
    // preview lagged the bar and felt like a coarse ~15s jump. One frame per
    // second means every 10s SCRUB_STEP fetches the exact frame at that position,
    // and scrubbing back to a spot reuses the browser-cached URL. We also send the
    // absolute second (the client knows it) so the server skips its per-call
    // ffprobe duration probe - one fewer process spawn per preview.
    var bucket = Math.round(t);
    if (bucket === lastThumbBucket) return;
    clearTimeout(thumbFetchT);
    thumbFetchT = setTimeout(function () {
      lastThumbBucket = bucket;
      if (UI.scrubT == null) return;
      var el = ctl().querySelector('#uc-thumb-img'); if (!el) return;
      el.style.backgroundImage = 'url("' + hostOf(curMediaId()).base + '/local-screenshot?name=' + encodeURIComponent(name) + '&sec=' + bucket + '&' + AUTH + '")';
    }, 140);
  }
  function hideThumb() { var th = ctl().querySelector('#uc-thumb'); if (th) th.classList.remove('on'); lastThumbBucket = -1; clearTimeout(thumbFetchT); }
  function nextEp() { act('/next-now'); } // no pill: the next episode loads (loading screen shows it)
  function stopToBrowse() { UI.panel = null; if (panelEl) panelEl.classList.remove('on'); ctlHide(); if (volElRef) volElRef.classList.remove('on'); reportProgress(true); pickId = ''; act('/stop'); } // report the final position before stopping, then return to browse
  function selectSub(idx) {
    SEL.subIdx = idx;
    // no 'Subtitles' pill over the picture: the CC panel row already shows the
    // selected track with a check, and the CC option reads 'Subtitles On/Off'
    if (idx < 0) { act('/select-subtitle?identifier=off'); }
    else { act('/select-subtitle?index=' + idx); }
    renderOpts();
  }
  // Auto-select the preferred subtitle for a new title when 'Subtitles by default' is on. Prefers
  // subLang (matched via langName so en/eng etc. resolve the same), else the first track so the
  // toggle still means "subtitles on". Runs once per title (subDefaultDone).
  function preferredSubIdx() {
    var subs = TRACKS.subtitle || []; if (!subs.length) return -1;
    var i = inLang(subs, subLang);
    return i >= 0 ? i : 0; // preferred language absent: first track (subtitles still ON per the toggle)
  }
  function applyDefaultSub() {
    if (!subDefault || subDefaultDone || SEL.subIdx >= 0) return;
    var idx = preferredSubIdx();
    if (idx >= 0) { subDefaultDone = true; selectSub(idx); }
  }
  function selectAud(idx) {
    if (idx === SEL.audIdx) { return; }
    SEL.audIdx = idx; act('/select-audio?index=' + idx);
    // no 'Audio: ...' pill: the Audio panel row already shows the selected track with a check
    renderOpts();
  }
  function activateOpt(id) {
    if (id === 'pp') { playpause(); renderOpts(); }
    else if (id === 'cc') openPanel('cc');
    else if (id === 'audio') openPanel('audio');
    else if (id === 'hd') openPanel('hd');
    else if (id === 'vol') { UI.volOpen = true; volShow(); }
    else if (id === 'next') nextEp();
  }

  // ---- media-change detection ----------------------------------------------
  function syncMedia() {
    var name = mediaName(), m = media(), nameChanged = (name !== TRACKS.name);
    // The real TV publishes no window.UPCAST_MEDIA, so mediaName() stays '' and a
    // title change would go undetected (stale subtitle/audio/volume indicators).
    // Detect it from the <video> source too, which changes per cast LOAD on both.
    var vv = videoEl(), src = (vv && vv.currentSrc) || '';
    if (src !== lastSrc) { lastSrc = src; if (src) nameChanged = true; }
    if (m && (m.subtitle || m.audio)) TRACKS = { name: name, subtitle: m.subtitle || [], audio: m.audio || [] };
    else if (nameChanged) TRACKS = { name: name, subtitle: [], audio: [] };
    if (nameChanged) {
      SEL.subIdx = (m && typeof m.subIdx === 'number') ? m.subIdx : -1;
      SEL.audIdx = (m && typeof m.audIdx === 'number') ? m.audIdx : defaultAudioIdx();
      if (m && typeof m.vol === 'number') SEL.vol = m.vol;
      subDefaultDone = false;
      audPrefDone = false;
      boostPrefDone = false;
      applySeriesBoostPref();   // re-apply this series' volume boost (needs no track list; the base switches to the gain transcode)
      // Apply track prefs for the new title (Settings > Subtitles by default AND the per-series
      // subtitle/audio memory). refreshTracks resolves the track list (published media, else
      // /track-list) first, so the real TV - which publishes no track list synchronously - still
      // applies once tracks load. Runs when a global default is armed OR this series has a stored pref.
      if ((subDefault && SEL.subIdx < 0) || seriesHasPref()) refreshTracks(applyTrackPrefs);
    }
    if (UI.ctlOn) renderOpts();
  }

  // control key routing (player active)
  function onCtlKey(sem) {
    if (sem === 'volup') { volBump(10); return; }
    if (sem === 'voldown') { volBump(-10); return; }
    if (sem === 'volmute') { setVolPct(SEL.vol > 0 ? 0 : 100); return; }
    if (panelOpen()) {
      if (sem === 'up') panelMove(-1);
      else if (sem === 'down') panelMove(1);
      else if (sem === 'ok' || sem === 'playpause') panelChoose();
      else if (sem === 'back' || sem === 'left') closePanel();
      return;
    }
    if (UI.volOpen) {
      if (sem === 'up') volBump(10);
      else if (sem === 'down') volBump(-10);
      else { UI.volOpen = false; clearTimeout(UI.volT); if (volElRef) volElRef.classList.remove('on'); }
      return;
    }
    if (sem === 'back') { if (UI.scrubT != null) { cancelScrub(); } else if (UI.ctlOn) ctlShow(false); else stopToBrowse(); return; } // Back cancels a pending scrub first
    if (sem === 'next') { if (currentIsEpisode()) nextEp(); return; } // ignore the Next key on a movie
    if (!UI.ctlOn) {
      if (sem === 'up') ctlShow(true);
      else if (sem === 'ok' || sem === 'playpause') { playpause(); ctlShow(true); }
      else if (sem === 'left' || sem === 'prev') scrubStep(-1);
      else if (sem === 'right') scrubStep(1);
      return;
    }
    if (UI.zone === ZONE_OPTS) {
      if (sem === 'left') { UI.opt = Math.max(0, UI.opt - 1); renderOpts(); }
      else if (sem === 'right') { UI.opt = Math.min(opts().length - 1, UI.opt + 1); renderOpts(); }
      else if (sem === 'up') { UI.zone = ZONE_SCRUB; renderOpts(); }   // progress sits ABOVE the options: Up enters it
      else if (sem === 'down') ctlShow(false);                        // nothing below the options: hide
      else if (sem === 'ok' || sem === 'playpause') { activateOpt(opts()[UI.opt].id); }
      scheduleHide();
      return;
    }
    // transport zone: the progress bar is selected - Left/Right step + scrub it.
    if (sem === 'left' || sem === 'prev') scrubStep(-1);
    else if (sem === 'right') scrubStep(1);
    else if (sem === 'down') { if (UI.scrubT != null) cancelScrub(); UI.zone = ZONE_OPTS; UI.opt = 0; renderOpts(); } // leaving the bar cancels a pending scrub; options are below
    else if (sem === 'up') ctlShow(false);                                      // nothing above the progress: hide
    else if (sem === 'ok' || sem === 'playpause') { if (UI.scrubT != null) commitScrub(); else playpause(); }
    scheduleHide();
  }

  // ========================================================================
  // BROWSE UI - home / library / kids / episodes / movie detail / preview.
  // Built into #upcast-browse, shown whenever no media is playing. Selecting a
  // title beacons /load-media (the base plays it). State is preserved while a
  // title plays, so exiting playback lands back where you were.
  // ========================================================================
  // Watched: 90% in, or within the last 30s (short clips), the Plex/Jellyfin rule. At 99% every title
  // stopped at its credits stayed "in progress" with a Resume button: 51 of 143 stored records sat at
  // 90-99%. The server and the web app use the
  // same rule (/status finishedFraction + finishedWindow).
  var FINISH_FRAC = 0.9, FINISH_TAIL = 30;
  var B = { view: 'home', focus: { row: 0, col: 0 }, tab: 0, onNav: false, shown: false, playPend: 0 };
  // Gate: no dwell-preview auto-starts until the user actually moves after browse
  // opens, so the first card just sits focused on startup instead of previewing.
  var userMoved = false;
  // The menu is remote and keyboard only: hover never moves the focus, on the TV or in the mock (a
  // scroll slides cards under a stale pointer, which used to jump the focus). A click still plays.
  var CATALOG = [], SERVER_RECENT = [], RECENTLY_ADDED = [], LIB_PROG = {}, HIDDEN = {}, catalogLabel = 'Sample library';
  // path -> why the server judged its file broken ("empty": all zeros at the start, nothing can open
  // it; "incomplete": a run of zeros part way, the download never finished). Such a title is marked
  // in the library, never previewed, and refused with the reason when played.
  var BROKEN = {};
  // This TV's own resume records, which the player (mock-receiver) writes to localStorage as it
  // plays and the moment it stops. Re-read on every return from playback (readResume): a copy
  // read once when the patch mounted went stale during the play.
  function readResume() { try { return JSON.parse(localStorage.getItem('upcast.mock.resume') || '{}') || {}; } catch (e) { return {}; } }
  var RESUME = readResume();
  // Browse layout preference, persisted per device (WebView localStorage), set once in Settings.
  // 'posters' is the default poster-wall look; 'list' is a compact, text-forward vertical list.
  // Both render from the SAME already-fetched catalog (LIB) - switching layout re-renders only.
  var viewStyle = (function () { try { return localStorage.getItem('upcast.viewStyle') === 'list' ? 'list' : 'posters'; } catch (e) { return 'posters'; } })();
  function setViewStyle(v) { viewStyle = (v === 'list') ? 'list' : 'posters'; try { localStorage.setItem('upcast.viewStyle', viewStyle); } catch (e) {} }
  // "Newest" library filter: a pill in the library's category row (see LIB_CATS) that shows titles
  // added in the last 60 days, newest first, across all types (a "what's new" view). withinNewest
  // gates the 60-day window; newestActive() is true when that pill is the selected library segment.
  var NEWEST_MAX_AGE_MS = 60 * 24 * 60 * 60 * 1000;
  function withinNewest(c) { return (c && (c.added || 0)) >= Date.now() - NEWEST_MAX_AGE_MS; }
  function newestActive() { return libMode === 'all' && libCat === 'newest'; }
  var DEMO = [
    { id: 'demo-dune', title: 'Dune: Part Two', subtitle: '2024 · Sci-fi', hue: 26 },
    { id: 'demo-blade', title: 'Blade Runner 2049', subtitle: '2017 · Sci-fi', hue: 198 },
    { id: 'demo-exp1', title: 'The Expanse', subtitle: 'S01E01 · Dulcinea', hue: 150 },
    { id: 'demo-exp2', title: 'The Expanse', subtitle: 'S01E02 · The Big Empty', hue: 150 },
    { id: 'demo-arr', title: 'Arrival', subtitle: '2016 · Drama', hue: 280 },
    { id: 'demo-inter', title: 'Interstellar', subtitle: '2014 · Sci-fi', hue: 212 },
    { id: 'demo-mand', title: 'The Mandalorian', subtitle: 'S02E01 · The Marshal', hue: 38 },
    { id: 'demo-found', title: 'Foundation', subtitle: 'S01E01 · The Emperors Peace', hue: 340 }
  ];
  function two(n) { return (n < 10 ? '0' : '') + n; }
  function gradFor(hue) { return 'linear-gradient(135deg,hsl(' + (hue || 200) + ' 55% 26%),hsl(' + (((hue || 200) + 40) % 360) + ' 45% 12%))'; }
  function hash(s) { var h = 0, i; for (i = 0; i < s.length; i++) { h = (h * 31 + s.charCodeAt(i)) | 0; } return Math.abs(h); }
  function baseName(p) { return (('' + p).split(/[\\/]/).pop() || '').replace(/\.[a-z0-9]{2,4}$/i, ''); }
  function isRealPath(id) { return typeof id === 'string' && /[\\/]/.test(id); }
  function fileBase(p) { return ('' + p).split(/[\\/]/).pop() || ''; }
  function mediaURLFor(id) { var h = hostOf(id); return h.base + '/' + encodeURIComponent(fileBase(h.path)); }
  function seLabel(season, eps) { var e = (eps && eps.length) ? eps[0] : ''; if (!season && !e) return ''; return 'S' + two(+season || 0) + (e ? ('E' + two(+e || 0)) : ''); }
  // ---- every Upcast server on the network, one library ---------------------------------------
  // The TV app (1.7+) finds every Upcast server on the LAN with its UDP probe and lists them in
  // UpcastApp.servers(). Their libraries merge into one view: a title on two servers (the same file
  // name and size) is ONE card. It plays, and reads its art and tracks, from the first server
  // holding it that answers (this page's server first). Progress is written to EVERY server holding
  // it, each under its own path, and when progress is read the newest record wins, so watch state
  // follows the media whichever server plays it. Without the bridge (the real cast, an older
  // app, the desktop mock) the only server is this page's, exactly as before.
  // Requests stay cheap on the TV: each server's library is revalidated by its own ETag (an
  // unchanged one is a bodiless 304) and only a server that changed is re-normalized.
  // PEERS: base URL -> { sid, name, etag, items, raw, artRaw, ok, up, seen, miss }. ok: its last answer
  // came, so it can be played from. up: its titles show; one missed answer (a busy server, a Wi-Fi
  // drop) does not take them off the screen and put them back a minute later, PEER_MISSES in a row do.
  var PEERS = {};
  var HOSTS = {};    // merged item id -> [{ base, path }], preferred first
  var PATH_ID = {};  // base + '\n' + that server's path -> merged item id
  var MERGED = null, peerBaseSig = '';
  function peerBases() {
    var out = [BASE];
    try {
      if (window.UpcastApp && typeof window.UpcastApp.servers === 'function') {
        JSON.parse(window.UpcastApp.servers() || '[]').forEach(function (sv) {
          var b = (sv && sv.ip) ? ('http://' + sv.ip + ':' + (sv.port || 5557)) : '';
          if (b && out.indexOf(b) < 0) out.push(b);
        });
      }
    } catch (e) { blog('peers', 'servers() failed: ' + e); }
    return out;
  }
  // Another server's requests give up after PEER_TIMEOUT_MS: one that never answers (an address the
  // TV cannot route to, a machine asleep) must not hold the merged library or the progress lists.
  var PEER_TIMEOUT_MS = 4000, PEER_SETTLE_MS = 1500, PEER_MISSES = 2, PEER_RETRY_MS = 5000, peerRetryT = null;
  function peerFetch(base, url, opts) {
    if (base === BASE) return fetch(url, opts);
    opts = opts || {};
    var ac = (typeof AbortController === 'function') ? new AbortController() : null;
    if (ac) opts.signal = ac.signal;
    return new Promise(function (resolve, reject) {
      var t = setTimeout(function () { if (ac) ac.abort(); reject(new Error('timeout')); }, PEER_TIMEOUT_MS);
      fetch(url, opts).then(function (r) { clearTimeout(t); resolve(r); }, function (e) { clearTimeout(t); reject(e); });
    });
  }
  function hostsOf(id) { return HOSTS[id] || [{ base: BASE, path: '' + id }]; }
  function hostOf(id) {
    var hs = hostsOf(id), i, p;
    for (i = 0; i < hs.length; i++) { p = PEERS[hs[i].base]; if (!p || p.ok) return hs[i]; }
    return hs[0];
  }
  function idOn(base, path) { return PATH_ID[base + '\n' + path] || (base === BASE ? path : null); }
  window.UPCAST_HOST = hostOf; window.UPCAST_HOSTS = hostsOf;   // mock-receiver.html plays + reports through these
  // The player lost the server a title was playing from. Stop choosing it (until it answers again) and
  // say whether another server that holds the file can take over.
  window.UPCAST_HOST_FAILED = function (id) {
    var was = hostOf(id), p = PEERS[was.base]; if (p) p.ok = false;
    var now = hostOf(id), q = PEERS[now.base];
    var other = now.base !== was.base && !!(q && q.ok);
    blog('peers', was.base + ' failed while playing' + (other ? ', moving to ' + now.base : ', no other server has it'));
    return other;
  };
  function peerRec(base) { return PEERS[base] || (PEERS[base] = { sid: '', name: '', etag: '', items: null, raw: null, artRaw: false, ok: false, up: false, seen: false, miss: 0 }); }
  // Resolves true when this server's answer changed what the merged library holds.
  function fetchPeerLibrary(base) {
    var p = peerRec(base), wasUp = p.up;
    function answered() { p.ok = p.up = p.seen = true; p.miss = 0; }
    var hdr = (p.etag && p.items) ? { 'If-None-Match': p.etag } : undefined;
    return peerFetch(base, base + '/mock-receiver/library?all=1&' + AUTH, { cache: 'no-store', headers: hdr }).then(function (r) {
      if (r.status === 304) { answered(); return !wasUp; }
      if (!r.ok) throw new Error('HTTP ' + r.status);
      return r.json().then(function (j) {
        if (!j || j.success === false || !Array.isArray(j.changes)) throw new Error((j && j.reason) || 'bad library');
        p.etag = r.headers.get('ETag') || ''; p.sid = j.serverId || ''; p.name = j.serverName || ''; p.artRaw = !!j.artRaw; p.raw = j;
        answered(); return true;
      });
    }).catch(function (e) {
      p.ok = false; p.miss++;
      if (!p.seen || p.miss >= PEER_MISSES) p.up = false;
      else { clearTimeout(peerRetryT); peerRetryT = setTimeout(function () { refreshBrowse(false); }, PEER_RETRY_MS); }
      if (p.miss <= PEER_MISSES) blog('peers', base + ' library failed (' + p.miss + '): ' + e + (p.up ? '' : ' -> its titles leave the view'));
      return wasUp !== p.up;
    });
  }
  // A server that stops answering keeps its last library here, so a title's id (its first
  // server's path) stays put while it plays from another server holding it: ids key resume
  // points, per-series settings and the cards on screen. A title shows only while at least one
  // of its servers answers.
  function mergePeers(bases) {
    HOSTS = {}; PATH_ID = {};
    var all = [], byKey = {}, used = {}, sids = {}, live = {}, hidden = {}, hidKey = {}, servers = 0;
    // A file hidden on one server (by name + size, as the server keeps it) hides its copies on all.
    bases.forEach(function (b) { var p = PEERS[b]; if (p && p.hiddenFiles) p.hiddenFiles.forEach(function (f) { if (f && f.basename && f.size) hidKey[('' + f.basename).toLowerCase() + '|' + f.size] = 1; }); });
    bases.forEach(function (b) {
      var p = PEERS[b]; if (!p || !p.items) return;
      if (p.sid) { if (sids[p.sid]) return; sids[p.sid] = 1; }   // one server reached at two addresses
      if (p.up) servers++;
      p.items.forEach(function (it) {
        var key = it.key;
        var id = key ? byKey[key] : '';
        if (!id) {
          id = it.path;
          if (used[id]) id = it.path + '#' + (p.sid || b);   // a different file at the same path on another server
          used[id] = 1; if (key) byKey[key] = id;
          var m = it;
          if (id !== it.id) { m = {}; for (var k in it) m[k] = it[k]; m.id = id; }
          HOSTS[id] = []; all.push(m);
        }
        HOSTS[id].push({ base: b, path: it.path }); PATH_ID[b + '\n' + it.path] = id;
        if (p.up) live[id] = 1;
        if (it.hidden || (key && hidKey[key])) hidden[id] = 1;
      });
    });
    if (!servers) return null;
    // Hidden on ANY server holding it hides the title everywhere: the copy on the other server is the same file, so it must not show through.
    HIDDEN = {};
    bases.forEach(function (b) { var p = PEERS[b]; if (p && p.hiddenPaths) p.hiddenPaths.forEach(function (x) { HIDDEN[PATH_ID[b + '\n' + x] || x] = 1; }); });
    for (var h in hidden) HIDDEN[h] = 1;
    var out = all.filter(function (m) { return live[m.id] && !hidden[m.id]; });
    if (bases.length > 1) out.sort(function (a, b) { return (b.added || 0) - (a.added || 0); }); // newest first across servers, as one server sends it
    return out;
  }
  // The merged library: LIB_NOCHANGE when no server changed since the last call, null when none
  // answered, else the merged item list.
  // from: which servers to ask first. 'home': just this page's (boot paints from it at once; the others
  // merge in after). 'late': none, a server's answer came in after its merge had gone ahead.
  function loadLibrary(from) {
    var bases = from === 'home' ? [BASE] : peerBases(), sig = bases.join(' ');
    // Each server gets PEER_SETTLE_MS to answer before the merge goes ahead without it; a later
    // answer re-merges when it lands. A dead address then costs nothing visible.
    var waits = (from === 'late' ? [] : bases).map(function (b) {
      var late = false, pr = fetchPeerLibrary(b);
      if (b === BASE) return pr;
      // Merge what a late one sent rather than ask again: asked again it was late again, so a server
      // slower than PEER_SETTLE_MS never got its titles in at all.
      pr.then(function (changed) { if (late && changed) refreshBrowse(false, false, 'late'); });
      return Promise.race([pr, new Promise(function (res) { setTimeout(function () { late = true; res(false); }, PEER_SETTLE_MS); })]);
    });
    return Promise.all(waits).then(function (chg) {
      var changed = from === 'late' || sig !== peerBaseSig || chg.indexOf(true) >= 0; peerBaseSig = sig;
      if (!changed && MERGED) return LIB_NOCHANGE;
      bases.forEach(function (b) { var p = PEERS[b]; if (p && p.raw) { p.items = normalizeLibrary(p.raw, b !== BASE); p.hiddenPaths = Array.isArray(p.raw.hidden) ? p.raw.hidden : []; p.hiddenFiles = Array.isArray(p.raw.hiddenFiles) ? p.raw.hiddenFiles : []; p.raw = null; } });
      var m = mergePeers(bases);
      if (m) {
        MERGED = m;
        if (bases.length > 1) blog('peers', bases.map(function (b) { var p = PEERS[b]; return b + (p && p.up ? (' ' + (p.name || '?') + ':' + (p.items || []).length) : ' down'); }).join(', ') + ' -> ' + m.length);
      }
      return m;
    });
  }
  // A progress list (/progress?recent=1 or ?watched=1) from every server that answered, each record
  // re-keyed from that server's path to the merged item id; the newest record per item wins.
  // field: 'recent' | 'watched'. Resolves null when no server answered.
  function loadProgress(field) {
    var bases = [BASE].concat(peerBases().filter(function (b) { return b !== BASE && PEERS[b] && PEERS[b].ok; }));
    return Promise.all(bases.map(function (b) {
      return peerFetch(b, b + '/progress?' + field + '=1&' + AUTH + '&_=' + Date.now(), { cache: 'no-store' }).then(function (r) { return r.json(); })
        .then(function (j) { return (j && Array.isArray(j[field])) ? { b: b, list: j[field] } : null; }).catch(function () { return null; });
    })).then(function (res) {
      if (!res.some(Boolean)) return null;
      if (bases.length === 1) return res[0].list;
      var best = {}, out = [];
      res.forEach(function (x) {
        if (!x) return;
        x.list.forEach(function (r) {
          var id = r && r.path ? idOn(x.b, r.path) : null; if (!id) return;
          var o = best[id];
          if (o && (+o.lastWatched || 0) >= (+r.lastWatched || 0)) return;
          var c = {}; for (var k in r) c[k] = r[k]; c.path = id; best[id] = c;
        });
      });
      for (var id in best) out.push(best[id]);
      out.sort(function (a, b) { return (+b.lastWatched || 0) - (+a.lastWatched || 0); });
      return out;
    });
  }
  var WATCHER_STATS = null;
  // peer: the library came from another Upcast server than this page's. Its hidden paths join
  // HIDDEN instead of replacing it, and its folder-watch health is not this server's.
  function normalizeLibrary(j, peer) {
    if (!j || j.success === false || !Array.isArray(j.changes)) return [];
    if (j.watcher && !peer) WATCHER_STATS = j.watcher; // live folder-watch health for the Settings warning
    var hid = {}; // durably-hidden paths; mergePeers rebuilds HIDDEN from every server's
    if (Array.isArray(j.hidden)) j.hidden.forEach(function (p) { hid[p] = 1; });
    var seenNorm = {};
    return j.changes.map(function (d) {
      var type = d.type || d.documentType; if (type !== 'movie' && type !== 'show') return null;
      if (!d.path) return null;
      var t = (type === 'show' ? (d.series || d.title) : (d.title || d.series)) || '';
      // No proper match: the server stores a sentinel title (_UNCATAGORIZED_ / _HOMEMOVIE_).
      // Show the file's name instead of the placeholder, and flag it "Other" so the library's
      // Movies / TV Series / Other segmentation can group it.
      var other = (t === '_UNCATAGORIZED_' || t === '_HOMEMOVIE_');
      if (!t || other) t = baseName(d.path) || 'Untitled';
      var snum = +d.season || 0, epn = (d.episodes && d.episodes.length) ? (+d.episodes[0] || 0) : 0;
      var se = seLabel(d.season, d.episodes);
      var epTitle = d.episodeTitle || ((type === 'show' && d.title && d.title !== d.series) ? d.title : '');
      var sub = type === 'show' ? (se + (epTitle ? ((se ? ' · ' : '') + epTitle) : '')) : (d.year || '');
      return { id: '' + d.path, title: t, subtitle: sub, art: null, hue: hash('' + d.path) % 360, duration: 0,
        type: type, series: d.series || '', year: d.year || '', imdb: d.imdbId || d.imdb || d.imdbID || d.imdb_id || '',
        season: snum, epnum: epn, epTitle: epTitle, other: other, description: d.description || '',
        added: (+d.dateAdded || +d.dateModified || 0), // ms epoch, for the "Newest" library sort (server sends dateAdded)
        inProgress: !!d.inProgress, streamable: !!d.streamable, readiness: (typeof d.readiness === 'number' ? d.readiness : null),
        broken: d.inProgress ? '' : (d.broken || ''), // a download still landing is never "damaged"
        path: '' + d.path, key: d.size ? (fileBase(d.path).toLowerCase() + '|' + d.size) : '' };       // the server's own path, and the name + size that match a copy on another server
    }).filter(function (it) { if (!it || seenNorm[it.id]) return false; seenNorm[it.id] = 1; if (hid[it.id]) it.hidden = true; return true; }); // dedupe by path; hidden ones are dropped by mergePeers
  }
  function cleanName(s) {
    s = ('' + s).replace(/\.[a-z0-9]{2,4}$/i, '').replace(/[._]+/g, ' ');
    s = s.replace(/\b(480p|576p|720p|1080p|2160p|4k|web[ -]?rip|web[ -]?dl|bluray|brrip|bdrip|hdtv|dvdrip|x264|x265|h ?264|h ?265|hevc|aac|ac3|dd ?5 1|amzn|nf|hmax|dsnp|atvp|galaxytv|galaxyrg|rarbg|yify|yts|proper|repack|internal|limited|extended|remux)\b.*$/i, '');
    return s.replace(/\s+/g, ' ').replace(/[-\s]+$/, '').trim();
  }
  function parsePath(path) {
    var base = ('' + path).split(/[\\/]/).pop() || path;
    var m = base.match(/^(.*?)[.\s_]*[Ss](\d{1,2})[\s._]*[Ee](\d{1,3})/);
    if (m) return { title: cleanName(m[1]) || 'Untitled', subtitle: 'S' + two(+m[2]) + 'E' + two(+m[3]) };
    var y = base.match(/^(.*?)[.\s_(]+((?:19|20)\d{2})\b/);
    if (y) return { title: cleanName(y[1]) || 'Untitled', subtitle: y[2] };
    return { title: cleanName(base) || 'Untitled', subtitle: '' };
  }
  function recentItem(r) { var p = parsePath(r.path), prog = +r.progress || 0, dur = +r.duration || 0; return { id: '' + r.path, title: p.title, subtitle: p.subtitle, hue: hash('' + r.path) % 360, art: null, progress: prog, duration: dur, at: +r.lastWatched || 0, watched: isFinished(prog, dur) }; }
  function dedupeCatalog(items) { var seen = {}, out = []; items.forEach(function (it) { var k = it.title + '|' + it.subtitle; if (!seen[k]) { seen[k] = 1; out.push(it); } }); return out; }
  function isFinished(progress, duration) { return duration > 0 && (progress < 1 || progress >= duration * FINISH_FRAC || progress >= duration - FINISH_TAIL); } // < 1: the original app stored 0 at the end
  function isResumable(progress, duration) { return duration > 0 && progress > 30 && !isFinished(progress, duration); }
  // The freshest progress record for id across every source: the servers' full batch (LIB_PROG),
  // their recent list, and this TV's own resume record,
  // which the player writes the moment playback stops (so it is never behind a /set-progress still
  // in flight). Each carries when it was saved; the newest wins. The first match used to win, so the
  // library batch fetched once per session hid the episode just watched.
  // progRev moves whenever one of those sources does, so figures worked out from them can be kept until then.
  var progRev = 0, SR_MAP = {};
  var lastRecent = [];
  function setRecent(list) {
    lastRecent = list;
    SERVER_RECENT = list.map(recentItem); SR_MAP = {}; progRev++;
    SERVER_RECENT.forEach(function (r) { if (!SR_MAP[r.id] || (r.at || 0) > (SR_MAP[r.id].at || 0)) SR_MAP[r.id] = r; });
  }
  function setResume(map) { RESUME = map; progRev++; }
  function newerRec(a, b) { return (b && (!a || (b.at || 0) > (a.at || 0))) ? b : a; }
  function ownProgOf(id) {
    var best = newerRec(newerRec(null, LIB_PROG[id]), SR_MAP[id]), r = RESUME[id];
    if (r && +r.duration > 0) best = newerRec(best, { id: id, progress: +r.progress || 0, duration: +r.duration, at: +r.at || 0 });
    return best;
  }
  // Every progress record the servers hold (/progress?watched=1, one request per server): the finished
  // ticks, the episode bars and the series ticks all read it. Resolves false when no server answered.
  function loadWatched() {
    return loadProgress('watched').then(function (list) {
      if (!list) return false;
      LIB_PROG = {}; progRev++;
      list.forEach(function (w) { if (w && w.path && +w.duration > 0) LIB_PROG[w.path] = { id: w.path, progress: +w.progress || 0, duration: +w.duration || 0, at: +w.lastWatched || 0 }; });
      return true;
    });
  }
  // Episode id -> its series' ordered episodes and its place in them (rebuilt with the catalog).
  var EP_ORDER = null, EP_ORDER_OF = null;
  function epOrder(id) {
    if (EP_ORDER_OF !== LIB) {
      EP_ORDER = {}; EP_ORDER_OF = LIB;
      LIB.forEach(function (c) { if (c.series && c.episodes && c.episodes.length > 1) c.episodes.forEach(function (e, i) { EP_ORDER[e.id] = { eps: c.episodes, i: i }; }); });
    }
    return EP_ORDER[id] || null;
  }
  // progOf also counts an episode WATCHED when a later episode of its series was finished after the
  // episode was last played, or when it was never played at all: watching on past an episode means it
  // was seen. A record
  // saved after that later finish, a deliberate return to the episode, keeps its own state, and so
  // does an episode ADDED after it: it was not there to be watched past. Such a record is marked inferred and carries no time of its own: "last played"
  // (playedAt) reads only real plays. The same rule as the server's watched.Expand.
  function progOf(id) {
    var own = ownProgOf(id), o = epOrder(id);
    if (!o || (own && isFinished(own.progress, own.duration))) return own;
    if (laterFinish(o.eps)[o.i] > Math.max(own ? (own.at || 0) : -1, +o.eps[o.i].added || 0)) return { id: id, progress: 1, duration: 1, at: 0, inferred: true };
    return own;
  }
  // Per episode of a series, when a LATER one was last finished (-1: never). One pass, kept until
  // progress moves: asked per episode it made a long season's list quadratic.
  function laterFinish(eps) {
    if (eps._finRev === progRev) return eps._fin;
    var a = new Array(eps.length), fin = -1, i, q;
    for (i = eps.length - 1; i >= 0; i--) {
      a[i] = fin; q = ownProgOf(eps[i].id);
      if (q && isFinished(q.progress, q.duration)) fin = Math.max(fin, q.at || 0);
    }
    eps._fin = a; eps._finRev = progRev;
    return a;
  }
  function resumeSecOf(id) { var p = progOf(id); if (p && isFinished(p.progress, p.duration)) return 0; if (p && isResumable(p.progress, p.duration)) return p.progress; var r = RESUME[id]; if (r && r.progress > 30 && (!r.duration || !isFinished(r.progress, r.duration))) return r.progress; return 0; }
  // When a title/episode was last played (max lastWatched 'at' across the recent list + the local
  // resume map), or -1 if never played. Used to resume a series at its LAST-PLAYED episode.
  function playedAt(id) { var p = ownProgOf(id); return p ? (p.at || 0) : -1; } // real plays only (never an inferred record)
  // The first episode after idx not yet watched (progOf, so inferred and finished ones are skipped); -1 if none.
  function firstUnwatchedAfter(eps, idx) { for (var k = idx + 1; k < eps.length; k++) { var q = progOf(eps[k].id); if (!(q && isFinished(q.progress, q.duration))) return k; } return -1; }
  // ---- artwork ---------------------------------------------------------------------------------
  // A tile's picture is an <img> pointed at the server's /art?raw=1, scaled there to the size it is
  // drawn (ART_TILE / ART_EP / ART_WIDE pixels wide). The browser fetches it, keeps it on disk for a month and
  // decodes it off the main thread; nothing of it passes through this script. It used to arrive as
  // base64 JSON at 500x750 and be decoded here, stored in IndexedDB and painted as a blob.
  // A server from before ?raw=1 (its library has no artRaw) still answers only that JSON.
  var ART_TILE = 300, ART_EP = 540, ART_WIDE = 1280, ART_SHOWN = {};
  function artHosts(id) { var hs = hostsOf(id), ok = hs.filter(function (h) { return !PEERS[h.base] || PEERS[h.base].ok; }); return ok.length ? ok : hs.slice(0, 1); }
  function artAddr(h, role) { return h.base + '/art?role=' + role + '&' + AUTH + '&path=' + encodeURIComponent(h.path); }
  var OLD_ART = {}, OLD_ART_KEYS = [], OLD_ART_MAX = 200;   // blob URLs from such a server, the oldest let go
  function oldServerArt(h, role, cb) {
    var addr = artAddr(h, role === 'card' ? 'seriesPoster' : role);
    if (OLD_ART[addr]) { cb(OLD_ART[addr]); return; }
    fetch(addr).then(function (r) { return r.json(); }).then(function (j) {
      if (!j || !j.art) { if (role === 'card') oldServerArt(h, '', cb); else cb(''); return; }
      var bin = atob(j.art), n = bin.length, u8 = new Uint8Array(n);
      for (var i = 0; i < n; i++) u8[i] = bin.charCodeAt(i);
      OLD_ART[addr] = URL.createObjectURL(new Blob([u8], { type: 'image/jpeg' })); OLD_ART_KEYS.push(addr);
      if (OLD_ART_KEYS.length > OLD_ART_MAX) { var k = OLD_ART_KEYS.shift(); URL.revokeObjectURL(OLD_ART[k]); delete OLD_ART[k]; }
      cb(OLD_ART[addr]);
    }).catch(function (e) { send('art', h.base + ' ' + e, 5000); cb(''); });
  }
  // Show a title's picture in el: an <img>, or any other box as its background. roles are tried in
  // order ('card' = show cover, else poster, else a frame of the video; '' = poster, else a frame;
  // 'backdrop'), each on every server holding the title, until one has it. While the remote is held
  // down, tiles passing by wait until it stops; one shown before paints at once.
  var artQ = [], artT = null;
  function loadArt(id, el, roles, w) {
    if (!id || ('' + id).indexOf('demo-') === 0 || !el) return;
    el._art = {};   // a box given another title ignores the earlier one's answer
    if (scrollingFast() && !ART_SHOWN[id + '|' + roles]) { artQ.push([id, el, roles, w, el._art]); if (!artT) artT = setTimeout(artFlush, 90); return; }
    artInto(id, el, roles, w, el._art);
  }
  function artFlush() {
    artT = null;
    if (scrollingFast()) { artT = setTimeout(artFlush, 90); return; }
    artQ.splice(0).forEach(function (a) { if (a[1].isConnected) artInto(a[0], a[1], a[2], a[3], a[4]); });
  }
  function artInto(id, el, roles, w, token) {
    var tries = [], img = el.tagName === 'IMG' ? el : document.createElement('img');
    [].concat(roles).forEach(function (role) { artHosts(id).forEach(function (h) { tries.push([h, role]); }); });
    function next() {
      if (el._art !== token) return;
      var t = tries.shift();
      if (!t) { if (img === el) el.removeAttribute('src'); return; }   // no server has one: the tile keeps its colour
      if ((PEERS[t[0].base] || {}).artRaw) img.src = artAddr(t[0], t[1]) + '&raw=1' + (w ? '&w=' + w : '');
      else oldServerArt(t[0], t[1], function (url) { if (el._art !== token) return; if (url) img.src = url; else next(); });
    }
    img.onerror = next;
    img.onload = function () {
      if (el._art !== token) return;
      ART_SHOWN[id + '|' + roles] = 1;
      if (img !== el) { el.style.backgroundImage = 'url("' + img.src + '")'; el.classList.add('on'); }
    };
    next();
  }
  // Every title's tile picture goes into the browser's disk cache while the menu is up, so any
  // category and any scroll paints at once. A worker fetches them, two at a time, never
  // decoded: done from here, each batch that landed held the page up (100 to 200ms on the TV). Which
  // titles are done is remembered for a week, so a restart does not fetch the library again.
  var WARM_KEY = 'upcast.artWarm', WARM_MS = 7 * 24 * 3600 * 1000, warmT = null, warmer = null, hlsAsked = false, WARM = (function () {
    var w = null; try { w = JSON.parse(localStorage.getItem(WARM_KEY) || 'null'); } catch (e) { send('art', 'warm list unreadable: ' + e, 0); }
    return (w && w.ids && Date.now() - w.at < WARM_MS) ? w : { at: Date.now(), ids: {} };
  })();
  function warmWorker() {   // runs in the worker: gets [[key, url]...], answers { ok: [keys], failed: n }
    self.onmessage = function (e) {
      var list = e.data, i = 0, ok = [], failed = 0, running = 2;
      function tell() { self.postMessage({ ok: ok, failed: failed }); ok = []; failed = 0; }
      function next() {
        if (i >= list.length) { if (--running === 0) { tell(); self.close(); } return; }
        var t = list[i++];
        fetch(t[1]).then(function (r) { return r.arrayBuffer(); }).then(function () { ok.push(t[0]); if (ok.length >= 50) tell(); }, function () { failed++; }).then(function () { setTimeout(next, 40); });
      }
      next(); next();
    };
  }
  function warmArt() { clearTimeout(warmT); warmT = setTimeout(warmStart, 3000); }
  function warmStart() {
    if (!B.shown || previewOn || document.hidden || Date.now() - lastKeyAt < 2000) { warmT = setTimeout(warmStart, 3000); return; }
    // Running the preview's player library takes the TV a while: here, not as the first preview starts.
    if (!hlsAsked) { hlsAsked = true; loadHlsLib(); warmT = setTimeout(warmStart, 2000); return; }
    var list = [];
    LIB.forEach(function (c) {
      var id = (c._rep && c._rep.id) || c.id, h = artHosts(id)[0], k = hashKey(id);
      if (!WARM.ids[k] && (PEERS[h.base] || {}).artRaw) list.push([k, artAddr(h, 'card') + '&raw=1&w=' + ART_TILE]);
    });
    warmStop(); if (!list.length) return;
    var code = URL.createObjectURL(new Blob(['(' + warmWorker + ')()'], { type: 'text/javascript' }));
    warmer = new Worker(code); URL.revokeObjectURL(code);
    warmer.onmessage = function (e) {
      e.data.ok.forEach(function (k) { WARM.ids[k] = 1; });
      if (e.data.failed) send('art', e.data.failed + ' pictures could not be fetched ahead', 0);
      localStorage.setItem(WARM_KEY, JSON.stringify(WARM));
    };
    warmer.onerror = function (e) { send('art', 'warm worker: ' + e.message, 0); };
    warmer.postMessage(list);
  }
  function warmStop() { clearTimeout(warmT); if (warmer) { warmer.terminate(); warmer = null; } }   // while a title plays, the network is its
  // A watch record carries only a path. What the title is called comes from the library; a name read
  // off the file (recentItem) serves only for a title that is not in it.
  function named(r) {
    var m = ITEM[r.id]; if (!m) return r;
    var c = {}; for (var k in r) c[k] = r[k];
    c.title = m.series || m.title; c.subtitle = m.subtitle; c.type = m.type; c.season = m.season; c.epnum = m.epnum;
    return c;
  }
  function mergedResume() {
    var map = {};
    SERVER_RECENT.forEach(function (r) { if (!HIDDEN[r.id] && isResumable(r.progress, r.duration) && !(progOf(r.id) || {}).inferred) map[r.id] = { item: named(r), frac: r.progress / r.duration, at: r.at }; });
    Object.keys(RESUME).forEach(function (k) { if (HIDDEN[k]) return; var r = RESUME[k], pk = progOf(k); if (pk && isFinished(pk.progress, pk.duration)) return; if (r && r.progress > 3 && (!r.duration || !isFinished(r.progress, r.duration))) map[k] = { item: named({ id: k, title: r.title, subtitle: r.subtitle, art: r.art, hue: r.hue || 200 }), frac: r.duration ? r.progress / r.duration : 0, at: r.at || 0 }; });
    return Object.keys(map).map(function (k) { return map[k]; }).sort(function (a, b) { return (b.at || 0) - (a.at || 0); });
  }
  function recentlyWatched() { return SERVER_RECENT.filter(function (r) { return !HIDDEN[r.id] && isFinished(r.progress, r.duration); }).sort(function (a, b) { return (b.at || 0) - (a.at || 0); }).map(function (r) { return { item: named(r), frac: 1, watched: true, at: r.at }; }); }
  function recentlyAdded() { return RECENTLY_ADDED.map(function (it) { var p = progOf(it.id), frac = (p && p.duration) ? p.progress / p.duration : 0, watched = p ? isFinished(p.progress, p.duration) : false; return { item: it, frac: watched ? 1 : frac, watched: watched }; }); }

  // ---- browse DOM ----
  var browseEl, navEls = [];
  function tabBar(id) {   // left to right; data-idx is what switchTab knows a tab by
    return '<div class="nav" id="' + id + '"><span class="nav-item" data-idx="5">Search</span><span class="nav-item" data-idx="0">Home</span><span class="nav-item" data-idx="1">Library</span><span class="nav-item" data-idx="2">Kids</span><span class="nav-item" data-idx="3" hidden>Downloading</span><span class="nav-item" data-idx="4">Settings</span></div>';
  }
  function browse() {
    if (browseEl) return browseEl;
    browseEl = document.createElement('div'); browseEl.id = 'upcast-browse';
    browseEl.innerHTML =
      '<div id="home-view" class="ub-view">' +
        '<div id="home-head" class="browse-head">' +
        tabBar('home-nav') +
        '<div class="spacer"></div><div class="clock" id="home-clock"></div><img class="wm-logo" src="' + BASE + '/mock-receiver/logo.png" alt="Upcast"></div>' +
        '<div id="home-scroll"><div id="home-rows"></div></div></div>' +
      '<div id="library-view" class="ub-view">' +
        '<div id="lib-head" class="browse-head">' +
        tabBar('lib-nav') +
        '<div class="spacer"></div><div class="clock" id="lib-clock"></div><img class="wm-logo" src="' + BASE + '/mock-receiver/logo.png" alt="Upcast"></div>' +
        '<div id="lib-cats" class="lib-cats"></div><div id="lib-pad"></div>' +
        '<div id="lib-scroll"><div id="lib-body"><div class="lib-count" id="lib-count"></div><div id="lib-grid"></div></div></div></div>' +
      '<div id="episodes-view" class="ub-view"><div class="ep-bg" id="ep-bg"></div><div class="ep-scrim"></div>' +
        '<div id="ep-head"><div class="ep-back">&#8249; Back</div>' +
        '<div class="ep-title" id="ep-title"></div><div class="ep-meta" id="ep-meta"></div>' +
        '<div class="ep-actions" id="ep-actions"></div>' +
        '<div class="ep-seasons" id="ep-seasons"></div></div>' +
        '<div id="ep-scroll"><div id="ep-list"></div></div></div>' +
      '<div id="detail-view" class="ub-view"><div class="dt-bg" id="dt-bg"></div><div class="dt-scrim"></div>' +
        '<div class="dt-info"><div class="dt-eyebrow" id="dt-eyebrow"></div>' +
        '<div class="dt-title" id="dt-title"></div><div class="dt-meta" id="dt-meta"></div>' +
        '<div class="dt-desc" id="dt-desc"></div>' +
        '<div class="dt-actions" id="dt-actions"></div>' +
        '<div class="dt-hint"><span><b>OK</b> select</span><span><b>&#9650; &#9660;</b> choose</span><span><b>Back</b> library</span></div></div></div>' +
      '<div id="settings-view" class="ub-view">' +
        '<div id="set-head" class="browse-head">' +
        tabBar('set-nav') +
        '<div class="spacer"></div><div class="clock" id="set-clock"></div><img class="wm-logo" src="' + BASE + '/mock-receiver/logo.png" alt="Upcast"></div>' +
        '<div id="set-scroll"><div id="set-content"><div id="set-title">Settings</div><div id="set-list"></div></div></div></div>';
    mount(document.body.appendChild(browseEl));
    navEls = $$('#upcast-browse .nav .nav-item');
    navEls.forEach(function (el) { el.addEventListener('click', function () { switchTab(+el.getAttribute('data-idx')); }); });
    return browseEl;
  }
  var views = null;
  function setView(v) {
    browse(); if (!views) views = { home: $('#home-view'), library: $('#library-view'), episodes: $('#episodes-view'), detail: $('#detail-view'), settings: $('#settings-view') };
    B.view = v; Object.keys(views).forEach(function (k) { if (views[k]) views[k].classList.toggle('active', k === v); });
    if (v !== 'home' && v !== 'library') cancelPreview();
    if (v !== 'home') { stopHeroRotation(); homeHeroOn = false; }
  }
  function showBrowse(on) {
    browse();
    if (on === B.shown) return;
    B.shown = on;
    browseEl.classList.toggle('on', on);
    if (on) {
      userMoved = false; if (ctlEl) ctlEl.classList.remove('on'); UI.ctlOn = false;
      // Back from playback: the player wrote the final position to this TV's resume records as it
      // stopped, so re-read them first; then refresh now, and once more a moment later, because
      // the final /set-progress (the only record of an episode that FINISHED, which the local
      // records drop) can still be in flight when the first progress request goes out. The first
      // showing is the boot's own load, with nothing played yet to refresh for.
      if (leftMenu) {
        leftMenu = false; setResume(readResume()); backKeyed = false; warmArt();
        applyRefresh(LIB_NOCHANGE, null, true, true);   // this TV's own records already say where it stopped: draw that now
        refreshBrowse(true, true);
        clearTimeout(backRefreshT); backRefreshT = setTimeout(function () { if (B.shown) refreshBrowse(true, true); }, 2500);
      }
    }
    else { leftMenu = true; cancelPreview(true); warmStop(); }
  }
  // Re-fetch progress from the server (cache-busted) every time we return to browse, so
  // Continue Watching reflects what was JUST watched. SERVER_RECENT is otherwise fetched
  // once at boot and goes stale - the APK never reloads the page between plays.
  // Auto-refresh browse data. /mock-receiver/library and /progress?recent=1 both return
  // the FULL current state (no delta gate), so re-fetching is always safe. Called on
  // return-to-browse (force), on becoming visible (force), and on a periodic timer
  // (change-gated, so idle re-polls do not redraw anything). This is what keeps Recently-added,
  // the Library grid, and the Downloading tab current without a reload.
  // backKeyed: a key was pressed since the return from playback. The post-play refreshes land after a
  // network round trip (up to a second or more on the TV's Wi-Fi), so each checks it when it renders
  // and leaves the focus and the page alone once the user has started moving.
  var recentSig = '', backRefreshT = null, backKeyed = true, leftMenu = false;
  var LIB_NOCHANGE = {};   // sentinel: no server's library changed (304 Not Modified)
  // The app heard a server appear or leave (UpcastApp.servers() changed): re-merge now.
  window.UPCAST_SERVERS_CHANGED = function () { if (bootDone) refreshBrowse(false); };
  // The app (1.7+) moves to a server serving a newer receiver only when this says so: never while a
  // video or a preview plays.
  window.UPCAST_CAN_SWITCH = function () { return !playerActive() && !previewOn; };
  // One refresh runs at a time; one asked for meanwhile runs after it. Each server's library is
  // revalidated by its own ETag (an unchanged one is a bodiless 304); progress follows once the merge
  // has mapped each server's paths.
  var refreshing = false, refreshNext = null, refreshAt = 0;
  function refreshBrowse(force, afterPlay, from) {
    if (playerActive()) return;
    var q = refreshNext || {};
    if (refreshing) { refreshNext = { force: !!(force || q.force), afterPlay: !!(afterPlay || q.afterPlay), from: refreshNext && q.from !== from ? undefined : from }; return; }
    refreshing = true; refreshAt = Date.now();
    function done() { refreshing = false; var n = refreshNext; refreshNext = null; if (n) refreshBrowse(n.force, n.afterPlay, n.from); }
    loadLibrary(from).then(function (lib) {
      return loadProgress('recent').then(function (rec) { applyRefresh(lib, rec, force, afterPlay); });
    }).then(done, function (e) { done(); throw e; });   // a failure reaches rejHandler, which reports it
  }
  // Opening a tab checks for news only when the minute's poll has not just done it.
  function refreshIfStale() { if (Date.now() - refreshAt > 30000) refreshBrowse(false); }
  function applyRefresh(lib, rec, force, afterPlay) {
    var changed = Array.isArray(lib);
    var sig = rec ? (rec.length + '|' + (rec[0] && rec[0].lastWatched || 0) + '|' + (rec[0] && rec[0].progress || 0)) : recentSig;
    if (MERGED) perfBoot('merged');
    if (!changed && sig === recentSig && !force) return;
    recentSig = sig;
    if (changed) applyLibraryItems(lib);
    if (rec) setRecent(rec);
    afterPlay = afterPlay && !backKeyed;
    if (B.view === 'home') renderHome(afterPlay);
    else if (B.view === 'library') renderLibrary(true);
    else if (B.view === 'episodes' && EPS.length) refreshEpisodes(afterPlay);
    else if (B.view === 'detail' && detailItem && afterPlay) renderDetail(detailItem);   // the series' Resume/Play button follows the episode just watched
    if (changed) { fetchScores(LIB); fetchCerts(LIB); later(prepLibrary); }
    snapSaveSoon();
  }

  // ---- work left for after the frame -----------------------------------------------------------
  // A key press draws its result first; cards just off the screen are built once that frame is out,
  // one job per task, so a press never waits for them.
  var workQ = [], workOn = false;
  function later(fn) {
    if (workQ.indexOf(fn) < 0) workQ.push(fn);
    if (!workOn) { workOn = true; requestAnimationFrame(function () { setTimeout(runWork, 0); }); }
  }
  function runWork() {
    var fn = workQ.shift();
    try { if (fn) fn(); }
    finally { if (workQ.length) setTimeout(runWork, 0); else workOn = false; }
  }

  // ---- windowed rows and grids ------------------------------------------------------------------
  // Every list of cards (a Home rail, the library grid or list, the episode list) is a Strip: card i
  // sits where arithmetic puts it, and only the cards on or near the screen exist, so a list of
  // thousands costs what a screenful does and moving never asks the browser to measure anything.
  // o: n cards, make(i) -> element, px/py the pitch between cards, and either across (a rail: one
  // line running sideways) or cols per line. see: lines that fill the screen, built at once;
  // back/ahead: lines kept around the focus, built after the frame, in one go: making a card is cheap,
  // the redraw after each batch is not (building a few at a time made moving down half as fast again).
  function Strip(host, o) { this.host = host; this.o = o; this.per = o.across ? 1 : o.cols; this.els = {}; this.at = 0; var s = this; this.settle = function () { s.keep(o.back, o.ahead, true); }; }
  Strip.prototype.line = function (i) { return Math.floor(i / this.per); };
  Strip.prototype.show = function (i) { this.at = i; this.keep(1, this.o.see, false); later(this.settle); return this.els[i]; };
  Strip.prototype.keep = function (back, ahead, evict) {
    var l = this.line(this.at), a = Math.max(0, l - back) * this.per, b = Math.min(this.o.n, (l + ahead + 1) * this.per) - 1, frag = null, i, el;
    if (evict) for (i in this.els) if (+i < a || +i > b) this.drop(+i);
    for (i = a; i <= b; i++) {
      if (this.els[i]) continue;
      el = this.els[i] = this.o.make(i);
      el.style.left = (this.o.across ? i : i % this.per) * this.o.px + 'px';
      el.style.top = (this.o.across ? 0 : this.line(i) * this.o.py) + 'px';
      if (this.o.w) el.style.width = this.o.w + 'px';
      (frag || (frag = document.createDocumentFragment())).appendChild(el);
    }
    if (frag) this.host.appendChild(frag);
  };
  Strip.prototype.drop = function (i) {
    var el = this.els[i], im = el.querySelector('img.art'); delete this.els[i];
    if (previewCard === el) teardownPreview();
    if (focusEl === el) focusEl = null;
    if (im && !im.complete) im.removeAttribute('src');   // a picture still on its way for a card that is gone
    this.host.removeChild(el);
  };
  Strip.prototype.clear = function () {   // its queued settling goes too: it would draw into the list that takes this one's place
    var q = workQ.indexOf(this.settle); if (q >= 0) workQ.splice(q, 1);
    for (var i in this.els) this.drop(+i);
  };
  Strip.prototype.refresh = function () { for (var i in this.els) this.els[i]._refresh(); };
  var focusEl = null;   // the one card drawn as focused, in whichever view
  function focusCard(el) { if (focusEl === el) return; if (focusEl) focusEl.classList.remove('focus'); focusEl = el || null; if (el) el.classList.add('focus'); }
  // Slide a list to x,y. snap: no glide, for a jump longer than the cards kept around the focus.
  function slide(el, x, y, snap) { el.style.transition = snap ? 'none' : ''; el.style.transform = 'translate3d(' + (-x) + 'px,' + (-y) + 'px,0)'; }
  // The scroll position that shows top..top+h in a view of height vh: the least move, 30px clear of the edges.
  function scrollFor(y, top, h, vh) { if (top - 30 < y) return Math.max(0, top - 30); if (top + h + 30 > y + vh) return Math.max(0, top + h + 30 - vh); return y; }
  var VIEW_H = {};   // measured heights of the scrolling boxes, which only a resize changes
  function viewH(key, sel) { return VIEW_H[key] || (VIEW_H[key] = $(sel).clientHeight || 600); }
  function onResize() { VIEW_H = {}; libSig = ''; if (B.view === 'library') renderLibrary(true); else if (B.view === 'home') paintFocus(); else if (B.view === 'episodes') renderEpisodes(); }
  window.addEventListener('resize', onResize);
  // Ratings, ticks, bars and badges arrive or change after a card is drawn, so they sit in layers of
  // their own (marks: selector -> what it shows), rewritten only when they differ.
  function marked(el, marks) {
    var parts = Object.keys(marks).map(function (sel) { return { box: el.querySelector(sel), html: marks[sel], now: '' }; });
    el._refresh = function () { parts.forEach(function (p) { var h = p.html(); if (h !== p.now) { p.now = h; p.box.innerHTML = h; } }); };
    el._refresh(); return el;
  }
  function refreshCards() { rows.forEach(function (r) { r.strip.refresh(); }); if (libStrip) libStrip.refresh(); if (epStrip) epStrip.refresh(); }

  // ---- home ----
  // rows: the rails in order. Each is keyed (Continue watching, a season) and keeps its DOM through a
  // refresh unless its own titles changed, so another server joining or a poll landing redraws only
  // what is new; the focus stays on the title it was on.
  var rows = [], homeScrollY = 0, epScrollY = 0, setScrollY = 0;
  var POSTER_RAIL = { w: 158, px: 176, h: 285, see: 7 }, EP_RAIL = { w: 246, px: 262, h: 184, see: 5 };
  var ROW_PAD = 60, ROW_HEAD = 32, ROW_GAP = 34, HOME_TOP = 26;   // the CSS of .row, .row-title and #home-rows
  // Season rails are appended, one series at a time, until the list reaches uptoRow + buffer: a
  // library of hundreds of series starts with a few rows and grows as focus moves down.
  var homePendingSeries = [], homeSeriesIdx = 0, homeOld = {}, HOME_CHUNK_ROWS = 8;
  function ensureHomeRendered(uptoRow) {
    while (rows.length <= uptoRow + 2 && homeSeriesIdx < homePendingSeries.length) seasonSpecs(homePendingSeries[homeSeriesIdx++]).forEach(addRow);
  }
  // follow: back from playing the title in focus, which may have moved to another row (a finished one
  // played again leaves Recently watched for Continue watching): the focus goes with it.
  function renderHome(follow) {
    var host = $('#home-rows'); if (!host) return;
    var was = rows[B.focus.row], wasId = was && was.ids[B.focus.col], wasY = was ? was.top : 0;
    homeOld = {}; rows.forEach(function (r) { homeOld[r.key] = r; }); rows = [];
    HERO_ITEMS = (viewStyle === 'posters') ? heroItems() : [];
    renderHero(); // Netflix-style rotating billboard (posters mode); the first child of #home-rows
    addRow({ key: 'cw', title: 'Continue watching', resume: true, entries: mergedResume() });
    addRow({ key: 'added', title: 'Recently added', entries: recentlyAdded() });
    addRow({ key: 'watched', title: 'Recently watched', entries: recentlyWatched() });
    if (!rows.length && CATALOG.length) addRow({ key: 'catalog', title: catalogLabel, entries: CATALOG.map(function (it) { return { item: it, frac: 0 }; }) });
    // "Episodes below, broken up by series" (user #25), one landscape-episode rail PER SEASON.
    homePendingSeries = (viewStyle === 'posters') ? LIB.filter(isSeriesCard) : [];
    homeSeriesIdx = 0;
    ensureHomeRendered(HOME_CHUNK_ROWS);
    var at = was ? rowAt(was.key) : -1;
    while (was && was.series && at < 0 && homeSeriesIdx < homePendingSeries.length) { ensureHomeRendered(rows.length); at = rowAt(was.key); }
    Object.keys(homeOld).forEach(function (k) { homeOld[k].strip.clear(); host.removeChild(homeOld[k].el); }); homeOld = {};
    var empty = $('#home-empty'), none = !rows.length && !HERO_ITEMS.length;
    if (none && !empty) { empty = document.createElement('div'); empty.id = 'home-empty'; empty.textContent = 'Nothing here yet.'; host.appendChild(empty); }
    else if (!none && empty) host.removeChild(empty);
    var c = at >= 0 ? rows[at].ids.indexOf(wasId) : -1;
    if (follow && was && c < 0) for (var i = 0; i < rows.length && c < 0; i++) { c = rows[i].ids.indexOf(wasId); if (c >= 0) at = i; }
    if (at >= 0) B.focus = { row: at, col: c >= 0 ? c : B.focus.col };
    clampFocus(); paintFocus(!!was && at >= 0 && rows[at].top !== wasY);   // rows came or went above it: stay put on screen
  }
  function rowAt(key) { for (var i = 0; i < rows.length; i++) if (rows[i].key === key) return i; return -1; }
  // Add the next rail: the one already on the page under this key if there is one, its cards rebuilt
  // only when its titles differ. Rows are absolute boxes, so order on the page needs no DOM moves.
  function addRow(spec) {
    if (!spec.entries.length) return;
    var kind = spec.series ? EP_RAIL : POSTER_RAIL, r = homeOld[spec.key], prev = rows[rows.length - 1];
    var item = function (en) { return spec.series ? en : en.item; };
    var ids = spec.entries.map(function (en) { return item(en).id; });
    var sig = spec.entries.map(function (en) { var it = item(en); return it.id + '|' + (it.epTitle || it.title) + '|' + it.subtitle; }).join('\n');
    if (r) delete homeOld[spec.key];
    else {
      r = { key: spec.key, el: mk('div', 'row'), rail: mk('div', 'rail' + (spec.series ? ' rail-ep' : '')), head: mk('div', 'row-title'), col: 0, tx: 0, sig: null, strip: null };
      r.el.style.height = ROW_HEAD + kind.h + 'px'; r.el.appendChild(r.head); r.el.appendChild(r.rail);
      $('#home-rows').appendChild(r.el);
    }
    var top = prev ? prev.top + prev.h + ROW_GAP : HOME_TOP + (HERO_ITEMS.length ? heroH() + ROW_GAP : 0);
    if (r.top !== top) { r.top = top; r.el.style.top = top + 'px'; }
    r.h = ROW_HEAD + kind.h; r.kind = kind; r.series = spec.series || null; r.entries = spec.entries; r.ids = ids;
    if (r.title !== spec.title) { r.title = spec.title; r.head.innerHTML = (spec.resume ? '<span class="cw">&#9654; </span>' : '') + esc(spec.title); }
    if (r.sig !== sig) {
      r.sig = sig; if (r.strip) r.strip.clear();
      r.strip = new Strip(r.rail, { n: ids.length, across: true, px: kind.px, see: kind.see, back: 4, ahead: kind.see + 4, make: function (i) { return spec.series ? homeEpCard(r, i) : homeCard(r, i); } });
      r.col = Math.min(r.col, ids.length - 1); railTo(r, r.col, true);
    } else r.strip.refresh();
    rows.push(r);
  }
  // "Broken up by series" (user #25), and ONE RAIL PER SEASON so a long show is not a single
  // giant scroll. A single-season show keeps its plain name.
  function seasonSpecs(card) {
    var byS = {}, order = [];
    card.episodes.forEach(function (e) { var s = e.season || 0; if (!byS[s]) { byS[s] = []; order.push(s); } byS[s].push(e); });
    order.sort(function (a, b) { return a - b; });
    return order.map(function (s) { return { key: 's:' + normSeries(card.series) + ':' + s, title: order.length > 1 ? (card.title + ' \u00b7 Season ' + s) : card.title, series: card, entries: byS[s] }; });
  }
  function homeCard(r, i) {
    var it = r.entries[i].item || {}, el = mk('div', 'card'); el.innerHTML = cardMarkup(it);
    marked(el, { '.bdg': function () { return cardBadges(it, r.entries[i]); } });
    loadArt(it.id, el.querySelector('.art'), 'card', ART_TILE);
    el.addEventListener('click', function () { B.focus = { row: rows.indexOf(r), col: i }; paintFocus(); homeOk(); });
    return el;
  }
  function homeEpCard(r, i) {
    var ep = r.entries[i], el = mk('div', 'card epcard');
    el.innerHTML = '<div class="ec-thumb"><div class="ph" style="background-image:' + gradFor(ep.hue) + '"></div><img class="art" decoding="async"><div class="ec-play">&#9654;</div><div class="bdg"></div></div>' +
      '<div class="cap"><div class="t">' + esc(ep.epTitle || ('Episode ' + (ep.epnum || (i + 1)))) + '</div><div class="s">' + esc(seLabelOf(ep) || '') + '</div></div>';
    marked(el, { '.bdg': function () { return stateBadges(ep, seenOf(ep.id)); } });
    loadArt(ep.id, el.querySelector('.art'), '', ART_EP);
    el.addEventListener('click', function () { B.focus = { row: rows.indexOf(r), col: i }; paintFocus(); homeOk(); });
    return el;
  }
  // OK on the focused Home card: an episode plays, a movie opens its page.
  function homeOk() {
    var r = rows[B.focus.row], en = r && r.entries[B.focus.col]; if (!en) return;
    if (!r.series) { playFromHome(en.item, en.frac, en.watched); return; }
    playSelected({ id: en.id, title: (r.series.title || '') + ' \u00b7 ' + (seLabelOf(en) || ('Episode ' + (en.epnum || ''))), subtitle: en.epTitle || '', hue: en.hue, imdb: r.series.imdb, season: en.season, epnum: en.epnum, inProgress: en.inProgress, streamable: en.streamable, readiness: en.readiness }, resumeSecOf(en.id));
  }
  // ---- home hero: a Netflix-style rotating billboard (posters mode only) ----
  function heroH() { return Math.max(340, Math.round(window.innerHeight * 0.56)); }
  var heroIds = '', heroBtns = [], HERO_ITEMS = [], heroIdx = 0, heroBtn = 0, homeHeroOn = false, heroTimer = null, HERO_ROTATE_MS = 7000;
  function heroItems() {
    var pool = LIB.filter(function (c) { return catOf(c) !== 'other'; });
    var withDesc = pool.filter(function (c) { return (c.description || (c._rep && c._rep.description)); });
    return (withDesc.length >= 3 ? withDesc : pool).slice(0, 6);
  }
  // A grouped library card -> a playable/detail item (shared by the library grid and the hero).
  function cardToItem(card) {
    var rep = card._rep || card;
    var it = { id: rep.id, title: card.title, subtitle: card.subtitle, hue: card.hue, imdb: card.imdb, score: card.score, cert: card.cert, kids: card.kids, year: card.year || rep.year, _rep: rep, description: card.description || rep.description };
    if (card.series && card.episodes && card.episodes.length) { it.type = 'show'; it.series = card.series; it.episodes = card.episodes; }
    else it.type = card.type || 'movie';
    return it;
  }
  function renderHero() {
    var host = $('#home-rows'), h = $('#home-hero'), ids = HERO_ITEMS.map(function (c) { return c.id; }).join('\n');
    if (!HERO_ITEMS.length) { stopHeroRotation(); homeHeroOn = false; heroIds = ''; if (h) host.removeChild(h); return; }
    if (h && ids === heroIds) { startHeroRotation(); return; }   // the same titles: the one on show stays
    heroIds = ids; if (h) host.removeChild(h);
    if (heroIdx >= HERO_ITEMS.length) heroIdx = 0;
    h = document.createElement('div'); h.id = 'home-hero'; h.style.height = heroH() + 'px';
    h.innerHTML = '<div class="hh-bg" id="hh-bg"></div><div class="hh-scrim"></div>' +
      '<div class="hh-info"><div class="hh-eyebrow" id="hh-eyebrow"></div><div class="hh-title" id="hh-title"></div>' +
      '<div class="hh-meta" id="hh-meta"></div><div class="hh-desc" id="hh-desc"></div>' +
      '<div class="hh-actions" id="hh-actions"><div class="hh-btn" data-b="0"><span class="ic">&#9654;</span>Play</div>' +
      '<div class="hh-btn" data-b="1"><span class="ic">&#9432;</span>More Info</div></div></div><div class="hh-dots" id="hh-dots"></div>';
    host.insertBefore(h, host.firstChild); heroBtns = $$('#home-hero .hh-btn');
    heroBtns.forEach(function (el) { el.addEventListener('click', function () { heroBtn = +el.getAttribute('data-b'); heroActivate(); }); });
    showHeroItem(heroIdx);
    startHeroRotation();
  }
  function showHeroItem(idx) {
    var card = HERO_ITEMS[idx]; if (!card) return; var it = cardToItem(card);
    var eb = $('#hh-eyebrow'); if (eb) eb.textContent = (it.episodes ? 'Series' : 'Film');
    var t = $('#hh-title'); if (t) t.textContent = it.title || '';
    var meta = $('#hh-meta');
    if (meta) {
      meta.innerHTML = ''; var yr = yearOf(it); if (yr) meta.appendChild(mk('span', 'dt-tag', yr));
      var ct = certOf(it); if (ct) meta.appendChild(mk('span', 'dt-cert' + (isKidsCert(ct) ? ' kids' : ''), ct));
      var sn = seasonCountOf(it); if (sn) meta.appendChild(mk('span', 'dt-tag', sn + ' Season' + (sn > 1 ? 's' : '')));
      var q = qualityOf(it); if (q) meta.appendChild(mk('span', 'dt-badge', q));
      var sc = scoreOf(it); if (sc) { var st = mk('span', 'dt-score', ''); st.innerHTML = '<span>&#9733;</span>' + esc(sc); meta.appendChild(st); }
    }
    var d = $('#hh-desc'); var desc = it.description || ''; if (d) { d.textContent = desc; d.style.display = desc ? '' : 'none'; }
    var dots = $('#hh-dots'); if (dots) { dots.innerHTML = ''; if (HERO_ITEMS.length > 1) HERO_ITEMS.forEach(function (_, i) { var dt = document.createElement('span'); dt.className = 'hh-dot' + (i === idx ? ' on' : ''); dots.appendChild(dt); }); }
    loadArt((it._rep && it._rep.id) || it.id, $('#hh-bg'), ['backdrop', ''], ART_WIDE);   // the last picture stays up until this one is in
    paintHero();
  }
  function paintHero() { heroBtns.forEach(function (el, i) { el.classList.toggle('focus', homeHeroOn && i === heroBtn); }); }
  function startHeroRotation() { stopHeroRotation(); if (HERO_ITEMS.length < 2) return; heroTimer = setInterval(function () { if (homeHeroOn || homeScrollY > 0 || B.view !== 'home' || !B.shown) return; heroIdx = (heroIdx + 1) % HERO_ITEMS.length; showHeroItem(heroIdx); }, HERO_ROTATE_MS); }
  function stopHeroRotation() { if (heroTimer) { clearInterval(heroTimer); heroTimer = null; } }
  function heroActive() { return HERO_ITEMS.length > 0; }
  function enterHero() { userMoved = true; B.onNav = false; homeHeroOn = true; heroBtn = 0; paintFocus(); }
  function heroMove(d) { heroBtn = Math.max(0, Math.min(1, heroBtn + d)); paintHero(); }
  function heroActivate() {
    var card = HERO_ITEMS[heroIdx]; if (!card) return; var it = cardToItem(card);
    if (heroBtn === 1) { openDetail(it, { state: 'home', hero: true }); return; }
    if (it.episodes && it.episodes.length) { var nx = nextEpisodeFor(it); if (nx.ep) playSelected(epPlayItemFor(nx.ep, it), nx.resumeSec || 0); }
    else playSelected(it, resumeSecOf(it.id));
  }
  // Score + cert are per SERIES, shared by every card of a show (home rail, library grid,
  // detail) and cached by a series key, so we never re-look-up the same series once per
  // episode. metaFor
  // resolves series/imdb from the item, its _rep, or PATH_META - so a continue-watching
  // row (which carries only a path) still shows its show's rating + MPAA, same as the grid.
  function metaFor(it) {
    var rep = it._rep || {}, m = PATH_META[it.id] || (rep.id ? PATH_META[rep.id] : null) || {};
    return { series: it.series || rep.series || m.series || '', imdb: it.imdb || rep.imdb || m.imdb || '' };
  }
  function scoreKey(it) { var m = metaFor(it); return m.series ? ('s:' + (m.imdb || m.series.toLowerCase())) : ('m:' + (m.imdb || (it._rep && it._rep.id) || it.id || '')); }
  function certKey(it) { return metaFor(it).imdb || ''; }
  function scoreOf(it) { if (it.score) return it.score; var e = cmetaGet('score', scoreKey(it)); return (e && e.v) || ''; }
  function certOf(it) { if (it.cert) return it.cert; var k = certKey(it); if (!k) return ''; var e = cmetaGet('cert', k); return (e && e.v) || ''; }
  function scoreHTML(it) { var s = scoreOf(it); return s ? ('<div class="score"><span class="st">&#9733;</span>' + esc(s) + '</div>') : ''; }
  function certBadge(it) { var c = certOf(it); return c ? ('<div class="certb' + (isKidsCert(c) ? ' kids' : '') + '">' + esc(c) + '</div>') : ''; }
  // Downloading badge: a series card shows how many episodes are still fetching
  // ("N downloading"), a movie/episode shows its readiness % (or a plain
  // "Downloading" when the % is unknown, e.g. a non-sequential torrent). "" when
  // the item is complete.
  function dlBadge(it) {
    if (!it || !it.inProgress) return '';
    var txt = (it.dlCount > 0) ? (it.dlCount + ' downloading')
      : (it.readiness != null ? (Math.round(it.readiness * 100) + '%') : 'Downloading');
    return '<div class="dlbadge">&#8681; ' + txt + '</div>';
  }
  // "Damaged" on a title whose file is broken (BROKEN); a series card counts its damaged episodes.
  function brokenBadge(it) {
    if (!it) return '';
    if (it.brokenCount > 0) return '<div class="bkbadge">&#9888; ' + it.brokenCount + ' damaged</div>';
    var id = (it._rep && it._rep.id) || it.id;
    if (it.series && it.episodes && it.episodes.length > 1) return ''; // a series card with no damaged episode
    return (it.broken || BROKEN[id]) ? '<div class="bkbadge">&#9888; Damaged</div>' : '';
  }
  function brokenMessage(id, label) {
    var r = BROKEN[id];
    return 'Can\u2019t play ' + (label || 'this title') + ': ' + (r === 'incomplete'
      ? 'part of the file was never downloaded.'
      : 'the file is empty, it was never downloaded.') + ' Try downloading it again.';
  }
  // The layer over a tile's picture: rating, certificate, downloading / damaged, tick, progress bar.
  function cardBadges(it, en) { return scoreHTML(it) + certBadge(it) + stateBadges(it, en); }
  function stateBadges(it, en) {
    return dlBadge(it) + brokenBadge(it) + (en.watched ? '<div class="watched" title="Watched">&#10003;</div>' : '') +
      (!en.watched && en.frac > 0.02 && en.frac < FINISH_FRAC ? '<div class="pbar"><i style="width:' + Math.round(en.frac * 100) + '%"></i></div>' : '');
  }
  // How far a title has been watched, for its tick or bar.
  function seenOf(id) { var p = progOf(id), w = p ? isFinished(p.progress, p.duration) : false; return { frac: w ? 1 : ((p && p.duration) ? p.progress / p.duration : 0), watched: w }; }
  function cardMarkup(it) {
    return '<div class="thumb"><div class="ph" style="background-image:' + gradFor(it.hue) + '"></div><img class="art" decoding="async">' +
      '<div class="play">&#9654;</div><div class="bdg"></div></div>' +
      '<div class="cap"><div class="t">' + esc(it.title || 'Untitled') + '</div><div class="s">' + esc(it.subtitle || '') + '</div></div>';
  }
  // List-mode row for the library (compact, text-forward - the alternative to the poster card).
  // Reuses the shared score/cert markup and the same .art loader so the data + badges stay
  // identical to the poster view; only the layout differs.
  function listMarkup(it) {
    // A series opens its episode list (it does not play directly), so it gets a
    // "drill in" chevron; a movie/clip that plays keeps the play triangle. This is
    // the list's series-vs-movie distinction.
    var isSeries = !!(it.series || it.type === 'show');
    return '<div class="lr-thumb' + (isSeries ? ' stacked' : '') + '"><div class="ph" style="background-image:' + gradFor(it.hue) + '"></div><img class="art" decoding="async"><div class="bdg"></div></div>' +
      '<div class="lr-body"><div class="lr-title">' + esc(it.title || 'Untitled') + '</div>' +
      (it.subtitle ? '<div class="lr-sub' + (isSeries ? ' eps' : '') + '">' + esc(it.subtitle) + '</div>' : '') +
      '<div class="lr-seen"></div></div><div class="lr-meta"><span class="lr-marks"></span>' +
      (isSeries ? '<span class="lr-go lr-go-eps" title="Browse episodes">&#10095;</span>' : '<span class="lr-go" title="Play">&#9654;</span>') + '</div>';
  }
  function clampFocus() {
    if (!rows.length) { B.focus = { row: 0, col: 0 }; return; }
    B.focus.row = Math.max(0, Math.min(rows.length - 1, B.focus.row));
    B.focus.col = Math.max(0, Math.min(rows[B.focus.row].ids.length - 1, B.focus.col));
  }
  var navState = '';
  function paintNav() {
    var s = B.tab + '|' + B.onNav; if (s === navState) return; navState = s;
    navEls.forEach(function (el) { var t = +el.getAttribute('data-idx'); el.classList.toggle('sel', t === B.tab); el.classList.toggle('focus', B.onNav && t === B.tab); });
  }
  // Put card col of a rail in its place: at a fixed inset, the card before it half cut by the left
  // edge (where you came from). Column 0 keeps the rail's own inset.
  function railTo(r, col, snap) {
    var tx = col > 0 ? (ROW_PAD + (col - 1) * r.kind.px + Math.round(r.kind.w / 2)) : 0;
    r.col = col; if (tx === r.tx && !snap) return;
    r.tx = tx; slide(r.rail, tx, 0, snap);
  }
  // Rails near the focused one have the cards that show (the focused one, its margins too); the ones
  // left behind give theirs up.
  function homeSettle() {
    var f = (B.onNav || homeHeroOn) ? 0 : B.focus.row;
    rows.forEach(function (r, i) {
      if (i < f - 2 || i > f + 4) r.strip.clear();
      else if (i !== f && i >= f - 1 && i <= f + 3) { r.strip.at = r.col; r.strip.keep(1, r.kind.see, false); }
    });
  }
  function homeScrollTo(y, snap) { if (y === homeScrollY && !snap) return; homeScrollY = y; slide($('#home-rows'), 0, y, snap); }
  // snap: redraw in place (a refresh), no glide.
  function paintFocus(snap) {
    paintNav(); paintHero(); later(homeSettle);
    if (B.onNav || homeHeroOn || !rows.length) { // nav or hero: pin the billboard at the top, no rail focus
      focusCard(null); homeScrollTo(0, snap); if (rows.length) rows[0].strip.show(rows[0].col); cancelPreview(); return;
    }
    var r = rows[B.focus.row], next = rows[B.focus.row + 1], el = r.strip.show(B.focus.col);
    if (next) { next.strip.at = next.col; next.strip.keep(1, next.kind.see, false); }   // so moving down never reveals an empty rail
    if (previewOn && previewCard !== el) teardownPreview();
    focusCard(el); railTo(r, B.focus.col);
    homeScrollTo(scrollFor(homeScrollY, r.top, r.h, viewH('home', '#home-scroll')), snap);
    if (r.series) cancelPreview(); else schedulePreview();   // an episode rail has no hover preview
  }
  // The card of rail n nearest, on screen, to the focused card of rail r: rails differ in length,
  // card width and scroll, so the same index is rarely the same place.
  function nearestCol(r, n) {
    var x = r.col * r.kind.px - r.tx + r.kind.w / 2;
    return Math.max(0, Math.min(n.ids.length - 1, Math.round((x + n.tx - n.kind.w / 2) / n.kind.px)));
  }
  function moveFocus(dr, dc) {
    userMoved = true;
    if (!rows.length) return;
    cancelPreview();   // a preview can never start for the card we are leaving
    if (dr) {
      ensureHomeRendered(B.focus.row + dr + 2); // grow the row list as focus scrolls down
      var nr = Math.max(0, Math.min(rows.length - 1, B.focus.row + dr));
      if (nr !== B.focus.row) B.focus = { row: nr, col: nearestCol(rows[B.focus.row], rows[nr]) };
    }
    B.focus.col += dc;
    clampFocus(); paintFocus();
  }

  // ---- library / kids ----
  var LIB = [], LIB_SHOWN = [], libFocus = 0, libCols = 6, libMode = 'all', libStrip = null, libSig = '', libScrollY = 0;
  // Library sub-segmentation (only in libMode 'all'): a pill row under the top nav splits the
  // grid into Movies / TV Series / Other. libZone is the vertical focus zone in the library
  // view: 'nav' (top tabs) -> 'cat' (this pill row) -> 'grid'.
  var libCat = 'movies', libZone = 'grid';
  // The library segment pills. 'newest' is a cross-type "what's new" filter (last 60 days, newest
  // first); the rest segment by type. 'newest' leads the row so it is the first option in the library.
  var LIB_CATS = [{ key: 'newest', label: 'Newest' }, { key: 'movies', label: 'Movies' }, { key: 'series', label: 'TV Series' }, { key: 'other', label: 'Other' }];
  // Currently-downloading (in-progress) items, as individual cards for the Downloading
  // tab. The tab is hidden whenever this is empty (updateDownloadTab). d.inProgress rides
  // on the same /mock-receiver/library response, so no server change is needed.
  var DOWNLOADING = [], PATH_META = {}, ITEM = {};   // ITEM: id -> its library item
  function toDownloadCard(it) { return { id: it.id, title: it.title, subtitle: it.subtitle, hue: it.hue, imdb: it.imdb, type: it.type, series: it.series, year: it.year, inProgress: true, readiness: it.readiness, _rep: it }; }
  function libItems() {
    if (libMode === 'downloading') return DOWNLOADING;
    if (libMode === 'search') return searchLib();
    if (libMode === 'kids') return LIB.filter(function (c) { return c.kids || (c._rep && c._rep.kids); });
    if (libCat === 'newest') return LIB.filter(withinNewest).sort(function (a, b) { return (b.added || 0) - (a.added || 0); }); // cross-type: last 60 days, newest first
    return LIB.filter(function (c) { return catOf(c) === libCat; }); // the library grid is segmented by type
  }
  // A grouped card's category for the segmentation: an unmatched "Other" file (sentinel
  // _UNCATAGORIZED_/_HOMEMOVIE_, flagged in normalizeLibrary) vs a series (show) vs a movie.
  function catOf(c) {
    if (c.other || (c._rep && c._rep.other)) return 'other';
    if (c.type === 'show' || c.series) return 'series';
    return 'movies';
  }
  // Pill counts. Type pills (movies/series/other) count their whole type; the 'newest' pill counts,
  // across all types, the titles added in the last 60 days. A pill with a 0 count is hidden (visCats),
  // so 'Newest' only appears once something has been added recently.
  function catCounts() { var n = { newest: 0, movies: 0, series: 0, other: 0 }; LIB.forEach(function (c) { n[catOf(c)]++; if (withinNewest(c)) n.newest++; }); return n; }
  // Categories that actually have titles, in display order. Empty ones are hidden (like the
  // Downloading tab), so left/right on the pill row never lands on an empty segment.
  function visCats() { var n = catCounts(); return LIB_CATS.filter(function (c) { return n[c.key] > 0; }).map(function (c) { return c.key; }); }
  // If the active category has no titles (e.g. a kids-only library has no Movies), fall to the
  // first non-empty one so the grid is never needlessly blank.
  function ensureCat() { var n = catCounts(); if (n[libCat] > 0) return; var v = visCats(); if (v.length) libCat = v[0]; }
  // ---- search: a letter pad over the library grid, which shows what matches as it is typed ----
  var query = '', padEls = null, padAt = [0, 0];   // padAt: row, column of the pad's focus
  var PAD = ['ABCDEFGHIJKLM'.split(''), 'NOPQRSTUVWXYZ'.split(''), '1234567890'.split('').concat('Space', 'Delete', 'Clear')];
  // Titles compare by their letters and digits alone, so neither spaces, punctuation nor accents
  // need typing. A card keeps its title in that form, with where each word starts in it.
  function searchWords(s) { return ('' + s).toLowerCase().replace(/&/g, ' and ').normalize('NFD').replace(/[\u0300-\u036f'\u2019]/g, '').split(/[^a-z0-9]+/).filter(Boolean); }
  // How well what c is called matches: 0 it starts with the query, 1 a later word does, 2 the query is
  // inside a word (from three letters on: fewer are inside nearly every title), -1 not at all.
  function matchRank(c, name, q) {
    if (c._findOf !== name) {
      c._findOf = name; c._find = ''; c._starts = [];
      searchWords(name).forEach(function (w) { c._starts.push(c._find.length); c._find += w; });
    }
    if (c._find.indexOf(q) === 0) return 0;
    for (var i = 1; i < c._starts.length; i++) if (c._find.substr(c._starts[i], q.length) === q) return 1;
    return q.length > 2 && c._find.indexOf(q) > 0 ? 2 : -1;
  }
  // Series and movies by title, then the series that have an episode of that name (from three letters
  // on, where a word starts): such a card says which episode it is there for, and opens at it.
  function searchLib() {
    var q = searchWords(query).join(''), by = [[], [], [], []]; if (!q) return [];
    LIB.forEach(function (c) {   // LIB is in title order
      var r = matchRank(c, c.title, q); if (r >= 0) { by[r].push(c); return; }
      if (q.length < 3 || !isSeriesCard(c)) return;
      var hits = c.episodes.filter(function (e) { var m = (e.epTitle && !/^episode \d+$/i.test(e.epTitle)) ? matchRank(e, e.epTitle, q) : -1; return m === 0 || m === 1; });
      if (!hits.length) return;
      var h = {}; for (var k in c) h[k] = c[k];
      h.hit = hits[0].id; h.subtitle = hits.length > 1 ? hits.length + ' episodes match' : hits[0].subtitle;
      by[3].push(h);
    });
    return by[0].concat(by[1], by[2], by[3]);
  }
  function renderPad() {
    var host = $('#lib-pad'); if (!host) return;
    host.style.display = libMode === 'search' ? '' : 'none'; if (libMode !== 'search') return;
    if (!padEls || !host.firstChild) {
      host.innerHTML = '<div class="pad-keys"></div><div class="pad-q"></div>';
      padEls = PAD.map(function (row, r) {
        return row.map(function (k, c) {
          var el = mk('span', 'pad-key' + (k.length > 1 ? ' word' : ''), k);
          el.addEventListener('click', function () { padAt = [r, c]; libZone = 'pad'; B.onNav = false; padPress(k); });
          return host.firstChild.appendChild(el);
        });
      });
    }
    var q = host.lastChild; q.textContent = query || 'Search'; q.classList.toggle('empty', !query);
  }
  function paintPad() {
    if (libMode !== 'search' || !padEls) return;
    padEls.forEach(function (row, r) { row.forEach(function (el, c) { el.classList.toggle('focus', libZone === 'pad' && r === padAt[0] && c === padAt[1]); }); });
  }
  function padPress(k) {
    if (k === 'Clear') query = ''; else if (k === 'Delete') query = query.slice(0, -1);
    else if (query.length < 30) query += (k === 'Space') ? (query && !/ $/.test(query) ? ' ' : '') : (query && !/ $/.test(query) ? k.toLowerCase() : k);
    userMoved = true; libFocus = 0; renderLibrary();
  }
  function padMove(dr, dc) {
    var r = padAt[0] + dr;
    if (r < 0) { setLibZone('nav'); return; }
    if (r >= PAD.length) { if (LIB_SHOWN.length) setLibZone('grid'); return; }
    padAt = [r, (padAt[1] + dc + PAD[r].length) % PAD[r].length]; paintPad();
  }
  // What lies between the tabs and the grid: the pills, the letter pad, or nothing.
  function libTop() { return { all: 'cat', search: 'pad' }[libMode] || 'nav'; }
  var catEls = [], catSig = '';
  function renderCats() {
    var host = $('#lib-cats'), n = catCounts(); if (!host) return;
    var cats = (libMode === 'all') ? LIB_CATS.filter(function (c) { return n[c.key]; }) : []; // only the plain Library is segmented; an empty category is hidden
    var sig = cats.map(function (c) { return c.key + n[c.key]; }).join(); if (sig === catSig) return; catSig = sig;
    host.style.display = cats.length ? '' : 'none'; host.innerHTML = '';
    catEls = cats.map(function (c) {
      var el = mk('span', 'lib-cat', c.label + ' (' + n[c.key] + ')'); el._cat = c.key;
      el.addEventListener('click', function () { setCat(c.key, false); });
      return host.appendChild(el);
    });
  }
  function paintCats() { catEls.forEach(function (el) { el.classList.toggle('sel', el._cat === libCat); el.classList.toggle('focus', libZone === 'cat' && el._cat === libCat); }); }
  function catStep(dir) { var v = visCats(); if (!v.length) return; var cur = v.indexOf(libCat); if (cur < 0) { setCat(v[0], false); return; } setCat(v[Math.max(0, Math.min(v.length - 1, cur + dir))], false); }
  // Switch the active category. Moving focus across the pill row filters live (segmented-control
  // behaviour). enterGrid drops straight into the grid (down/OK from the pill row).
  function setCat(key, enterGrid) {
    libCat = key; libFocus = 0;
    libZone = enterGrid ? 'grid' : 'cat'; B.onNav = false; userMoved = true;
    renderLibrary(); // rebuilds LIB_SHOWN for the new category and repaints the pills + grid
  }
  function setLibZone(z) {
    libZone = z; B.onNav = (z === 'nav');
    if (z !== 'nav') userMoved = true;
    if (z === 'grid' && libFocus >= LIB_SHOWN.length) libFocus = Math.max(0, LIB_SHOWN.length - 1);
    paintLib();
  }
  // Rebuild the browse catalogs from the normalized library items. /mock-receiver/library
  // has no delta gate (always the full current list), so this is safe to re-apply on a
  // timer / on becoming visible - that is what keeps Recently-added + Library fresh.
  function applyLibraryItems(items) {
    items = items || [];
    LIB = groupCatalog(items); hydrateMeta(LIB);
    BROKEN = {}; items.forEach(function (it) { if (it.broken && !it.inProgress) BROKEN[it.id] = it.broken; });
    var seen = {};
    DOWNLOADING = items.filter(function (it) { if (!it.inProgress || seen[it.id]) return false; seen[it.id] = 1; return true; }).map(toDownloadCard);
    RECENTLY_ADDED = items.filter(function (it) { return !it.inProgress; }).slice(0, 60);
    // path -> {series, imdb}, so a card that carries only a path (a continue-watching
    // progress row) can still resolve its show's score/cert, shared with every other page.
    PATH_META = {}; ITEM = {}; items.forEach(function (it) { ITEM[it.id] = it; });
    items.forEach(function (it) { if (it.id) PATH_META[it.id] = { series: it.series || '', imdb: it.imdb || '' }; });
    updateDownloadTab();
    warmArt();   // keep every title's picture on this TV, so category-switch / scroll is instant
  }
  function updateDownloadTab() {
    var n = DOWNLOADING.length;
    navEls.forEach(function (el) {
      if (el.getAttribute('data-idx') !== '3') return;
      el.hidden = (n === 0);
      el.textContent = n > 0 ? ('Downloading (' + n + ')') : 'Downloading';
    });
    if (n === 0 && B.view === 'library' && libMode === 'downloading') openLibrary('all');
  }
  function epSort(a, b) { if ((a.season || 0) !== (b.season || 0)) return (a.season || 0) - (b.season || 0); if ((a.epnum || 0) !== (b.epnum || 0)) return (a.epnum || 0) - (b.epnum || 0); var x = a.subtitle || '', y = b.subtitle || ''; return x < y ? -1 : x > y ? 1 : 0; }
  // Normalized series key so metadata NAME VARIANTS of one show ("Fullmetal Alchemist:
  // Brotherhood" vs "Fullmetal Alchemist Brotherhood") group into ONE card instead of
  // splitting into two (matches the server's normalizedName: lowercase, alnum only).
  function normSeries(s) { return ('' + (s || '')).toLowerCase().replace(/[^a-z0-9]+/g, ''); }
  function groupCatalog(items) {
    var seen = {}, out = [];
    items.forEach(function (it) {
      var key = (it.series ? ('s:' + normSeries(it.series)) : ('m:' + it.id));
      if (seen[key]) { seen[key].count++; seen[key].episodes.push(it); if ((it.added || 0) > seen[key].added) seen[key].added = it.added; return; } // card's "added" = newest episode (for the Newest sort)
      var card = { id: it.id, title: (it.series || it.title), subtitle: it.subtitle, hue: it.hue, series: it.series || '', imdb: it.imdb || '', type: it.type, other: !!it.other, count: 1, added: (it.added || 0), _rep: it, episodes: [it],
        inProgress: !!it.inProgress, streamable: !!it.streamable, readiness: (typeof it.readiness === 'number' ? it.readiness : null) };
      seen[key] = card; out.push(card);
    });
    out.forEach(function (c) { if (c.series) { c.episodes.forEach(function (e) { if (e.series && e.series.length > c.series.length) c.series = e.series; }); c.title = c.series; c.episodes.sort(epSort); c.count = c.episodes.length; c.subtitle = c.count + ' episode' + (c.count > 1 ? 's' : ''); c._rep = c.episodes[0]; c.id = c.episodes[0].id;
      // A series with ANY still-downloading episode must not look complete: surface it
      // downloading (badge on the card + Downloading tab) with the count of episodes
      // still fetching (readiness stays null -> the badge shows the count, not a %).
      c.brokenCount = c.episodes.filter(function (e) { return e.broken; }).length;
      var dl = c.episodes.filter(function (e) { return e.inProgress; }).length;
      c.inProgress = dl > 0; c.streamable = false; c.readiness = null; c.dlCount = dl;
    } });
    out.forEach(function (c) { c.az = (c.title || '').toLowerCase(); });
    out.sort(function (a, b) { return a.az < b.az ? -1 : 1; });
    return out;
  }
  // Auto-advance helper for the sideloaded app's LOCAL player: the server's next-episode
  // machinery is bound to a live cast session and cannot drive a WebView, so the client
  // resolves the next episode itself. Given the current episode's path, return the NEXT
  // episode of the same series from the ordered catalog (the same grouping + epSort the
  // library uses), lazily loading the full catalog if it is not in memory yet. Promise
  // resolves to {id,title,subtitle} or null (end of series / not a series / unknown).
  window.UPCAST_NEXT_EP = function (path) {
    return new Promise(function (resolve) {
      if (shuffleActive(path)) { resolve(shuffleNext(path)); return; }   // shuffle queue takes over auto-advance
      function nextIn(cat) {
        for (var i = 0; i < cat.length; i++) { var eps = cat[i].episodes; if (!eps) continue;
          for (var j = 0; j < eps.length; j++) { if (eps[j].id === path) { var nx = eps[j + 1]; resolve(nx ? { id: nx.id, title: nx.title, subtitle: nx.subtitle } : null); return true; } } }
        return false;
      }
      if (LIB.length && nextIn(LIB)) return;
      loadLibrary().then(function (j) {
        var items = Array.isArray(j) ? j : (MERGED || []);
        LIB = groupCatalog(items); if (!nextIn(LIB)) resolve(null);
      }).catch(function () { resolve(null); });
    });
  };
  // Given the just-finished episode, return the next one in the shuffled order. At the end
  // of a full pass, reshuffle ALL episodes and continue (avoiding an immediate repeat), so
  // shuffle never stops and every episode plays once per cycle.
  function shuffleNext(path) {
    var order = SHUFFLE.order, idx = -1, i;
    for (i = 0; i < order.length; i++) if (order[i].id === path) { idx = i; break; }
    var nx;
    if (idx >= 0 && idx + 1 < order.length) nx = order[idx + 1];
    else {
      var all = []; for (var k in SHUFFLE.members) all.push(SHUFFLE.members[k]);
      order = shuffled(all);
      if (order.length > 1 && order[0].id === path) { var t = order[0]; order[0] = order[1]; order[1] = t; }
      SHUFFLE.order = order; nx = order[0];
    }
    return nx ? { id: nx.id, title: nx.title, subtitle: nx.subtitle } : null;
  }
  function openLibrary(mode, focusIdx) {
    libMode = mode || 'all'; B.tab = { kids: 2, downloading: 3, search: 5 }[libMode] || 1; setView('library'); libFocus = focusIdx || 0;
    libZone = B.onNav ? 'nav' : 'grid'; // caller intent: nav (switchTab) vs straight into the grid (back from detail/episodes)
    if (libMode === 'all') ensureCat();
    // Drawn from the catalog in memory, which the minute's poll keeps current: switching tabs asks
    // the servers nothing unless that poll is overdue, and redraws only a list that is not already up.
    if (LIB.length) { renderLibrary(); refreshIfStale(); }
    else { $('#lib-grid').innerHTML = '<div class="lib-empty">Loading ' + (libMode === 'kids' ? 'kids titles' : (libMode === 'downloading' ? 'downloads' : 'library')) + '...</div>'; refreshBrowse(true); }
  }
  // A series card is complete only when EVERY episode is watched (progOf's rule, finished or seen
  // before a later finish). It took its tick from one representative episode, so a series showed
  // complete with episodes still to watch, new ones included. One pass from the last episode back,
  // the same rule as watched.Expand, so a long series (Bluey, 141) stays O(episodes).
  function seriesAllWatched(card) {
    var eps = card.episodes || [], latest = -1, i, q, own, at;
    if (!eps.length) return false;
    for (i = eps.length - 1; i >= 0; i--) {
      q = ownProgOf(eps[i].id); own = !!q && isFinished(q.progress, q.duration); at = q ? (q.at || 0) : -1;
      if (!own && !(latest > Math.max(at, +eps[i].added || 0))) return false; // never played (or added) before a later finish
      if (own && at > latest) latest = at;
    }
    return true;
  }
  function isSeriesCard(it) { return !!(it && it.series && it.episodes && it.episodes.length); }
  // One library card (poster) or row (list) for LIB_SHOWN[i], read afresh each time: a refresh can
  // put a newer record of the same title there.
  function makeLibCard(i) {
    var it = LIB_SHOWN[i], list = viewStyle === 'list', el = mk('div', list ? 'lib-row' : 'card');
    el.innerHTML = list ? listMarkup(it) : cardMarkup(it);
    var en = function () { var c = LIB_SHOWN[i]; return isSeriesCard(c) ? { frac: 0, watched: seriesAllWatched(c) } : seenOf((c._rep && c._rep.id) || c.id); }; // a series has no bar: one episode's position says nothing about it
    marked(el, list ? {
      '.bdg': function () { return stateBadges(LIB_SHOWN[i], { frac: 0, watched: en().watched }); },
      '.lr-marks': function () { return scoreHTML(LIB_SHOWN[i]) + certBadge(LIB_SHOWN[i]); },
      '.lr-seen': function () { var e = en(); return (!e.watched && e.frac > 0.02) ? '<div class="lr-bar"><i style="width:' + Math.round(e.frac * 100) + '%"></i></div>' : ''; }
    } : { '.bdg': function () { return cardBadges(LIB_SHOWN[i], en()); } });
    loadArt((it._rep && it._rep.id) || it.id, el.querySelector('.art'), 'card', ART_TILE);
    el.addEventListener('click', function () { libFocus = i; libZone = 'grid'; B.onNav = false; paintLib(); selectLib(LIB_SHOWN[i]); });
    return el;
  }
  var LIB_HEAD = 48, LIB_W = 190, LIB_PX = 210, LIB_PY = 369, LIB_CARD_H = 333, LIST_PY = 87, LIST_H = 81;   // the CSS of .lib-count, #lib-grid .card and .lib-row
  // stay: a refresh under the viewer. The focus stays on its title, wherever that is now.
  function renderLibrary(stay) {
    var grid = $('#lib-grid'); if (!grid) return;
    var list = viewStyle === 'list', was = LIB_SHOWN[libFocus];
    renderCats(); renderPad();
    LIB_SHOWN = libItems();
    if (!LIB_SHOWN.length && libMode === 'all' && LIB.length) { ensureCat(); LIB_SHOWN = libItems(); } // don't strand on an empty category
    $('#lib-count').textContent = (libMode === 'search' && !LIB_SHOWN.length) ? '' : LIB_SHOWN.length + (libMode === 'kids' ? ' kids titles' : (libMode === 'downloading' ? ' downloading' : (libMode === 'search' && LIB_SHOWN.length === 1 ? ' title' : ' titles')));
    if (stay && was) for (var i = 0; i < LIB_SHOWN.length; i++) if (LIB_SHOWN[i].id === was.id) { libFocus = i; break; }
    if (libFocus >= LIB_SHOWN.length) libFocus = Math.max(0, LIB_SHOWN.length - 1);
    var sig = [libMode, libCat, viewStyle].join() + LIB_SHOWN.map(function (c) { return '\n' + c.id + '|' + c.title + '|' + c.subtitle; }).join('');
    if (sig === libSig && libStrip) libStrip.refresh();   // the same list is already up
    else {
      libSig = sig; if (libStrip) libStrip.clear(); libStrip = null; grid.innerHTML = ''; grid.classList.toggle('list', list);
      if (LIB_SHOWN.length) {
        if (!list) libCols = Math.max(1, Math.floor(((VIEW_H.libW || (VIEW_H.libW = grid.clientWidth || 1200)) + LIB_PX - LIB_W) / LIB_PX));
        else libCols = 1;
        libStrip = new Strip(grid, { n: LIB_SHOWN.length, cols: libCols, px: LIB_PX, py: list ? LIST_PY : LIB_PY, see: list ? 7 : 1, back: list ? 6 : 1, ahead: list ? 12 : 2, make: makeLibCard });
      } else grid.innerHTML = '<div class="lib-empty">' + (libMode === 'search' ? (query ? 'Nothing in the library is called "' + esc(query) + '".' : 'Pick letters to find a movie, a series or an episode.') : newestActive() ? 'No titles added in the last 60 days.' : (libMode === 'kids' ? 'No kids titles yet.' : (libMode === 'downloading' ? 'Nothing downloading.' : 'Nothing here.'))) + '</div>';
    }
    paintLib(true);
    if (!watchedLoaded) { watchedLoaded = true; loadWatched().then(function (ok) { watchedLoaded = ok; if (ok) refreshCards(); }); }
  }
  // Every title's watched state is fetched once, with the first library drawn; the minute's poll of
  // recent plays keeps it current from there.
  var watchedLoaded = false;
  function paintLib(snap) {
    if (B.view !== 'library') { if (libStrip) { libStrip.show(0); viewH('lib', '#lib-scroll'); } return; }   // being made ready (prepLibrary)
    paintNav(); paintCats(); paintPad();
    if (!libStrip) { focusCard(null); cancelPreview(); return; }
    var inGrid = libZone === 'grid', el = libStrip.show(inGrid ? libFocus : 0), list = viewStyle === 'list';
    focusCard(inGrid ? el : null);
    var line = libStrip.line(inGrid ? libFocus : 0), vh = viewH({ all: 'lib', search: 'libSearch' }[libMode] || 'libPlain', '#lib-scroll');
    var y = line ? scrollFor(Math.max(0, libScrollY), LIB_HEAD + line * libStrip.o.py, list ? LIST_H : LIB_CARD_H, vh) : 0;
    if (y !== libScrollY) { slide($('#lib-body'), 0, y, snap || Math.abs(y - libScrollY) > vh * 2); libScrollY = y; }
    if (inGrid) schedulePreview(); else cancelPreview();
  }
  // Have the Library ready before it is asked for: drawn once Home is up and the remote is still, and
  // again when its titles change, so opening the tab shows it rather than builds it.
  function prepLibrary() {
    if (B.view !== 'home' || libMode !== 'all' || !LIB.length) return;
    if (Date.now() - lastKeyAt < 1000) { clearTimeout(prepT); prepT = setTimeout(function () { later(prepLibrary); }, 1000); return; }
    ensureCat(); libFocus = 0; renderLibrary();
  }
  var prepT = null;
  function libMove(d) { userMoved = true; if (!LIB_SHOWN.length) return; libFocus = Math.max(0, Math.min(LIB_SHOWN.length - 1, libFocus + d)); paintLib(); }
  function selectLib(card) {
    var origin = { state: 'library', libMode: libMode, libFocus: libFocus, tab: B.tab };
    var it = cardToItem(card);
    if (card.hit) { openEpisodes(it, false, card.hit); return; }   // found by an episode's name (searchLib)
    if (it.episodes && it.episodes.length) {
      // Posters mode: a Netflix-style detail page (backdrop + synopsis + Play / Episodes). List mode:
      // go straight to the (list-style) episode list - no poster hero.
      if (viewStyle === 'list') openEpisodes(it, false); else openDetail(it, origin);
      return;
    }
    openDetail(it, origin);
  }

  // ---- episodes ----
  var EPS = [], epShown = [], epFocus = 0, epSeries = null, epReturnFocus = 0, epZone = 'cards', epFromDetail = false, epPlayAct = null;
  var epSeasons = [], epSeason = 0, epHeadChips = [], epHeadFocus = 0, epCols = 3;
  // Back from the episode list returns to the series' detail page when it was opened from there,
  // otherwise straight to the library grid.
  function backFromEpisodes() { if (epFromDetail && detailItem) { B.onNav = false; detailBtn = 0; setView('detail'); renderDetail(detailItem); } else { B.onNav = false; openLibrary({ 2: 'kids', 5: 'search' }[B.tab] || 'all', epReturnFocus); } }
  // Shuffle: an endless randomized queue over ALL episodes of one show (across every
  // season). Kept client-side because auto-advance is client-side (window.UPCAST_NEXT_EP):
  // the server's next-episode machinery is bound to a live cast session, not a WebView.
  var SHUFFLE = { order: [], members: null, key: '' };
  function shuffleReset() { SHUFFLE = { order: [], members: null, key: '' }; }
  function shuffleActive(id) { return !!(SHUFFLE.order.length && SHUFFLE.members && SHUFFLE.members[id]); }
  function shuffled(a) { a = a.slice(); for (var i = a.length - 1; i > 0; i--) { var j = Math.floor(Math.random() * (i + 1)), t = a[i]; a[i] = a[j]; a[j] = t; } return a; }
  function seLabelOf(ep) { return (ep.season ? ('S' + two(ep.season)) : '') + (ep.epnum ? ('E' + two(ep.epnum)) : ''); }
  // ---- Netflix-style episodes: a grid of landscape cards (screenshot + number + title +
  // synopsis + progress) with season tabs and a Shuffle chip; reached from the detail page. ----
  // at: the episode to open it at, in place of the one to watch next.
  function openEpisodes(card, fromDetail, at) {
    epSeries = card; EPS = (card.episodes || []).slice(); epFocus = 0; epZone = 'cards'; B.onNav = false; epReturnFocus = libFocus; epFromDetail = !!fromDetail;
    setView('episodes');
    var seen = {}; epSeasons = [];
    EPS.forEach(function (e) { var s = e.season || 0; if (!seen[s]) { seen[s] = 1; epSeasons.push(s); } });
    epSeasons.sort(function (a, b) { return a - b; });
    var start = EPS.filter(function (e) { return e.id === at; })[0] || epStartTarget();
    epSeason = start ? (start.season || 0) : (epSeasons[0] || 0);
    $('#ep-title').textContent = card.title || 'Series';
    var sc = epSeasons.length, meta = (sc > 1 ? (sc + ' seasons · ') : '') + EPS.length + ' episode' + (EPS.length !== 1 ? 's' : '') + (scoreOf(card) ? ('   ★ ' + scoreOf(card)) : '') + (certOf(card) ? ('   ' + certOf(card)) : '');
    $('#ep-meta').textContent = meta;
    // A primary Play/Resume button at the top of the episode view (user reference: the /app
    // "Watch All" button). Shown only when the series was opened DIRECTLY (list mode); in
    // posters mode the detail page already carries the Play button, so we skip it there and
    // keep the initial focus on the resume episode as before.
    epPlayAct = epFromDetail ? null : nextEpisodeFor(card);
    if (epPlayAct && !epPlayAct.ep) epPlayAct = null;
    renderEpPlay();
    if (epPlayAct && !at) epZone = 'play';
    var bg = $('#ep-bg'); bg.style.backgroundImage = ''; loadArt((card._rep && card._rep.id) || card.id, bg, 'backdrop', ART_WIDE);
    buildEpChips();
    renderEpisodes(start && start.id);
    loadWatched().then(function (ok) { if (ok) refreshCards(); });
  }
  // The episode to land on / resume: an in-progress one first, else the first unwatched, else the first.
  function epStartTarget() {
    var i, p;
    // Land on the LAST PLAYED episode (resume it if in progress, else the next one), matching the
    // series Play/Resume button - not the earliest unfinished episode.
    var bestAt = -1, bestIdx = -1;
    for (i = 0; i < EPS.length; i++) { var a = playedAt(EPS[i].id); if (a > bestAt) { bestAt = a; bestIdx = i; } }
    if (bestIdx >= 0) {
      p = progOf(EPS[bestIdx].id);
      if (p && isFinished(p.progress, p.duration)) { var nk = firstUnwatchedAfter(EPS, bestIdx); return nk >= 0 ? EPS[nk] : EPS[bestIdx]; } // the next one not yet watched
      return EPS[bestIdx]; // land on the last-played episode (in progress or barely started)
    }
    for (i = 0; i < EPS.length; i++) { p = progOf(EPS[i].id); if (!(p && isFinished(p.progress, p.duration))) return EPS[i]; }
    return EPS[0] || null;
  }
  function buildEpChips() {
    epHeadChips = [];
    if (epSeasons.length > 1) epSeasons.forEach(function (s) { epHeadChips.push({ type: 'season', season: s, label: 'Season ' + s }); });
    if (EPS.length > 1) epHeadChips.push({ type: 'shuffle', label: 'Shuffle' });
    epHeadFocus = 0;
    for (var i = 0; i < epHeadChips.length; i++) if (epHeadChips[i].type === 'season' && epHeadChips[i].season === epSeason) { epHeadFocus = i; break; }
  }
  function renderEpChips() {
    var host = $('#ep-seasons'); if (!host) return;
    host.style.display = epHeadChips.length ? '' : 'none'; host.innerHTML = '';
    epHeadChips.forEach(function (ch, i) {
      var el = document.createElement('div');
      el.className = 'ep-chip' + (ch.type === 'shuffle' ? ' shuffle' : '') + ((ch.type === 'season' && ch.season === epSeason) ? ' sel' : '');
      el.innerHTML = (ch.type === 'shuffle' ? ('<span class="i">' + svgIcon('shuffle') + '</span>') : '') + esc(ch.label);
      el.addEventListener('click', function () { epZone = 'head'; activateChip(i); });
      host.appendChild(el);
    });
    paintEpChips();
  }
  function paintEpChips() { var host = $('#ep-seasons'); if (host) for (var i = 0; i < host.children.length; i++) host.children[i].classList.toggle('focus', epZone === 'head' && i === epHeadFocus); }
  // The primary Play/Resume button that sits above the season tabs (list-mode direct entry).
  function renderEpPlay() {
    var host = $('#ep-actions'); if (!host) return;
    if (!epPlayAct || !epPlayAct.ep) { host.innerHTML = ''; return; }
    var resume = epPlayAct.resumeSec > 0;
    var el = document.createElement('div'); el.className = 'ep-play' + (epZone === 'play' ? ' focus' : '');
    el.innerHTML = '<span class="ic">&#9654;</span><span class="lb">' + esc((resume ? 'Resume ' : 'Play ') + (epPlayAct.label || 'Episode 1')) + '</span>';
    el.addEventListener('click', function () { epZone = 'play'; activateEpPlay(); });
    host.innerHTML = ''; host.appendChild(el);
  }
  function paintEpPlay() { var el = $('#ep-actions .ep-play'); if (el) el.classList.toggle('focus', epZone === 'play'); }
  function activateEpPlay() { if (!epPlayAct || !epPlayAct.ep) return; playSelected(epPlayItemFor(epPlayAct.ep, epSeries), epPlayAct.resumeSec || 0); }
  function activateChip(i) {
    var ch = epHeadChips[i]; if (!ch) return; epHeadFocus = i;
    if (ch.type === 'shuffle') { if (epSeries) startShuffle(epSeries); return; }
    epSeason = ch.season; epFocus = 0; renderEpisodes();
  }
  // Left/right on the season tabs filters live (like the library category pills); the shuffle
  // chip only acts on OK.
  function epHeadMove(dir) {
    if (!epHeadChips.length) return;
    var n = Math.max(0, Math.min(epHeadChips.length - 1, epHeadFocus + dir)); epHeadFocus = n;
    var ch = epHeadChips[n];
    if (ch.type === 'season' && ch.season !== epSeason) { epSeason = ch.season; epFocus = 0; renderEpisodes(); }
    else paintEpChips();
  }
  // The episode list after playback lands on the episode last played (after auto-advance or Next it
  // can be several past the one picked, even in another season), with the position just saved, and
  // the series' Resume/Play button follows it; a plain poll only refreshes the progress. The cards'
  // ticks and bars then follow one fresh progress request.
  function refreshEpisodes(afterPlay) {
    if (afterPlay) {
      var t = epStartTarget();
      if (t && epSeasons.length > 1) epSeason = t.season || 0;
      if (t) epZone = 'cards';
      if (!epFromDetail) { epPlayAct = nextEpisodeFor(epSeries); if (epPlayAct && !epPlayAct.ep) epPlayAct = null; renderEpPlay(); }
      renderEpisodes(t && t.id);
    }
    loadWatched().then(function (ok) { if (ok) refreshCards(); });
  }
  // The shown season's episodes: landscape cards (Posters mode) or compact rows (List mode, user:
  // "poster mode for all tv series is wrong"); the same markup, laid out differently.
  var epStrip = null, EP_GAP = 24, EP_LIST_PY = 111, EP_LIST_H = 103;   // the CSS of .ep-card and .ep-lrow
  function renderEpisodes(focusId) {
    var list = $('#ep-list'); if (!list) return;
    var rowsMode = viewStyle === 'list';
    renderEpChips();
    epShown = (epSeasons.length > 1) ? EPS.filter(function (e) { return (e.season || 0) === epSeason; }) : EPS;
    if (focusId) for (var k = 0; k < epShown.length; k++) if (epShown[k].id === focusId) { epFocus = k; break; }
    if (epFocus >= epShown.length) epFocus = Math.max(0, epShown.length - 1);
    if (epStrip) epStrip.clear(); list.innerHTML = ''; list.classList.toggle('list', rowsMode);
    var W = VIEW_H.epW || (VIEW_H.epW = $('#ep-scroll').clientWidth - 120 || 1160), w = 0, h = EP_LIST_H;
    epCols = 1;
    if (!rowsMode) {
      epCols = Math.max(1, Math.floor((W + EP_GAP) / (340 + EP_GAP))); w = Math.floor((W - EP_GAP * (epCols - 1)) / epCols);
      h = Math.round(w * 9 / 16) + (epShown.some(function (e) { return e.description; }) ? 118 : 52);   // synopses take three lines, shown only where there are any
    }
    epStrip = new Strip(list, { n: epShown.length, cols: epCols, w: w, px: w + EP_GAP, py: rowsMode ? EP_LIST_PY : h + 26, h: h, see: rowsMode ? 5 : 2, back: rowsMode ? 4 : 1, ahead: rowsMode ? 9 : 3, make: makeEpCard });
    epScrollY = -1; paintEp(true);
  }
  function makeEpCard(i) {
    var ep = epShown[i], el = mk('div', viewStyle === 'list' ? 'ep-lrow' : 'ep-card'), name = 'Episode ' + (ep.epnum || (i + 1));
    el.innerHTML = '<div class="ec-thumb"><div class="ph" style="background-image:' + gradFor(ep.hue) + '"></div><img class="art" decoding="async"><div class="ec-play">&#9654;</div><div class="bdg"></div></div>' +
      '<div class="ec-body"><div class="ec-num">' + esc(name + (seLabelOf(ep) ? (' \u00b7 ' + seLabelOf(ep)) : '')) + '</div>' +
      '<div class="ec-title">' + esc(ep.epTitle || name) + '</div>' +
      '<div class="ec-desc">' + esc(ep.description || '') + '</div></div>';
    marked(el, { '.bdg': function () { var s = seenOf(ep.id); return stateBadges(ep, s) + (!s.watched && s.frac > 0.02 ? '<div class="nowbadge">Continue</div>' : ''); } });
    loadArt(ep.id, el.querySelector('.art'), '', ART_EP);
    el.addEventListener('click', function () { epZone = 'cards'; epFocus = i; paintEp(); selectEpisode(ep); });
    return el;
  }
  function paintEp(snap) {
    paintEpChips(); paintEpPlay();
    if (!epStrip || !epShown.length) { focusCard(null); return; }
    var el = epStrip.show(epFocus), line = epStrip.line(epFocus);
    focusCard(epZone === 'cards' ? el : null);
    var y = line ? scrollFor(Math.max(0, epScrollY), 8 + line * epStrip.o.py, epStrip.o.h, viewH('ep' + (epPlayAct ? 'P' : '') + (epHeadChips.length ? 'C' : ''), '#ep-scroll')) : 0;
    if (y !== epScrollY) { epScrollY = y; slide($('#ep-list'), 0, y, snap); }
  }
  function epMove(d) { if (!epShown.length) return; var nf = epFocus + d; if (nf < 0) nf = 0; if (nf >= epShown.length) nf = epShown.length - 1; epFocus = nf; paintEp(); }
  function epPlayItem(ep) { return { id: ep.id, title: (epSeries.title || '') + ' · ' + (seLabelOf(ep) || ('Episode ' + (ep.epnum || ''))), subtitle: ep.epTitle || '', hue: ep.hue, imdb: epSeries.imdb, inProgress: ep.inProgress, streamable: ep.streamable, readiness: ep.readiness }; }
  function selectEpisode(ep) { playSelected(epPlayItem(ep), resumeSecOf(ep.id)); }
  // Shuffle-play the whole show: build a randomized queue over every episode (all seasons)
  // and start the first from the beginning; auto-advance keeps drawing from the queue.
  function startShuffle(card) {
    var eps = (card && card.episodes) ? card.episodes.slice() : [];
    if (!eps.length) return;
    epSeries = card;
    if (eps.length < 2) { playSelected(epPlayItem(eps[0]), 0); return; }
    var members = {}; eps.forEach(function (e) { members[e.id] = e; });
    SHUFFLE = { order: shuffled(eps), members: members, key: ('' + (card.series || card.id || '')).toLowerCase() };
    blog('act', 'shuffle ' + (card.title || '') + ' (' + eps.length + ' eps)');
    flash('Shuffle: ' + (card.title || 'series'));
    playSelected(epPlayItem(SHUFFLE.order[0]), 0);
  }

  // ---- detail (Netflix-style series/movie page: backdrop + synopsis + a vertical action menu.
  // A series opens here first; "Episodes & More" leads to the episode list. Deliberately NO
  // personal ratings / thumbs and NO "More Like This" per the user's reference shots. ----
  var detailItem = null, detailSeriesCard = null, detailReturn = null, detailBtn = 0, detailActions = [];
  function isMovie(it) { if (!it) return false; if (it.type === 'movie') return true; if (it.series || it.type === 'show' || it.season || it.epnum) return false; return !/s\d{1,2}\s*[._ ]?\s*e\d{1,3}/i.test(it.subtitle || ''); }
  function mk(tag, cls, txt) { var e = document.createElement(tag); if (cls) e.className = cls; if (txt != null) e.textContent = txt; return e; }
  function openDetail(item, origin) {
    detailItem = item; detailSeriesCard = (item.episodes && item.episodes.length) ? item : null; detailBtn = 0; B.onNav = false;
    detailReturn = origin || { state: 'home' };
    setView('detail'); renderDetail(item);
    if (item.imdb) { fetchScores([item]); fetchCerts([item]); }
  }
  function frameFrac(id) { var p = progOf(id); if (p && isFinished(p.progress, p.duration)) return 0; if (p && p.duration) return p.progress / p.duration; var r = RESUME[id]; if (r && r.duration && !isFinished(r.progress, r.duration)) return r.progress / r.duration; return 0; }
  function yearOf(item) { if (item.year) return '' + item.year; var m = ('' + (item.subtitle || '')).match(/(19|20)\d{2}/); return m ? m[0] : ''; }
  function seasonCountOf(item) { var eps = item.episodes || []; if (!eps.length) return 0; var s = {}; eps.forEach(function (e) { s[e.season || 0] = 1; }); return Object.keys(s).length; }
  function qualityOf(item) { var p = ('' + ((item._rep && item._rep.id) || item.id || '')); if (/2160p|\buhd\b|\b4k\b/i.test(p)) return '4K'; if (/1080p|720p|\bhd\b|web[ -]?dl|bluray|brrip|bdrip/i.test(p)) return 'HD'; return ''; }
  function epLabelOf(ep, i) { return ep ? (seLabelOf(ep) || ('Episode ' + (ep.epnum || (i + 1)))) : ''; }
  // The episode to Play/Resume for a series: an in-progress one first, else the first unwatched,
  // else the first. {ep, resumeSec, label}.
  function nextEpisodeFor(item) {
    var eps = item.episodes || [], i, p;
    // Resume the LAST PLAYED episode - the one the viewer most recently watched - not the earliest
    // unfinished one. If it is still in progress, resume it; if it finished, continue with the
    // next episode. Only when nothing in the series was ever played do we fall back to first-unwatched.
    var bestAt = -1, bestIdx = -1;
    for (i = 0; i < eps.length; i++) { var a = playedAt(eps[i].id); if (a > bestAt) { bestAt = a; bestIdx = i; } }
    if (bestIdx >= 0) {
      p = progOf(eps[bestIdx].id);
      if (p && isFinished(p.progress, p.duration)) { // last-played finished: continue with the next episode not yet watched
        var nk = firstUnwatchedAfter(eps, bestIdx);
        if (nk >= 0) return { ep: eps[nk], resumeSec: resumeSecOf(eps[nk].id), label: epLabelOf(eps[nk], nk) };
        return { ep: eps[bestIdx], resumeSec: 0, label: epLabelOf(eps[bestIdx], bestIdx) }; // series complete: replay the last
      }
      var rs = (p && isResumable(p.progress, p.duration)) ? p.progress : 0; // in progress -> resume it; barely started -> restart it
      return { ep: eps[bestIdx], resumeSec: rs, label: epLabelOf(eps[bestIdx], bestIdx) };
    }
    for (i = 0; i < eps.length; i++) { p = progOf(eps[i].id); if (!(p && isFinished(p.progress, p.duration))) return { ep: eps[i], resumeSec: 0, label: epLabelOf(eps[i], i) }; }
    return { ep: eps[0] || null, resumeSec: 0, label: eps.length ? epLabelOf(eps[0], 0) : '' };
  }
  function detailActionsFor(item) {
    var a = [];
    if (item.episodes && item.episodes.length) {
      var nx = nextEpisodeFor(item);
      if (nx.resumeSec > 0) a.push({ id: 'resume', icon: '&#9654;', label: 'Resume ' + nx.label, ep: nx.ep, sec: nx.resumeSec });
      else a.push({ id: 'play', icon: '&#9654;', label: 'Play ' + nx.label, ep: nx.ep, sec: 0 });
      a.push({ id: 'restart', icon: '&#9198;', label: 'Play from beginning', ep: item.episodes[0], sec: 0 });
      a.push({ id: 'episodes', icon: '&#9776;', label: 'Episodes & More' });
      if (item.episodes.length > 1) a.push({ id: 'shuffle', ic: 'shuffle', label: 'Shuffle' });
    } else {
      var frac = frameFrac(item.id);
      if (frac > 0.005) { a.push({ id: 'resume', icon: '&#9654;', label: 'Resume ' + Math.round(frac * 100) + '%', sec: -1 }); a.push({ id: 'restart', icon: '&#9198;', label: 'Play from beginning', sec: 0 }); }
      else a.push({ id: 'play', icon: '&#9654;', label: 'Play', sec: 0 });
    }
    return a;
  }
  function renderDetailMeta(item) {
    $('#dt-eyebrow').textContent = (item.episodes && item.episodes.length) ? 'Series' : 'Film';
    $('#dt-title').textContent = item.title || 'Untitled';
    var meta = $('#dt-meta'); meta.innerHTML = '';
    var yr = yearOf(item); if (yr) meta.appendChild(mk('span', 'dt-tag', yr));
    var ct = certOf(item); if (ct) meta.appendChild(mk('span', 'dt-cert' + (isKidsCert(ct) ? ' kids' : ''), ct));
    var sc = seasonCountOf(item);
    if (sc) meta.appendChild(mk('span', 'dt-tag', sc + ' Season' + (sc > 1 ? 's' : '')));
    else if (item.episodes && item.episodes.length) meta.appendChild(mk('span', 'dt-tag', item.episodes.length + ' episode' + (item.episodes.length > 1 ? 's' : '')));
    var q = qualityOf(item); if (q) meta.appendChild(mk('span', 'dt-badge', q));
    var rt = scoreOf(item); if (rt) { var st = mk('span', 'dt-score', ''); st.innerHTML = '<span>&#9733;</span>' + esc(rt); meta.appendChild(st); }
  }
  function renderDetail(item) {
    renderDetailMeta(item);
    var desc = item.description || (item._rep && item._rep.description) || '';
    var dd = $('#dt-desc'); dd.textContent = desc; dd.style.display = desc ? '' : 'none';
    var bg = $('#dt-bg'), aid = (item._rep && item._rep.id) || item.id;
    if (bg._for !== aid) { bg._for = aid; bg.style.backgroundImage = ''; loadArt(aid, bg, ['backdrop', ''], ART_WIDE); }   // no wide backdrop: the poster / a frame instead
    detailActions = detailActionsFor(item); if (detailBtn >= detailActions.length) detailBtn = 0;
    renderDetailActions();
  }
  function renderDetailActions() {
    var host = $('#dt-actions'); host.innerHTML = '';
    detailActions.forEach(function (a, i) {
      var el = mk('div', 'dt-btn' + (i === detailBtn ? ' focus' : ''), '');
      el.innerHTML = '<span class="ic">' + (a.ic ? svgIcon(a.ic) : (a.icon || '&#9654;')) + '</span><span class="lb">' + esc(a.label) + '</span>';
      el.addEventListener('click', function () { detailBtn = i; activateDetail(); });
      host.appendChild(el);
    });
  }
  function epPlayItemFor(ep, series) { return { id: ep.id, title: (series && series.title ? series.title + ' · ' : '') + (seLabelOf(ep) || ('Episode ' + (ep.epnum || ''))), subtitle: ep.epTitle || '', hue: ep.hue, imdb: series && series.imdb, inProgress: ep.inProgress, streamable: ep.streamable, readiness: ep.readiness }; }
  function activateDetail() {
    var a = detailActions[detailBtn] || {};
    if (a.id === 'episodes') { if (detailSeriesCard) openEpisodes(detailSeriesCard, true); return; }
    if (a.id === 'shuffle') { if (detailSeriesCard) startShuffle(detailSeriesCard); return; }
    if (a.ep) { playSelected(epPlayItemFor(a.ep, detailSeriesCard), (a.sec > 0) ? a.sec : 0); return; }
    var msec = (a.id === 'resume') ? resumeSecOf(detailItem.id) : 0; playSelected(detailItem, msec);
  }
  function backFromDetail() { var r = detailReturn || { state: 'home' }; if (r.state === 'library') { B.tab = r.tab; B.onNav = false; openLibrary(r.libMode, r.libFocus); } else { B.tab = 0; B.onNav = false; setView('home'); homeHeroOn = !!r.hero; renderHome(); } }   // Home kept its place
  function detailMove(d) { if (!detailActions.length) return; detailBtn = Math.max(0, Math.min(detailActions.length - 1, detailBtn + d)); var b = $('#dt-actions').children; for (var i = 0; i < b.length; i++) b[i].classList.toggle('focus', i === detailBtn); }
  function playFromHome(item, frac, watched) {
    if (!item) return;
    if (isMovie(item)) { openDetail(item, { state: 'home' }); return; }
    playSelected(item, watched ? 0 : resumeSecOf(item.id));
  }
  function switchTab(i) { i = Math.max(0, Math.min(5, i)); B.tab = i; try { window.__upcastScreen = (i === 1 ? 'library' : i === 2 ? 'kids' : 'home'); } catch (e) {} B.onNav = true; if (i === 0) { setView('home'); renderHome(); } else if (i === 4) { openSettings(); } else if (i === 3) { openLibrary('downloading'); } else if (i === 5) { query = ''; padAt = [0, 0]; openLibrary('search'); } else openLibrary(i === 1 ? 'all' : 'kids'); paintNav(); }
  // Step to the next VISIBLE tab. The Downloading tab (idx 3) is hidden when nothing is
  // downloading, so left/right must skip it instead of landing on a hidden tab.
  function tabStep(dir) {
    var vis = []; $$('#home-nav .nav-item').forEach(function (el) { if (!el.hidden) vis.push(+el.getAttribute('data-idx')); });
    if (!vis.length) return; var cur = vis.indexOf(B.tab);
    if (cur < 0) { switchTab(vis[0]); return; }
    switchTab(vis[Math.max(0, Math.min(vis.length - 1, cur + dir))]);
  }
  function enterContent() { userMoved = true; B.onNav = false; if (B.view === 'home') { B.focus.row = 0; B.focus.col = 0; clampFocus(); paintFocus(); } else if (B.view === 'library') { setLibZone('grid'); } else if (B.view === 'settings') { setFocus = 0; paintSettings(); } }

  // ---- settings tab (versions + build age, refresh, send-debug + QR) ----
  function relAge(ts) {
    if (!ts) return 'unknown';
    var s = Math.max(0, Math.floor(Date.now() / 1000 - ts));
    if (s < 90) return s + 's ago';
    var m = Math.floor(s / 60); if (m < 90) return m + 'm ago';
    var h = Math.floor(m / 60); if (h < 48) return h + 'h ago';
    return Math.floor(h / 24) + 'd ago';
  }
  function serverVer() { return (typeof UPCAST_SERVER_VER === 'string' && UPCAST_SERVER_VER) ? UPCAST_SERVER_VER : '?'; }
  var SET_ITEMS = [
    { id: 'layout', label: 'Browse layout', hint: 'Posters shows large artwork. List is a compact, text-forward list of titles. OK or left/right to change.', dyn: function () { return viewStyle === 'list' ? 'List' : 'Posters'; } },
    { id: 'subs', label: 'Subtitles by default', hint: 'Turn subtitles on automatically when a video starts, in your preferred language when available. OK or left/right to change.', dyn: function () { return subDefault ? 'On' : 'Off'; } },
    { id: 'sublang', label: 'Subtitle language', hint: 'Preferred subtitle language to auto-select when Subtitles by default is on. Left/right to change.', dyn: function () { return langName(subLang); } },
    { id: 'audlang', label: 'Audio language', hint: 'Played when a title has it. Original keeps the first track of the file. A track you pick while watching is remembered for that series. Left/right to change.', dyn: function () { return audLangLabel(); } },
    { id: 'maxres', label: 'Default quality', hint: 'Auto picks the best quality your connection can carry and adjusts as it changes. HD always plays the original; a resolution caps it. OK or left/right to change.', dyn: function () { return maxDefaultLabel(); } },
    { id: 'refresh', label: 'Refresh receiver', hint: 'Reload the latest patch from the server now.' },
    { id: 'getapp', label: 'Get the latest app', hint: 'Show a QR + link to download and sideload the newest Upcast TV app.' },
    { id: 'debug', label: 'Send debug to server', hint: 'Log this TV\'s player state + recent actions to the server (also shows a QR for your phone).' }
  ];
  // Switch server: the app (1.7+) reopens its server picker. Older apps have no way to do it from
  // the page, so the row shows only when the bridge offers it.
  if (window.UpcastApp && typeof window.UpcastApp.switchServer === 'function') {
    SET_ITEMS.unshift({ id: 'server', label: 'Switch server', hint: 'Open the list of Upcast servers on your network and choose which one this TV connects to. The library still includes every server it finds.' });
  }
  // The servers in the merged library, by the names the app's probe heard (else the server's own).
  function serversSummary() {
    var names = {}, out = [];
    try { JSON.parse((window.UpcastApp && window.UpcastApp.servers && window.UpcastApp.servers()) || '[]').forEach(function (sv) { if (sv && sv.ip) names['http://' + sv.ip + ':' + (sv.port || 5557)] = sv.name || sv.ip; }); } catch (e) {}
    peerBases().forEach(function (b) {
      var p = PEERS[b], n = names[b] || (b === BASE ? (new URLSearchParams(location.search).get('host') || '') : '') || (p && p.name) || b.replace(/^https?:\/\//, '');
      out.push(n + ((p && p.ok) ? '' : ' (offline)'));
    });
    return out;
  }
  var setFocus = 0, setBusy = false, setDebugId = null, setApkShow = false;
  function openSettings() { B.tab = 4; setView('settings'); setFocus = 0; setDebugId = null; renderSettings(); B.onNav = true; paintNav(); }
  function renderSettings() {
    var host = $('#set-list'); if (!host) return; host.innerHTML = '';
    setScrollY = 0; var _sc = $('#set-content'); if (_sc) _sc.style.transform = 'translateY(0)';
    var pv = (typeof UPCAST_PATCH_TS === 'number') ? UPCAST_PATCH_TS : 0;
    var bv = (typeof UPCAST_BUILD_TS === 'number') ? UPCAST_BUILD_TS : 0;
    var srvHost = '', apkv = '', isApp = false;
    try { var qp = new URLSearchParams(location.search); srvHost = qp.get('host') || ''; apkv = qp.get('apkv') || ''; isApp = qp.get('app') === '1'; } catch (e) {}
    // App (APK) version: the running app reports its versionName as ?apkv= (added in v1.1);
    // UPCAST_APK_VER is the latest the server serves. Flag an outdated app - including an
    // older app that predates version reporting (isApp but no apkv). In a plain browser/mock
    // (no ?app=1) there is no installed app, so just note the latest available.
    var latestApk = (typeof UPCAST_APK_VER === 'string' && UPCAST_APK_VER) ? UPCAST_APK_VER : '';
    // From 1.10 on the app looks for its update itself, on GitHub and on every server.
    var found = null;
    try { if (window.UpcastApp && typeof window.UpcastApp.newestApp === 'function') found = JSON.parse(window.UpcastApp.newestApp() || 'null'); } catch (e) { blog('settings', 'newestApp failed: ' + e); }
    if (found) latestApk = found.name;
    var appVer, appNote, appWarn = false;
    if (isApp) {
      appVer = apkv ? ('v' + apkv) : 'v?';
      if (!latestApk) appNote = 'installed';
      else if (found ? !found.newer : (apkv && apkv === latestApk)) appNote = 'up to date';
      else { appNote = 'Update available (v' + latestApk + ')'; appWarn = true; }
    } else { appVer = 'browser'; appNote = latestApk ? ('app v' + latestApk + ' available') : ''; }
    var box = document.createElement('div'); box.className = 'set-versions';
    box.innerHTML =
      (srvHost ? '<div class="set-vrow"><span class="set-vk">Server</span><span class="set-vv">' + esc(srvHost) + '</span><span class="set-va">connected</span></div>' : '') +
      (function () { var ss = serversSummary(); return ss.length > 1 ? ('<div class="set-vrow"><span class="set-vk">Library from</span><span class="set-vv">' + esc(ss.join(', ')) + '</span><span class="set-va">' + ss.length + ' servers</span></div>') : ''; })() +
      '<div class="set-vrow"><span class="set-vk">App</span><span class="set-vv">' + esc(appVer) + '</span><span class="set-va' + (appWarn ? ' warn' : '') + '">' + esc(appNote) + '</span></div>' +
      '<div class="set-vrow"><span class="set-vk">Patch</span><span class="set-vv">v' + esc(VER || '?') + '</span><span class="set-va">updated ' + esc(relAge(pv)) + '</span></div>' +
      '<div class="set-vrow"><span class="set-vk">Server build</span><span class="set-vv">' + esc(serverVer()) + '</span><span class="set-va">built ' + esc(relAge(bv)) + '</span></div>' +
      '<div class="set-vrow"><span class="set-vk">Screen</span><span class="set-vv">' + window.innerWidth + '&times;' + window.innerHeight + '</span><span class="set-va"></span></div>' +
      ((WATCHER_STATS && (WATCHER_STATS.osLimitHit || WATCHER_STATS.capHit)) ? ('<div class="set-vrow set-vwarn"><span class="set-vk">Folder monitor</span><span class="set-vv">' + (WATCHER_STATS.watched || 0) + (WATCHER_STATS.osLimitHit ? '' : ('/' + (WATCHER_STATS.cap || 0))) + ' watched</span><span class="set-va warn">' + (WATCHER_STATS.osLimitHit ? 'OS watch limit hit - raise fs.inotify.max_user_watches' : 'watch cap reached - some folders on periodic scans only') + '</span></div>') : '');
    host.appendChild(box);
    SET_ITEMS.forEach(function (it) {
      var row = document.createElement('div'); row.className = 'set-row';
      row.innerHTML = '<div class="set-main"><div class="set-label">' + esc(it.label) + '</div><div class="set-hint">' + esc(it.hint) + '</div></div>' +
        '<div class="set-value">' + (it.dyn ? '<span class="set-cur">' + esc(it.dyn()) + '</span>' : '<span class="set-go">OK</span>') + '</div>';
      host.appendChild(row);
    });
    // Overlays mount on the browse ROOT, not #set-list: #set-content is transformed and #set-scroll
    // is masked + overflow-clipped, either of which makes a position:fixed overlay resolve against the
    // scroll box instead of the viewport - so it sat beside/under the focused row (the z-index bug on
    // the TV). The root (#upcast-browse) has no transform/mask, so fixed truly covers the screen.
    var qrRoot = browseEl || host;
    var oldm = qrRoot.querySelectorAll('#set-qr,#set-apk'); for (var qi = 0; qi < oldm.length; qi++) oldm[qi].parentNode.removeChild(oldm[qi]);
    var qr = document.createElement('div'); qr.className = 'set-qr'; qr.id = 'set-qr'; qr.hidden = !setDebugId;
    if (setDebugId) qr.innerHTML = '<div class="set-qr-card">' +
      '<div class="set-qr-h">Debug sent to server</div>' +
      '<div class="set-qr-id">id ' + esc(setDebugId) + '</div>' +
      '<img class="set-qr-img" src="' + BASE + '/receiver-debug/qr?id=' + encodeURIComponent(setDebugId) + '&_=' + Date.now() + '" alt="debug QR">' +
      '<div class="set-qr-cap">Logged on the server now (tell me to read it). Or scan to copy it to your phone.</div>' +
      '<div class="set-qr-x"><b>Back</b> or <b>OK</b> to close</div>' +
      '</div>';
    qrRoot.appendChild(qr);
    // The running app exposes window.UpcastApp.downloadUpdate() when it can install onto THIS
    // device (added in APK v1.2); show a "Download to this TV" button only then.
    var canDownload = !!(window.UpcastApp && typeof window.UpcastApp.downloadUpdate === 'function');
    var aqr = document.createElement('div'); aqr.className = 'set-qr'; aqr.id = 'set-apk'; aqr.hidden = !setApkShow;
    // In the app (canDownload): LEAD with the download-and-install action; the QR drops to a small
    // "install on another device" fallback below it. In a plain browser/old app: the QR stays primary.
    if (setApkShow) aqr.innerHTML = '<div class="set-qr-card' + (canDownload ? ' apk-self' : '') + '">' +
      '<div class="set-qr-h">' + (canDownload ? 'Update the Upcast app' : 'Get the Upcast app') + (latestApk ? (' v' + esc(latestApk)) : '') + '</div>' +
      (canDownload ?
        ('<div class="set-apk-dl"><span class="ic">&#8681;</span>Download &amp; install on this TV</div>' +
         '<div class="set-qr-cap">Press <b>OK</b> to update this TV now' + (found && found.from === 'GitHub' ? ', from GitHub' : '') + '. You may be asked once to allow installs from Upcast.</div>' +
         '<div class="set-apk-alt">or install on another device</div>' +
         '<img class="set-qr-img small" src="' + BASE + '/get.apk/qr?' + AUTH + '&_=' + Date.now() + '" alt="APK download QR">' +
         '<div class="set-qr-id">' + esc(BASE + '/get.apk') + '</div>')
      :
        ('<div class="set-qr-id">' + esc(BASE + '/get.apk') + '</div>' +
         '<img class="set-qr-img" src="' + BASE + '/get.apk/qr?' + AUTH + '&_=' + Date.now() + '" alt="APK download QR">' +
         '<div class="set-qr-cap">Scan on your phone, or open this link on any device on your network, to download the APK - then sideload it (allow unknown sources).</div>')
      ) +
      '<div class="set-qr-x"><b>Back</b> to close</div>' +
      '</div>';
    qrRoot.appendChild(aqr);
    var dlBtn = $('#set-apk .set-apk-dl'); if (dlBtn) dlBtn.addEventListener('click', doApkDownload);
    paintSettings();
  }
  function paintSettings() {
    var host = $('#set-list'); if (!host) return; var rows = host.querySelectorAll('.set-row');
    for (var i = 0; i < rows.length; i++) rows[i].classList.toggle('focus', !B.onNav && i === setFocus);
    paintNav();
    // Scroll the settings content so the focused row stays on screen (the list can be taller than
    // the viewport once the App/Patch versions + toggles + actions are shown).
    var content = $('#set-content'); if (!content) return;
    if (B.onNav) { setScrollY = 0; slide(content, 0, 0); return; }
    var f = rows[setFocus];
    if (f) { setScrollY = scrollFor(setScrollY, f.offsetTop, f.offsetHeight, viewH('set', '#set-scroll')); slide(content, 0, setScrollY); }
  }
  function settingsActivate(dir) {
    var it = SET_ITEMS[setFocus]; if (!it) return;
    // In-place value changes (layout/subs/sublang) update JUST the focused row's value text - a full
    // renderSettings() rebuild reset the scroll and jumped the list under the user.
    if (it.id === 'layout') { setViewStyle(viewStyle === 'list' ? 'posters' : 'list'); updateSettingValue(); }
    else if (it.id === 'subs') { setSubDefault(!subDefault); updateSettingValue(); }
    else if (it.id === 'sublang') { cycleSubLang(dir || 1); updateSettingValue(); }
    else if (it.id === 'audlang') { cycleAudLang(dir || 1); updateSettingValue(); }
    else if (it.id === 'maxres') { cycleMaxDefault(dir || 1); updateSettingValue(); }
    else if (it.id === 'refresh') doRefreshPatch();
    else if (it.id === 'server') { try { window.UpcastApp.switchServer(); } catch (e) { blog('settings', 'switchServer failed: ' + e); } }
    else if (it.id === 'getapp') { setApkShow = true; renderSettings(); }
    else if (it.id === 'debug') doSendDebug();
  }
  // Refresh only the focused row's shown value (no rebuild, no scroll change).
  function updateSettingValue() {
    var host = $('#set-list'); if (!host) return; var rows = host.querySelectorAll('.set-row');
    var row = rows[setFocus], it = SET_ITEMS[setFocus]; if (!row || !it || !it.dyn) return;
    var cur = row.querySelector('.set-cur'); if (cur) cur.textContent = it.dyn();
  }
  function doApkDownload() { try { if (window.UpcastApp && window.UpcastApp.downloadUpdate) { window.UpcastApp.downloadUpdate(); flash('Downloading update to this TV...'); setApkShow = false; renderSettings(); } } catch (e) {} }
  function doRefreshPatch() {
    flash('Refreshing receiver...');
    try { window.__upcastView = { tab: B.tab }; } catch (e) {} // survive the hot-swap: return to this view, not home
    // On the APK/mock host a FULL reload also picks up host-page + hls.min.js changes (a patch
    // re-inject alone cannot: the media engine lives in mock-receiver.html); __UPCAST_RELOAD
    // preserves the browse screen. On the CDN receiver there is no host page to reload, so
    // fall through and hot-swap just the patch.
    if (window.__UPCAST_RELOAD) { window.__UPCAST_RELOAD(); return; }
    try {
      var s = document.createElement('script');
      s.src = BASE + '/receiver-patch.js?v=' + Date.now(); // fresh fetch; the version-aware mount hot-swaps if newer
      s.onload = s.onerror = function () { try { if (s.parentNode) s.parentNode.removeChild(s); } catch (e) {} };
      (document.head || document.documentElement).appendChild(s);
    } catch (e) {}
  }
  // A snapshot of the live <video> for the debug bundle: what is playing, where,
  // via which delivery path, plus any media error and the selected tracks/quality.
  function videoSnapshot() {
    var v = videoEl(); if (!v) return null;
    var src = '' + (v.currentSrc || '');
    var delivery = src.indexOf('blob:') === 0 ? 'mse/hls' : (/\.mkv(\?|$)/i.test(src) ? 'direct-mkv' : (src ? 'direct' : ''));
    var buf = 0; try { var b = v.buffered; if (b && b.length) buf = +(b.end(b.length - 1)).toFixed(1); } catch (e) {}
    return {
      name: mediaName(), title: mediaTitle(),
      t: +(v.currentTime || 0).toFixed(1), dur: +(v.duration || 0).toFixed(1), buffered: buf,
      paused: !!v.paused, ready: v.readyState, net: v.networkState, delivery: delivery,
      w: v.videoWidth, h: v.videoHeight, err: v.error ? (v.error.code + ':' + ('' + (v.error.message || '')).slice(0, 80)) : null,
      quality: qualityLabel(), sub: SEL.subIdx, aud: SEL.audIdx, vol: SEL.vol
    };
  }
  // Cast-environment snapshot for the debug bundle. The real Videostream receiver
  // uses the OLD Cast Receiver SDK v2 (cast.receiver.MediaManager), NOT CAF v3
  // (cast.framework) - so cast.framework probes are always empty there. This maps
  // the ACTUAL SDK + the video element(s) + any receiver UI so play/pause can be
  // hooked through the right handle and the native controls targeted.
  // Compact DOM outline (tag#id.class -> children), skipping our own #upcast-* nodes,
  // so a capture shows the RECEIVER's own UI structure (its native now-playing bar =
  // the 'native controls') without our overlay's noise. Depth- and width-limited.
  function domOutline(el, depth) {
    try {
      if (!el || el.nodeType !== 1) return null;
      var id = el.id || ''; if (id.indexOf('upcast') === 0) return null;
      var tag = el.tagName.toLowerCase(); if (tag === 'script' || tag === 'style') return null;
      var cls = ('' + (el.className || '')).trim().split(/\s+/).filter(Boolean).slice(0, 3).join('.');
      var label = tag + (id ? '#' + id : '') + (cls ? '.' + cls : '');
      if (depth <= 0 || !el.children.length) return label;
      var kids = []; for (var i = 0; i < el.children.length && i < 12; i++) { var k = domOutline(el.children[i], depth - 1); if (k) kids.push(k); }
      return kids.length ? { n: label, k: kids } : label;
    } catch (e) { return null; }
  }
  function castSnapshot() {
    var o = {};
    function keys(x) { try { return Object.keys(x).slice(0, 60); } catch (e) { return []; } }
    try { o.title = document.title; o.href = ('' + location.href).slice(0, 120); } catch (e) {}
    try { o.cast = !!window.cast; if (window.cast) o.castKeys = keys(window.cast); } catch (e) {}
    try { if (window.cast && cast.framework) { o.framework = true; o.frameworkKeys = keys(cast.framework); } } catch (e) {}
    try {
      if (window.cast && cast.receiver) {
        o.receiverV2 = true; o.receiverKeys = keys(cast.receiver);
        try { o.hasMediaManager = !!cast.receiver.MediaManager; } catch (e) {}
        // The v2 MediaManager's methods (onPlay/onPause/broadcastStatus/...) - the play/pause hook.
        try { if (cast.receiver.MediaManager && cast.receiver.MediaManager.prototype) o.mmProto = Object.getOwnPropertyNames(cast.receiver.MediaManager.prototype).slice(0, 45); } catch (e) {}
        try { var crm = cast.receiver.CastReceiverManager.getInstance(); o.crm = !!crm; o.crmKeys = keys(crm); } catch (e) { o.crmErr = '' + e; }
      }
    } catch (e) {}
    // Globals that look like the receiver's media/player controller, WITH their method/
    // property names, so the actual play/pause handle can be found precisely.
    try {
      o.mediaGlobals = Object.keys(window).filter(function (k) { return /media|player|controller|manager|videostream/i.test(k) && k.indexOf('webkit') !== 0 && k !== 'MediaError' && k !== 'MediaList' && k !== 'MediaQueryList'; }).slice(0, 35).map(function (k) {
        try { var g = window[k]; if (g && typeof g === 'object') return { k: k, t: 'obj', keys: Object.keys(g).slice(0, 30) }; if (typeof g === 'function') return { k: k, t: 'fn', proto: (g.prototype ? Object.getOwnPropertyNames(g.prototype).slice(0, 20) : []) }; return { k: k, t: typeof g }; } catch (e) { return { k: k, t: 'err' }; }
      });
    } catch (e) {}
    // Every <video> + state (playback runs through one of these).
    try {
      o.videos = [].slice.call(document.querySelectorAll('video')).map(function (v) {
        return { id: v.id, cls: ('' + v.className).slice(0, 40), paused: v.paused, ready: v.readyState, ct: +(v.currentTime || 0).toFixed(1), dur: +(v.duration || 0).toFixed(0), src: ('' + (v.currentSrc || v.src || '')).slice(0, 120), muted: v.muted, controls: v.hasAttribute('controls'), w: v.offsetWidth, h: v.offsetHeight };
      });
    } catch (e) {}
    try { o.shadowHosts = [].slice.call(document.querySelectorAll('*')).filter(function (el) { return el.shadowRoot; }).slice(0, 14).map(function (el) { return el.tagName.toLowerCase() + (el.id ? '#' + el.id : '') + (el.shadowRoot.querySelector('video') ? '[video]' : ''); }); } catch (e) {}
    try { o.dom = domOutline(document.body, 5); } catch (e) {}
    try { o.takeover = !!toActive; } catch (e) {}
    return o;
  }
  function doSendDebug() {
    if (setBusy) return; setBusy = true;
    var id = 'd' + Date.now().toString(36) + Math.floor(Math.random() * 1e6).toString(36);
    var bundle = {
      at: new Date().toISOString(),
      patch: VER || '?', server: serverVer(),
      buildTs: (typeof UPCAST_BUILD_TS === 'number') ? UPCAST_BUILD_TS : 0,
      patchTs: (typeof UPCAST_PATCH_TS === 'number') ? UPCAST_PATCH_TS : 0,
      host: (function () { try { return new URLSearchParams(location.search).get('host') || ''; } catch (e) { return ''; } })(),
      ua: navigator.userAgent, screen: window.innerWidth + 'x' + window.innerHeight, dpr: window.devicePixelRatio || 1,
      view: B.view, playerActive: (typeof playerActive === 'function') ? !!playerActive() : null,
      video: videoSnapshot(), cast: castSnapshot(),
      recentActions: RECENT.slice(-40),
      patchLog: PLOG.slice(-60),
      playbackLog: (window.UPCAST_DEVLOG || []).slice(-40)
    };
    var body = JSON.stringify(bundle);
    // Same-origin (the app) POSTs via fetch so the bundle lands in server.log - the
    // mock shims window.Image, so the old image-beacon GET was swallowed there and
    // never reached the server. A real cast receiver (cross-origin CDN) cannot POST
    // (mixed content), so it falls back to the image-beacon GET.
    try {
      fetch(BASE + '/receiver-debug?id=' + encodeURIComponent(id), { method: 'POST', body: body, cache: 'no-store' })
        .catch(function () { try { new Image().src = BASE + '/receiver-debug?id=' + encodeURIComponent(id) + '&data=' + encodeURIComponent(body); } catch (e) {} });
    } catch (e) { try { new Image().src = BASE + '/receiver-debug?id=' + encodeURIComponent(id) + '&data=' + encodeURIComponent(body); } catch (e2) {} }
    setBusy = false; setDebugId = id; renderSettings();
    // no pill: the centered overlay already reads 'Debug sent to server'
  }

  // The BEACON seam: selecting a title tells the base to play it. The base plays
  // it (real server casts, mock shim plays in-browser); we hide the browse and
  // let the control overlay take over once the <video> goes active.
  function playSelected(item, startSec) {
    // An incomplete download cannot be played: its not-yet-downloaded regions read back
    // as zeros and crash the decoder mid-file (a torrent lands its pieces out of order,
    // so "8% in" is already past what is on disk). Tell the user instead of playing into
    // a crash - the browse badge + Downloading tab already flag it. A streamable
    // (sequential) in-progress download still plays; only a non-streamable one is refused.
    // A broken download plays nothing: say why at once instead of a spinner (the server would
    // refuse it too, a few round trips later).
    if (item && BROKEN[item.id]) {
      flash(brokenMessage(item.id, (item.title || '') + (item.subtitle ? ' \u00b7 ' + item.subtitle : '')), 7000);
      return;
    }
    if (item && item.inProgress && !item.streamable) {
      flash('Still downloading' + (item.readiness != null ? ' (' + Math.round(item.readiness * 100) + '%)' : '') + ' - not ready to play yet');
      return;
    }
    var id = (item && item.id) || '';
    pickId = id; lastProgAt = 0;   // track what we asked to play (fallback for progress reports before customData arrives)
    if (SHUFFLE.order.length && !shuffleActive(id)) shuffleReset();   // manually playing another show ends shuffle
    B.playPend = Date.now();
    act('/load-media?mediaId=' + encodeURIComponent(id) + '&startTime=' + Math.floor(startSec || 0) +
      '&title=' + encodeURIComponent((item && item.title) || '') + '&sub=' + encodeURIComponent((item && item.subtitle) || '') +
      '&maxh=' + (maxDefault | 0)); // start at the Settings > Default quality resolution
    blog('act', 'play ' + (fileBase(id) || id) + (startSec ? (' @' + Math.floor(startSec) + 's') : ''));
    loadingItem = item; showLoading(item);
    showBrowse(false);
  }

  // ---- scores + certs (client cache) ----
  var CLS = 'upcast.mock.meta', CMETA = (function () { try { return JSON.parse(localStorage.getItem(CLS) || '{}') || {}; } catch (e) { return {}; } })(), cmetaT = null;
  function cmetaSaveSoon() { if (cmetaT) return; cmetaT = setTimeout(function () { cmetaT = null; try { localStorage.setItem(CLS, JSON.stringify(CMETA)); } catch (e) {} }, 1000); }
  function cmetaGet(kind, id) { var e = CMETA[kind + ':' + id]; if (!e) return null; return (Date.now() - e.at < (e.v ? 2592000000 : 86400000)) ? e : null; }
  function cmetaSet(kind, id, v) { CMETA[kind + ':' + id] = { v: v || '', at: Date.now() }; cmetaSaveSoon(); }
  // The ratings and certificates already known go onto the cards before anything is drawn.
  function hydrateMeta(list) {
    list.forEach(function (c) {
      var s = cmetaGet('score', scoreKey(c)), k = certKey(c), e = k ? cmetaGet('cert', k) : null;
      if (s && s.v) c.score = s.v;
      if (e && e.v) { c.cert = e.v; c.kids = isKidsCert(e.v); }
    });
  }
  // The rest are asked for, and patched onto the cards on screen when they arrive.
  function fetchScores(list) {
    var byKey = {}, items = [];
    (list || []).forEach(function (c) {
      var id = (c._rep && c._rep.id) || c.id; if (!id || ('' + id).indexOf('demo-') === 0) return;
      var key = scoreKey(c);   // one key per SERIES (or per movie), never per episode
      if (byKey[key]) { byKey[key].push(c); return; }
      if (cmetaGet('score', key)) return;
      byKey[key] = [c];
      var rep = c._rep || {};
      var isShow = !!(c.type === 'show' || c.series || rep.type === 'show' || rep.series);
      var title = (isShow ? (c.series || rep.series || c.title) : (c.title || rep.title)) || c.title || '';
      var ym = ('' + (c.subtitle || '')).match(/(19|20)\d{2}/);
      var year = c.year || rep.year || (ym ? ym[0] : '');
      items.push({ key: key, type: isShow ? 'series' : 'movie', imdb: metaFor(c).imdb, title: title, year: '' + year });
    });
    if (!items.length) return;
    fetch(BASE + '/mock-receiver/scores', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ items: items }) })
      .then(function (r) { return r.json(); }).then(function (j) {
        var scores = (j && j.scores) || {}, any = false;
        items.forEach(function (it) { var sc = scores[it.key] || ''; cmetaSet('score', it.key, sc); if (sc) { byKey[it.key].forEach(function (c) { c.score = sc; }); any = true; } });
        if (any) metaArrived(false);
      }).catch(function () {});
  }
  function metaArrived(certs) {
    refreshCards();
    if (B.view === 'detail' && detailItem) renderDetailMeta(detailItem);
    if (certs && B.view === 'library' && libMode === 'kids') renderLibrary(true);   // which titles are for kids comes from the certificate
  }
  function isKidsCert(c) { return c === 'G' || c === 'PG' || c === 'TV-Y' || c === 'TV-Y7' || c === 'TV-Y7-FV' || c === 'TV-G' || c === 'TV-PG'; }
  function fetchCerts(list) {
    var map = {}, ids;
    (list || []).forEach(function (c) { var imdb = certKey(c); if (!imdb || cmetaGet('cert', imdb)) return; (map[imdb] || (map[imdb] = [])).push(c); });
    ids = Object.keys(map); if (!ids.length) return;
    fetch(BASE + '/mock-receiver/certs?ids=' + encodeURIComponent(ids.join(','))).then(function (r) { return r.json(); }).then(function (j) {
      var certs = (j && j.certs) || {}, any = false;
      ids.forEach(function (imdb) { var cert = certs[imdb] || ''; cmetaSet('cert', imdb, cert); if (cert) { map[imdb].forEach(function (c) { c.cert = cert; c.kids = isKidsCert(cert); }); any = true; } });
      if (any) metaArrived(true);
    }).catch(function () {});
  }

  // ---- hover / dwell preview (self-contained; best-effort inline video) ----
  var PREVIEW_DELAY = 1600, PREVIEW_START = 300;
  // A preview holds the screen on (WebView keeps it on for any playing <video>) for about
  // PREVIEW_HOLD_MS of playing, then ends and is a plain card again, as at the title's end. Its clock starts when it first
  // plays; key presses do not extend it. No new preview starts once the remote has been idle that
  // long either, so a background re-render cannot start another one on a TV nobody is using.
  var PREVIEW_HOLD_MS = 5 * 60 * 1000, lastKeyAt = Date.now(), prevKeyAt = 0, previewHoldT = null, previewHoldSeq = -1;
  function scrollingFast() { return lastKeyAt - prevKeyAt < 140 && Date.now() - lastKeyAt < 140; }   // an arrow held down (or hammered)
  function remoteIdle() { return Date.now() - lastKeyAt >= PREVIEW_HOLD_MS; }
  function armPreviewHold() {
    if (previewHoldSeq === previewSeq) return; // this preview's clock already runs ('playing' again after a stall)
    previewHoldSeq = previewSeq;
    var seq = previewSeq;
    clearTimeout(previewHoldT);
    previewHoldT = setTimeout(function () {
      previewHoldT = null;
      if (!previewOn || seq !== previewSeq) return;
      blog('preview', 'played 5 min: back to a card ' + (previewId ? fileBase(previewId) : ''));
      previewEndedId = previewId; // a plain card until focus moves, as after its end
      teardownPreview();
    }, PREVIEW_HOLD_MS);
  }
  var previewTimer = null, previewOn = false, previewId = null, previewVideo = null, previewHls = null, previewMuted = false, hlsLibP = null;
  var previewNodes = null, previewCard = null, previewThumb = null, previewTimeout = null, previewPushed = null, previewCompact = false;
  // previewSeq is bumped on every start AND every teardown; each async step (metadata load, the
  // hls-lib load, the stall timeout, the error fallbacks) captures the value at kickoff and BAILS
  // if it no longer matches - so a torn-down/replaced preview can never resurrect or keep the
  // shared <video>/HLS running in the background. previewMetaFn is the live loadedmetadata listener (removed on teardown so
  // stale ones never accumulate on the shared element). previewEndedId is a card whose preview
  // played to its end: it stays a plain card until focus leaves it, so it does not auto-loop.
  var previewSeq = 0, previewMetaFn = null, previewEndedId = null;
  function previewConnected() { try { return !!(previewCard && document.contains(previewCard)); } catch (e) { return true; } }
  function previewEnabled() { return true; }
  function loadHlsLib() { if (window.Hls) return Promise.resolve(window.Hls); if (hlsLibP) return hlsLibP; hlsLibP = new Promise(function (res) { var s = document.createElement('script'); s.src = BASE + '/app/hls.min.js?v=' + encodeURIComponent((window.__UPCAST_VER && window.__UPCAST_VER.hls) || VER); s.onload = function () { res(window.Hls || null); }; s.onerror = function () { res(null); }; document.head.appendChild(s); }); return hlsLibP; }
  function probeCan(kind, mime) { try { var el = document.createElement(kind); var r = el.canPlayType && el.canPlayType(mime); return r === 'maybe' || r === 'probably'; } catch (e) { return false; } }
  function buildCaps() {
    var VM = { h264: 'video/mp4; codecs="avc1.640028"', hevc: 'video/mp4; codecs="hvc1.1.6.L93.B0"', vp9: 'video/mp4; codecs="vp09.00.10.08"', av1: 'video/mp4; codecs="av01.0.08M.08"' };
    var AM = { aac: 'audio/mp4; codecs="mp4a.40.2"', ac3: 'audio/mp4; codecs="ac-3"', eac3: 'audio/mp4; codecs="ec-3"', opus: 'audio/webm; codecs="opus"', flac: 'audio/mp4; codecs="flac"', mp3: 'audio/mpeg', vorbis: 'audio/webm; codecs="vorbis"' };
    var vid = [], aud = [], k;
    for (k in VM) { if (probeCan('video', VM[k])) vid.push(k); }
    for (k in AM) { if (probeCan('audio', AM[k])) aud.push(k); }
    return { codecs: { video: vid, audio: aud }, formats: ['mp4'], screen: { width: screen.width, height: screen.height, dpr: window.devicePixelRatio || 1 }, net: { type: '', effectiveType: '', saveData: false }, maxBitrate: 0, qualityPref: '' };
  }
  function previewDestroyHls() { if (previewHls) { try { previewHls.destroy(); } catch (e) {} previewHls = null; } }
  function libPreviewTarget(it) {
    if (it.series && it.episodes && it.episodes.length) { for (var i = 0; i < it.episodes.length; i++) { var e = it.episodes[i], p = progOf(e.id); if (p && isResumable(p.progress, p.duration)) return { id: e.id, resumeSec: p.progress }; } return { id: it.episodes[0].id, resumeSec: 0 }; }
    var rep = it._rep || it, pm = progOf(rep.id); return { id: rep.id, resumeSec: (pm && isResumable(pm.progress, pm.duration)) ? pm.progress : 0 };
  }
  // The card a preview would play on: { el, id, item, resumeSec, strip, i }, or null. The same rule in
  // every view: a series previews a playable episode; an episode rail has no preview.
  function focusedCard() {
    var strip = null, i = 0, it = null;
    if (B.onNav) return null;
    if (B.view === 'home') { var r = rows[B.focus.row]; if (!r || r.series || homeHeroOn) return null; strip = r.strip; i = B.focus.col; it = r.entries[i].item || {}; }
    else if (B.view === 'library' && libZone === 'grid' && libStrip) { strip = libStrip; i = libFocus; it = LIB_SHOWN[i]; }
    if (!strip || !strip.els[i]) return null;
    var tgt = libPreviewTarget(it);
    return { el: strip.els[i], id: tgt.id, item: it, resumeSec: tgt.resumeSec, strip: strip, i: i };
  }
  function ensurePreviewEls() {
    if (previewVideo) return;
    previewVideo = document.createElement('video'); previewVideo.className = 'cpv';
    previewVideo.muted = false; previewVideo.setAttribute('playsinline', ''); previewVideo.preload = 'auto';
    previewVideo.addEventListener('playing', function () {
      armPreviewHold();
      if (previewThumb) previewThumb.classList.add('playing');
      previewVideo.classList.add('on');
      if (previewTimeout) { clearTimeout(previewTimeout); previewTimeout = null; }
      blog('preview', 'playing ' + (previewId ? fileBase(previewId) : ''));
      // TV DIAGNOSTIC (temporary): the preview plays AUDIO on the real TV but the
      // VIDEO is invisible. Report the decoded frame size (vw/vh>0 = frames are
      // decoding), the element's computed opacity, and its on-screen rect, to tell
      // a decode miss from a compositing/hardware-overlay miss (a second <video>
      // may render to a plane behind the opaque card on the device).
      try { var pr = previewVideo.getBoundingClientRect(); send('preview-vid', 'vw=' + previewVideo.videoWidth + ' vh=' + previewVideo.videoHeight + ' op=' + getComputedStyle(previewVideo).opacity + ' l=' + Math.round(pr.left) + ' t=' + Math.round(pr.top) + ' w=' + Math.round(pr.width) + ' h=' + Math.round(pr.height) + ' cardW=' + (previewCard ? previewCard.offsetWidth : -1), 0); } catch (e) {}
    });
    // A preview that plays to the end returns to being a regular card. Remember the id so
    // it does not immediately re-preview itself (auto-loop) until focus moves off and back.
    previewVideo.addEventListener('ended', function () {
      if (!previewOn) return;
      blog('preview', 'ended -> back to card ' + (previewId ? fileBase(previewId) : ''));
      previewEndedId = previewId;
      teardownPreview();
    });
  }
  function previewMuteGlyph() { return previewMuted ? '&#128263; M' : '&#128266; M'; }
  function previewInfoHTML(it) {
    it = it || {};
    // View-agnostic: home and library render the SAME card, so one title rule
    // runs in both (a grouped library card carries the series name in it.title).
    var t = it.title || it.series || it.subtitle || 'Untitled';
    var h = '<span class="cpv-t">' + esc(t) + '</span>';
    var rt = scoreOf(it), ct = certOf(it);
    if (rt) h += '<span class="st">&#9733; ' + esc(rt) + '</span>';
    if (ct) h += '<span class="cert' + (isKidsCert(ct) ? ' kids' : '') + '">' + esc(ct) + '</span>';
    h += '<span class="mute">' + previewMuteGlyph() + '</span>';
    return h;
  }
  function previewFmtT(s) { s = Math.max(0, Math.round(s)); var mm = Math.floor(s / 60), ss = s % 60; return mm + ':' + (ss < 10 ? '0' : '') + ss; }
  function startPreviewPlayback(f, badge, seq) {
    var pv = previewVideo; previewStale = true; releasePreview(); previewMuted = false; pv.muted = false;
    blog('preview', 'start ' + (isRealPath(f.id) ? fileBase(f.id) : ('demo:' + f.id)) + ' real=' + isRealPath(f.id) + ' resume=' + Math.round(f.resumeSec || 0));
    var cutAt = null;   // where in the title the server's playlist for this preview starts; null: it sent the whole title
    var onmeta = function () {
      pv.removeEventListener('loadedmetadata', onmeta); if (previewMetaFn === onmeta) previewMetaFn = null;
      if (seq !== previewSeq) return; // torn down / replaced while metadata was loading: do not touch the shared element
      var dur = pv.duration || 0, s;
      if (cutAt != null) {   // the playlist holds just this stretch, and the player's clock starts at 0 there
        s = f.resumeSec > 30 ? f.resumeSec : cutAt;
        if (badge) badge.textContent = (f.resumeSec > 30 ? 'Resume ' : 'Preview ') + previewFmtT(s);
        if (s - cutAt > 1) pv.currentTime = s - cutAt;
      }
      else if (f.resumeSec > 30) { s = f.resumeSec; if (badge) badge.textContent = 'Resume ' + previewFmtT(s); }
      // Start at most PREVIEW_START (5m) in, or 20% for shorter titles - never near the end, so the
      // preview keeps playing for as long as the card stays focused, up to the video's real end.
      else { s = Math.min(PREVIEW_START, dur * 0.2); if (badge) badge.textContent = 'Preview ' + previewFmtT(s); }
      if (dur && cutAt == null) { try { pv.currentTime = Math.max(0, Math.min(dur - 2, s)); } catch (e) {} }
      var pp = pv.play(); if (pp && pp.then) pp.catch(function (err) {
        // Autoplay WITH sound can be blocked; retry muted so the preview still plays.
        if (seq !== previewSeq) return;
        blog('preview', 'play-reject ' + err + ' -> retry muted');
        try { pv.muted = true; previewMuted = true; var mel = previewThumb && previewThumb.querySelector('.cpv-info .mute'); if (mel) mel.innerHTML = previewMuteGlyph(); var p2 = pv.play(); if (p2 && p2.then) p2.catch(function () {}); } catch (e) {}
      });
    };
    pv.addEventListener('loadedmetadata', onmeta); previewMetaFn = onmeta;
    // If it has not started within 8s, stop the spinner (show the gradient, not an
    // endless spin) and log WHY - so a title that fails to preview is diagnosable.
    if (previewTimeout) clearTimeout(previewTimeout);
    previewTimeout = setTimeout(function () {
      if (seq !== previewSeq) return;
      if (previewThumb && !previewThumb.classList.contains('playing')) {
        previewThumb.classList.add('playing');
        blog('preview', 'timeout ' + fileBase(f.id) + ' ready=' + pv.readyState + ' net=' + pv.networkState + (pv.error ? (' err=' + pv.error.code) : ''));
      }
    }, 8000);
    // On the receiver a plain <video src> can play NEITHER a raw library file
    // (an mkv/hevc the browser cannot demux or decode) NOR the server's HLS
    // playlist (Chrome has no native HLS). So a REAL title ALWAYS goes through
    // HLS.js (MSE) against the transcode endpoint, which the server serves as a
    // seekable H.264/AAC stream once our /client-caps POST is stored. direct()
    // is only for an already browser-friendly source (the demo mp4, or one the
    // server explicitly says is direct-playable), and the two modes cross-fall
    // back if the first errors - so a bad verdict no longer leaves a black card.
    var triedDirect = false, triedHls = false, viaHls;
    var direct = function (u) {
      triedDirect = true; previewDestroyHls();
      pv.onerror = function () { pv.onerror = null; if (seq !== previewSeq) return; blog('preview', 'direct-error ready=' + pv.readyState + (pv.error ? (' code=' + pv.error.code) : '')); if (!triedHls) viaHls(u); };
      pv.removeAttribute('src'); pv.src = u; pv.load();
    };
    viaHls = function (u) {
      triedHls = true;
      loadHlsLib().then(function (Hls) {
        if (seq !== previewSeq) return; // preview gone: never attach a new HLS to the shared element
        if (Hls && Hls.isSupported()) {
          previewDestroyHls(); pv.onerror = null; pv.removeAttribute('src');
          previewHls = new Hls({ enableWorker: true });
          previewHls.on(Hls.Events.ERROR, function (e, d) { if (d && d.fatal) { if (seq !== previewSeq) { previewDestroyHls(); return; } blog('preview', 'hls-error ' + ((d && d.details) || '') + ' type=' + ((d && d.type) || '')); previewDestroyHls(); if (!triedDirect) direct(u); } });
          previewHls.on(Hls.Events.LEVEL_LOADED, function (e, d) { var m = /^preview=([\d.]+)/.exec((d.details.fragments[0] || {}).title || ''); if (m) cutAt = +m[1]; });
          previewHls.loadSource(u); previewHls.attachMedia(pv);
        } else { blog('preview', 'no-mse-native'); if (!triedDirect) direct(u); }
      });
    };
    if (!isRealPath(f.id)) { direct(BASE + '/mock-receiver/sample.mp4'); return; }
    // A ?maxh=240 request SELF-DESCRIBES: the server always transcodes it to a
    // tiny 240p H.264/AAC HLS stream, so NO /client-caps POST is needed. That
    // POST could be missed or raced (and is CORS-fragile on the real receiver),
    // which left hls.js parsing raw mkv bytes as a manifest (manifestParsingError
    // -> "preview never plays for some videos"). Go straight to hls.js.
    // &preview: only the few minutes it will show. A server from before that sends the whole title.
    var url = mediaURLFor(f.id) + '?maxh=240&preview=' + (f.resumeSec > 30 ? Math.floor(f.resumeSec) : 'auto') + '&alang=' + encodeURIComponent(window.UPCAST_AUDIO_LANG(f.id));
    blog('preview', 'hls(240) ' + fileBase(f.id));
    viaHls(url);
  }
  // Expand the focused CARD in place into a wide 16:9 (no floating overlay), the SAME way in every
  // view: it grows to the RIGHT from its poster height and lifts, and the cards to its right on that
  // line slide over by the difference.
  // Only their transforms animate, so the slide costs no layout. It shifts left just enough to fit
  // when it would overrun the right edge (a grid's last columns).
  function startPreview(f) {
    if (!f || !f.el || !previewEnabled()) return;
    if (BROKEN[f.id]) return; // nothing to show: the card's "Damaged" badge says why
    // A list row has no poster .thumb to expand into 16:9; it previews IN its own thumbnail,
    // reusing the SAME video + HLS + teardown machinery (just no card expansion) so list mode
    // still previews on dwell, consistent with the poster grid.
    var compact = !!f.el.querySelector('.lr-thumb');
    var thumb = f.el.querySelector(compact ? '.lr-thumb' : '.thumb'); if (!thumb) return;
    ensurePreviewEls();
    var seq = ++previewSeq; // this preview's token: any earlier async is now invalidated
    previewOn = true; previewId = f.id; previewCard = f.el; previewThumb = thumb; previewEndedId = null; previewCompact = compact;
    if (compact) {
      f.el.classList.add('previewing');
      var cph = thumb.querySelector('.ph'), cart = thumb.querySelector('.art');
      if (cph) cph.style.display = 'none'; if (cart) cart.style.display = 'none';
      thumb.classList.remove('playing');
      var cspin = document.createElement('div'); cspin.className = 'cpv-spin';
      previewNodes = [previewVideo, cspin];
      previewVideo.classList.remove('on');
      previewNodes.forEach(function (n) { thumb.appendChild(n); });
      startPreviewPlayback(f, null, seq);
      return;
    }
    var th = thumb.offsetHeight || 237;
    var wide = Math.round(th * 16 / 9);
    var baseW = f.el.offsetWidth || 190; // intrinsic card width BEFORE expanding (for the grid neighbour push)
    f.el.classList.add('previewing');
    // HARD-HIDE the poster (the .art image AND the .ph gradient) with inline
    // display:none - it BEATS every CSS rule (the CSS-only opacity:0 lost the
    // specificity war to `.art.on{opacity:1}`, so the poster was never actually
    // hidden). On the real TV the preview <video> renders to a hardware plane
    // BEHIND the page, so an opaque poster over it = audio-but-no-video; gone, the
    // plane shows through. Restored in teardownPreview.
    var _ph = thumb.querySelector('.ph'), _art = thumb.querySelector('.art');
    if (_ph) _ph.style.display = 'none';
    if (_art) _art.style.display = 'none';
    f.el.style.width = wide + 'px'; thumb.style.width = wide + 'px';
    // Keep the wide card inside the visible scroll box.
    var over = f.el.parentNode.getBoundingClientRect().left + f.el.offsetLeft + wide - (f.el.closest('#home-scroll,#lib-scroll').getBoundingClientRect().right - 16);
    f.el.style.transform = over > 0 ? ('translate(' + -Math.round(over) + 'px,-8px)') : 'translateY(-8px)';
    previewPushed = [];
    for (var k in f.strip.els) if (+k > f.i && f.strip.line(+k) === f.strip.line(f.i) || (f.strip.o.across && +k > f.i)) { f.strip.els[k].style.transform = 'translateX(' + (wide - baseW) + 'px)'; previewPushed.push(f.strip.els[k]); }
    thumb.classList.remove('playing');
    var badge = document.createElement('div'); badge.className = 'cpv-badge'; badge.textContent = 'Preview';
    var grad = document.createElement('div'); grad.className = 'cpv-grad';
    var spin = document.createElement('div'); spin.className = 'cpv-spin';
    var info = document.createElement('div'); info.className = 'cpv-info'; info.innerHTML = previewInfoHTML(f.item);
    previewNodes = [previewVideo, grad, spin, badge, info];
    previewVideo.classList.remove('on');
    previewNodes.forEach(function (n) { thumb.appendChild(n); });
    startPreviewPlayback(f, badge, seq);
  }
  // Letting the preview's player go (its stream, its decoder) takes longer than everything else a
  // press does, so the card is put back at once and the player let go once that is drawn. now: before
  // a title plays, which needs the decoder, and when the page is hidden, where nothing is drawn.
  var previewStale = false;
  function releasePreview() {
    if (!previewStale) return; previewStale = false;
    previewDestroyHls(); previewVideo.removeAttribute('src'); previewVideo.load();
  }
  function teardownPreview(now) {
    previewSeq++; // invalidate ANY in-flight async for the preview being torn down
    if (previewHoldT) { clearTimeout(previewHoldT); previewHoldT = null; }
    if (previewMetaFn && previewVideo) { try { previewVideo.removeEventListener('loadedmetadata', previewMetaFn); } catch (e) {} previewMetaFn = null; }
    if (previewTimeout) { clearTimeout(previewTimeout); previewTimeout = null; }
    if (previewVideo) { previewVideo.onerror = null; previewVideo.pause(); previewVideo.classList.remove('on'); previewStale = true; if (now) releasePreview(); else later(releasePreview); }
    if (previewNodes) { previewNodes.forEach(function (n) { try { if (n && n.parentNode) n.parentNode.removeChild(n); } catch (e) {} }); previewNodes = null; }
    if (previewPushed) { previewPushed.forEach(function (k) { k.style.transform = ''; }); previewPushed = null; }
    if (previewCard) { previewCard.classList.remove('previewing'); previewCard.style.width = ''; previewCard.style.transform = ''; }
    if (previewThumb) {
      previewThumb.style.width = ''; previewThumb.classList.remove('playing');
      // Restore the poster hidden while previewing (see startPreview).
      var _rp = previewThumb.querySelector('.ph'), _ra = previewThumb.querySelector('.art');
      if (_rp) _rp.style.display = ''; if (_ra) _ra.style.display = '';
    }
    previewCard = null; previewThumb = null; previewOn = false; previewId = null; previewCompact = false;
  }
  function cancelPreview(now) { if (previewTimer) { clearTimeout(previewTimer); previewTimer = null; } previewEndedId = null; if (previewOn) teardownPreview(now); else if (now) releasePreview(); }
  function schedulePreview() {
    if (previewTimer) { clearTimeout(previewTimer); previewTimer = null; }
    if (!previewEnabled() || !B.shown || !userMoved || remoteIdle()) { cancelPreview(); return; }
    var f = focusedCard();
    if (!f) { previewEndedId = null; if (previewOn) teardownPreview(); return; }
    if (f.id === previewEndedId) { if (previewOn) teardownPreview(); return; } // it ran to the end: stay a plain card until focus leaves it
    previewEndedId = null;
    // A live preview whose card was rebuilt (a background re-render wipes the grid) or whose
    // focus moved elsewhere MUST be torn down HERE - otherwise the detached <video> keeps
    // playing/loading in the background and is never killed.
    if (previewOn && (previewId !== f.id || previewCard !== f.el || !previewConnected())) teardownPreview();
    if (previewOn && previewId === f.id) return;
    previewTimer = setTimeout(function () { startPreview(focusedCard()); }, PREVIEW_DELAY);
  }
  function togglePreviewMute() { if (!previewOn || !previewVideo) return; previewMuted = !previewMuted; previewVideo.muted = previewMuted; if (!previewMuted) { var p = previewVideo.play(); if (p && p.then) p.catch(function () {}); } var mel = previewThumb && previewThumb.querySelector('.cpv-info .mute'); if (mel) mel.innerHTML = previewMuteGlyph(); }

  // ---- browse key routing (player inactive) ----
  function onBrowseKey(sem) {
    if (sem === 'm' && previewOn) { togglePreviewMute(); return; }
    if (B.view === 'home') {
      if (B.onNav) { if (sem === 'left') tabStep(-1); else if (sem === 'right') tabStep(1); else if (sem === 'down' || sem === 'ok') { if (heroActive()) enterHero(); else enterContent(); } return; }
      if (homeHeroOn) { // the rotating billboard: Play / More Info
        if (sem === 'left') heroMove(-1); else if (sem === 'right') heroMove(1);
        else if (sem === 'up' || sem === 'back') { homeHeroOn = false; B.onNav = true; paintFocus(); }
        else if (sem === 'down') { if (rows.length) { homeHeroOn = false; B.focus = { row: 0, col: 0 }; clampFocus(); paintFocus(); } }
        else if (sem === 'ok' || sem === 'playpause') heroActivate();
        return;
      }
      if (sem === 'left') moveFocus(0, -1);
      else if (sem === 'right') moveFocus(0, 1);
      else if (sem === 'up') { if (B.focus.row === 0) { if (heroActive()) enterHero(); else { B.onNav = true; paintFocus(); } } else moveFocus(-1, 0); }
      else if (sem === 'down') moveFocus(1, 0);
      else if (sem === 'ok') homeOk();
      else if (sem === 'back') { if (heroActive()) enterHero(); else { B.onNav = true; paintFocus(); } }
      return;
    }
    if (B.view === 'library') {
      if (libZone === 'nav') {
        if (sem === 'left') tabStep(-1); else if (sem === 'right') tabStep(1);
        else if (sem === 'down' || sem === 'ok') setLibZone(libTop() === 'nav' ? 'grid' : libTop()); // drop to the pill row (plain Library), the letter pad (Search) or straight to the grid (Kids/Downloading)
        return;
      }
      if (libZone === 'cat') { // the Movies / TV Series / Other pill row: left/right filters live
        if (sem === 'left') catStep(-1); else if (sem === 'right') catStep(1);
        else if (sem === 'up' || sem === 'back') setLibZone('nav');
        else if (sem === 'down' || sem === 'ok') setLibZone('grid');
        return;
      }
      if (libZone === 'pad') {
        if (sem === 'left') padMove(0, -1); else if (sem === 'right') padMove(0, 1);
        else if (sem === 'up') padMove(-1, 0); else if (sem === 'down') padMove(1, 0);
        else if (sem === 'ok') padPress(PAD[padAt[0]][padAt[1]]);
        else if (sem === 'back') setLibZone('nav');
        return;
      }
      if (sem === 'left') libMove(-1);
      else if (sem === 'right') libMove(1);
      else if (sem === 'up') { if (libFocus < libCols) setLibZone(libTop()); else libMove(-libCols); }
      else if (sem === 'down') libMove(libCols);
      else if (sem === 'ok') { var lc = LIB_SHOWN[libFocus]; if (lc) selectLib(lc); }
      else if (sem === 'back') setLibZone(libTop());
      return;
    }
    if (B.view === 'episodes') {
      if (epZone === 'play') { // the primary Play/Resume button (list-mode direct entry)
        if (sem === 'ok' || sem === 'playpause') activateEpPlay();
        else if (sem === 'down') { epZone = epHeadChips.length ? 'head' : 'cards'; paintEp(); }
        else if (sem === 'back') backFromEpisodes();
        return;
      }
      if (epZone === 'head') { // the season tabs + Shuffle chip row
        if (sem === 'left') epHeadMove(-1);
        else if (sem === 'right') epHeadMove(1);
        else if (sem === 'ok' || sem === 'playpause') activateChip(epHeadFocus);
        else if (sem === 'up') { if (epPlayAct) { epZone = 'play'; paintEp(); } }
        else if (sem === 'down') { epZone = 'cards'; paintEp(); }
        else if (sem === 'back') backFromEpisodes();
        return;
      }
      if (sem === 'left') epMove(-1);
      else if (sem === 'right') epMove(1);
      else if (sem === 'up') { if (epFocus < epCols) { if (epHeadChips.length) { epZone = 'head'; paintEp(); } else if (epPlayAct) { epZone = 'play'; paintEp(); } else epMove(-epCols); } else epMove(-epCols); }
      else if (sem === 'down') epMove(epCols);
      else if (sem === 'ok' || sem === 'playpause') { var ep = epShown[epFocus]; if (ep) selectEpisode(ep); }
      else if (sem === 'back') backFromEpisodes();
      return;
    }
    if (B.view === 'settings') {
      if (setDebugId) { if (sem === 'back' || sem === 'ok') { setDebugId = null; renderSettings(); } return; } // the centered debug QR is up; OK/Back closes it
      if (setApkShow) { // the APK download panel is up
        if (sem === 'back') { setApkShow = false; renderSettings(); }
        else if (sem === 'ok') { if (window.UpcastApp && window.UpcastApp.downloadUpdate) doApkDownload(); else { setApkShow = false; renderSettings(); } } // OK downloads onto this TV when supported, else closes
        return;
      }
      if (B.onNav) { if (sem === 'left') tabStep(-1); else if (sem === 'right') tabStep(1); else if (sem === 'down' || sem === 'ok') { B.onNav = false; setFocus = 0; paintSettings(); } return; }
      if (sem === 'up') { if (setFocus === 0) { B.onNav = true; paintSettings(); } else { setFocus--; paintSettings(); } }
      else if (sem === 'down') { if (setFocus < SET_ITEMS.length - 1) { setFocus++; paintSettings(); } }
      else if (sem === 'left' && SET_ITEMS[setFocus] && SET_ITEMS[setFocus].dyn) settingsActivate(-1); // change a toggle/cycle item (Browse layout, Subtitle language) in place
      else if (sem === 'right' && SET_ITEMS[setFocus] && SET_ITEMS[setFocus].dyn) settingsActivate(1);
      else if (sem === 'ok') settingsActivate(1);
      else if (sem === 'back') { B.onNav = true; paintSettings(); }
      return;
    }
    if (B.view === 'detail') {
      if (sem === 'up') detailMove(-1);
      else if (sem === 'down') detailMove(1);
      else if (sem === 'ok' || sem === 'playpause') activateDetail();
      else if (sem === 'back') backFromDetail();
      return;
    }
  }

  // ---- menu speed as the viewer gets it (server.log, client-log menu-perf / menu-boot) --------
  // Per press the menu handles: from the press itself (the event's own timestamp, so time spent
  // queued behind a busy page counts) to the first frame drawn after it, with the main-thread
  // stalls (tasks over 50 ms) of the same stretch. One line per stretch of use, split by view.
  // worst: the longest stalls, as [ms the page was blocked, view, function:position in the served
  // patch, ms it ran]. glide: frames per second drawn while a press's movement runs, timed on every
  // fourth press (timing it costs frames too), and the longest gap between two: the page can answer
  // at once and still look slow when the TV's graphics chip cannot keep up.
  var keyDrawn = true;   // the last press's frame is out
  var PERF = null, perfT = null, perfObs = null, PERF_QUIET_MS = 15000;
  function perfNew() { return { keys: {}, n: 0, stalls: 0, stallSum: 0, stallMax: 0, worst: [], frames: 0, glideMs: 0, gap: 0 }; }
  function perfSend(ev, o) {
    o.ev = ev; o.patch = VER;
    if (!MOCK) { send(ev, JSON.stringify(o), 0); return; }   // the real cast page cannot fetch an http server
    fetch(BASE + '/client-log', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(o), keepalive: true })
      .catch(function (e) { send('perf', 'client-log failed: ' + e, 0); });
  }
  function perfFlush() {
    clearTimeout(perfT); perfT = null; var p = PERF; PERF = null;
    if (!p || !p.n) return;
    var o = { n: p.n, stalls: p.stalls, stallSum: Math.round(p.stallSum), stallMax: Math.round(p.stallMax), servers: peerBases().length, worst: p.worst.sort(function (x, y) { return y[0] - x[0]; }).slice(0, 5), views: {} };
    if (p.glideMs) o.glide = { fps: Math.round(p.frames * 1000 / p.glideMs), gap: Math.round(p.gap) };
    Object.keys(p.keys).forEach(function (v) {
      var a = p.keys[v].sort(function (x, y) { return x - y; });
      o.views[v] = { n: a.length, p50: Math.round(a[a.length >> 1]), p95: Math.round(a[Math.min(a.length - 1, Math.floor(a.length * 0.95))]), max: Math.round(a[a.length - 1]) };
    });
    perfSend('menu-perf', o);
  }
  function perfKey(e, view) {
    var t0 = e.timeStamp; keyDrawn = false;
    requestAnimationFrame(function () {
      var ch = new MessageChannel();   // runs right after this frame's style, layout and paint
      ch.port1.onmessage = function () {
        keyDrawn = true;
        if (!PERF) PERF = perfNew();
        (PERF.keys[view] || (PERF.keys[view] = [])).push(performance.now() - t0); PERF.n++;
        clearTimeout(perfT); perfT = setTimeout(perfFlush, PERF_QUIET_MS);
        if (PERF.n % 4 === 0) perfGlide(PERF);
        if (PERF.n >= 200) perfFlush();
      };
      ch.port2.postMessage(0);
    });
  }
  function perfGlide(p) {
    var t0 = 0, last = 0;
    requestAnimationFrame(function tick(t) {
      if (!t0) t0 = last = t;
      else { p.frames++; p.gap = Math.max(p.gap, t - last); p.glideMs += t - last; last = t; }
      if (t - t0 < 170) requestAnimationFrame(tick);
    });
  }
  var perfFrames = null;
  if (typeof PerformanceObserver === 'function' && (PerformanceObserver.supportedEntryTypes || []).indexOf('long-animation-frame') >= 0) {
    perfFrames = new PerformanceObserver(function (l) {
      if (!B.shown) return;
      l.getEntries().forEach(function (e) {
        if (e.blockingDuration < 20) return;
        var s = e.scripts.slice().sort(function (x, y) { return y.duration - x.duration; })[0];
        if (!PERF) PERF = perfNew();
        PERF.worst.push([Math.round(e.blockingDuration), B.view, s ? ((s.sourceFunctionName || s.invoker || '?').slice(0, 40) + ':' + s.sourceCharPosition) : 'drawing', s ? Math.round(s.duration) : 0]);
        if (PERF.worst.length > 40) PERF.worst.shift();
      });
    });
    perfFrames.observe({ type: 'long-animation-frame' });
  }
  if (typeof PerformanceObserver === 'function' && (PerformanceObserver.supportedEntryTypes || []).indexOf('longtask') >= 0) {
    perfObs = new PerformanceObserver(function (l) {
      if (!B.shown) return;
      l.getEntries().forEach(function (t) { if (!PERF) PERF = perfNew(); PERF.stalls++; PERF.stallSum += t.duration; PERF.stallMax = Math.max(PERF.stallMax, t.duration); });
    });
    perfObs.observe({ type: 'longtask' });
  }
  // How long the menu took to appear after the page opened, and to hold every server's titles. Once
  // per page load: a patch hot-swapped into a page open for hours has no boot to report.
  var perfBootOff = performance.now() > 20000 || !!window.__upcastMenuBootSent, perfShown = 0, perfSaved = false;
  function perfBoot(stage) {
    if (perfBootOff) return;
    if (stage === 'shown') { perfShown = perfShown || Math.round(performance.now()); return; }
    perfBootOff = window.__upcastMenuBootSent = true;
    perfSend('menu-boot', { saved: perfSaved, shown: perfShown, merged: Math.round(performance.now()), titles: (MERGED || []).length, servers: peerBases().length });
  }

  // ---- key interception ----------------------------------------------------
  function keyHandler(e) {
    try {
      var k = e.key || '', c = e.keyCode || 0;
      backKeyed = true; // set before the key is handled: the Back that returns to browse resets it in showBrowse
      prevKeyAt = lastKeyAt; lastKeyAt = Date.now(); // a preview starts only while someone uses the remote (PREVIEW_HOLD_MS)
      if (MOCK && k === '`') return; // let the harness toggle its dev chrome
      if (introActive()) return; // the mock intro is playing; let the harness skip it, do not double-handle
      var active = playerActive();
      if (!active && !B.shown) return; // intro / nothing to drive yet
      if (!active && B.view === 'library' && libMode === 'search' && /^[a-z0-9 ]$/i.test(k) && !e.ctrlKey && !e.metaKey && !e.altKey) {   // a keyboard types straight into the search
        e.preventDefault(); e.stopImmediatePropagation(); perfKey(e, B.view);
        libZone = 'pad'; B.onNav = false; padPress(k === ' ' ? 'Space' : k.toUpperCase()); return;
      }
      var sem = null;
      if (k === 'ArrowUp' || c === 38) sem = 'up';
      else if (k === 'ArrowDown' || c === 40) sem = 'down';
      else if (k === 'ArrowLeft' || c === 37) sem = 'left';
      else if (k === 'ArrowRight' || c === 39) sem = 'right';
      else if (k === 'Enter' || c === 13) sem = 'ok';
      else if (k === 'MediaPlayPause' || c === 179) sem = 'playpause';
      else if (k === 'MediaTrackNext' || k === 'MediaFastForward' || c === 425 || c === 228 || c === 176 || c === 417) sem = 'next';
      else if (k === 'MediaRewind' || k === 'MediaTrackPrevious' || c === 227 || c === 177 || c === 412) sem = 'prev';
      else if (k === 'AudioVolumeUp' || c === 175) sem = 'volup';
      else if (k === 'AudioVolumeDown' || c === 174) sem = 'voldown';
      else if (k === 'AudioVolumeMute' || c === 173) sem = 'volmute';
      else if (k === 'Backspace' || k === 'Escape' || k === 'GoBack' || k === 'BrowserBack' || c === 8 || c === 27 || c === 166 || c === 461 || c === 10009) sem = 'back';
      else if (k === 'm' || k === 'M') sem = 'm';
      if (!sem) { send('key', (k || '?') + ' (' + c + ')', 1500); return; }
      e.preventDefault(); e.stopImmediatePropagation();
      // A held arrow moves once per frame drawn. Queued repeats kept the menu moving after the
      // button was let go, whenever a move took longer than the repeat rate.
      if (!active && e.repeat && !keyDrawn) return;
      if (active) onCtlKey(sem); else { perfKey(e, B.view); onBrowseKey(sem); }
      send('key-intercept', (k || '?') + ' (' + c + ') -> ' + sem + (active ? ' ctl' : ' browse'), 800);
    } catch (x) { send('patch-key', '' + x, 2000); }
  }
  document.addEventListener('keydown', keyHandler, true);

  // ---- stop on focus loss --------------------------------------------------
  // The moment the receiver/APK loses focus (the Android TV WebView is sent to the
  // background, or the page is hidden), stop EVERYTHING immediately: tear down any
  // browse preview and pause playback, so nothing keeps playing or making sound
  // off-screen. The APK owns its own <video>, so pause the element directly;
  // the real cast routes through /pause (absolute command) so the MediaManager and
  // the phone sender stay in sync - see [[cast-transport-via-server-commands]].
  function stopOnBlur() {
    try {
      cancelPreview(true);
      var v = videoEl();
      if (v && !v.paused && !v.ended) {
        if (MOCK) { try { v.pause(); } catch (e) {} }
        else act('/pause');
      }
      blog('focus', 'lost -> preview off + pause');
    } catch (e) {}
  }
  function onVisibility() { if (document.hidden) stopOnBlur(); else if (B.shown) refreshBrowse(true); }
  window.addEventListener('blur', stopOnBlur);
  document.addEventListener('visibilitychange', onVisibility);

  // ---- loading splash (rich metadata while a title spins up) ---------------
  // Videostream's receiver showed a nice loading page; this is our version with
  // the metadata we already have: a blurred backdrop, the poster, title, rating
  // and cert, and a spinner. Shown from the moment a title is selected until the
  // <video> goes active (or a generous timeout), so there is no bare/weird gap.
  var loadEl = null, loadingItem = null, LOAD_SPLASH_MS = 45000;
  function loadingNow() { return !!(loadingItem && Date.now() - B.playPend < LOAD_SPLASH_MS); }
  function showLoading(item) {
    try {
      var it = item || {};
      if (!loadEl) {
        loadEl = document.createElement('div'); loadEl.id = 'upcast-loading';
        loadEl.innerHTML = '<div class="uld-bd" id="uld-bd"></div><div class="uld-scrim"></div>' +
          '<div class="uld-center"><div class="uld-poster"><div class="uld-ph" id="uld-ph"></div><div class="uld-art art" id="uld-art"></div></div>' +
          '<div class="uld-meta"><div class="uld-title" id="uld-title"></div><div class="uld-sub" id="uld-sub"></div>' +
          '<div class="uld-row"><div class="uld-spin"></div><span class="uld-status">Loading</span></div></div></div>';
        mount(document.body.appendChild(loadEl));
      }
      if (loadEl._itemId !== it.id) {
        loadEl._itemId = it.id;
        loadEl.querySelector('#uld-title').textContent = it.title || 'Loading';
        loadEl.querySelector('#uld-sub').innerHTML = (it.subtitle ? esc(it.subtitle) : '') +
          (scoreOf(it) ? '<span class="uld-st">&#9733; ' + esc(scoreOf(it)) + '</span>' : '') +
          (certOf(it) ? '<span class="uld-cert' + (isKidsCert(certOf(it)) ? ' kids' : '') + '">' + esc(certOf(it)) + '</span>' : '');
        var ph = loadEl.querySelector('#uld-ph'); if (ph) ph.style.backgroundImage = gradFor(it.hue);
        var bd = loadEl.querySelector('#uld-bd'); if (bd) bd.style.backgroundImage = gradFor(it.hue);
        var art = loadEl.querySelector('#uld-art'); if (art) art.classList.remove('on');
        if (it.id) { loadArt(it.id, art, 'card', ART_TILE); loadArt(it.id, bd, 'card', ART_TILE); }
      }
      loadEl.classList.add('on');
    } catch (e) {}
  }
  function hideLoading() { if (loadEl) loadEl.classList.remove('on'); }
  // The base (mock/APK) delegates its loading splash to THIS one, so the app shows a
  // SINGLE loading screen (the receiver's own poster+metadata splash) - on a browse
  // pick AND between episodes (auto-advance), where the base is the only trigger. The
  // base calls HIDE when playback actually starts (crisp); the grace in updateScreens
  // stops the just-ended previous video from clearing it in the meantime.
  window.UPCAST_LOADING = function (item) { try { if (item) loadingItem = item; B.playPend = Date.now(); if (B.shown) showBrowse(false); showLoading(loadingItem || item || {}); } catch (e) {} };
  window.UPCAST_HIDE_LOADING = function () { try { hideLoading(); loadingItem = null; } catch (e) {} };

  // ---- browse show/hide driven by playback state ---------------------------
  var lastScreenState = null;
  function updateScreens() {
    hideNativeUI();
    var active = playerActive(), v = videoEl();
    // Telemetry: log the browse/player state + the receiver's <video> shape each
    // time it changes, so the on-TV idle behavior (does browse show?) is visible
    // in server.log for diagnosis.
    var st = active ? 'player' : (introActive() ? 'intro' : (loadingNow() ? 'loading' : 'browse'));
    if (st !== lastScreenState) {
      lastScreenState = st;
      send('screen-state', st + ' vis=' + (v ? getComputedStyle(v).visibility : '-') + ' sz=' + (v ? (v.offsetWidth + 'x' + v.offsetHeight) : '-') +
        ' ready=' + (v ? v.readyState : '-') + ' dur=' + (v && v.duration ? Math.round(v.duration) : 0) + ' src=' + (v && v.currentSrc ? 1 : 0) + ' err=' + (v && v.error ? v.error.code : 0), 0);
    }
    if (active && Date.now() - B.playPend > 1500) { hideLoading(); loadingItem = null; if (B.shown) showBrowse(false); return; } // grace: a just-requested load keeps its splash while the previous (ended) video is still 'active'
    if (introActive()) { hideLoading(); if (B.shown) showBrowse(false); return; }
    // A title was just selected and is spinning up: show the loading splash (with
    // its metadata) over the browse until the video comes active or it times out.
    if (loadingNow()) { if (B.shown) showBrowse(false); showLoading(loadingItem); return; }
    hideLoading(); loadingItem = null;
    if (!B.shown && Date.now() - B.playPend > 3500) showBrowse(true);
    else if (B.shown && ctlEl && ctlEl.classList.contains('on')) ctlHide();
  }

  // ---- boot browse data ----------------------------------------------------
  function tickClock() { try { var d = new Date(), t = two(d.getHours()) + ':' + two(d.getMinutes()); $$('#home-clock,#lib-clock,#set-clock').forEach(function (el) { el.textContent = t; }); } catch (e) {} }
  var booted = false;
  function bootBrowse() {
    if (booted) return; booted = true;
    setView('home');
    // After a "Refresh receiver" hot-swap, return to the view the user triggered it from (Settings),
    // not home. Only Settings is self-contained enough to restore before browse data loads.
    try { var rv = window.__upcastView; window.__upcastView = null; if (rv && rv.tab === 4) openSettings(); } catch (e) {}
    // Draw the menu as it last was (every server's titles, no network), then ask each server what
    // changed: usually a bodiless 304 and nothing moves. With nothing saved, draw from this page's
    // server alone and merge the others in right after, so a slow or unreachable one never holds the
    // first screen.
    snapLoad().then(function (s) {
      if (s) {
        s.peers.forEach(function (sp) { var p = peerRec(sp.base); for (var k in sp) p[k] = sp[k]; p.ok = p.up = true; });
        MERGED = mergePeers(peerBases()); LIB_PROG = s.watched; WATCHER_STATS = s.watcher; if (MERGED) { perfSaved = true; finishBoot(MERGED, s.recent); return; }
      }
      return loadLibrary('home').then(function (m) { return loadProgress('recent').then(function (r) { finishBoot(Array.isArray(m) ? m : (MERGED || []), r || []); }); });
    });
    setTimeout(function () { finishBoot([], []); }, 3500);
    tickClock(); clockInt = setInterval(tickClock, 15000);
  }
  // The saved menu: each server's titles with the ETag they came under, and the watch records.
  // IndexedDB, not localStorage: a few hundred KB is stored without blocking the page. Tied to this
  // patch version, whose own code shaped the records.
  var snapT = null;
  function snapDb() {
    return new Promise(function (resolve, reject) {
      var rq = indexedDB.open('upcast-menu', 1);
      rq.onupgradeneeded = function () { rq.result.createObjectStore('snap'); };
      rq.onsuccess = function () { resolve(rq.result); };
      rq.onerror = function () { reject(rq.error); };
    });
  }
  function snapLoad() {
    var read = snapDb().then(function (db) {
      return new Promise(function (resolve, reject) {
        var rq = db.transaction('snap').objectStore('snap').get('menu');
        rq.onsuccess = function () { db.close(); resolve(rq.result && rq.result.ver === VER ? rq.result : null); };
        rq.onerror = function () { db.close(); reject(rq.error); };
      });
    }).catch(function (e) { send('snap', 'no saved menu: ' + e, 0); return null; });   // the servers have it all
    return Promise.race([read, new Promise(function (r) { setTimeout(r, 600, null); })]);
  }
  function snapSaveSoon() { clearTimeout(snapT); snapT = setTimeout(snapSave, 5000); }
  function snapSave() {
    if (Date.now() - lastKeyAt < 2000 || playerActive()) { snapSaveSoon(); return; }
    var peers = Object.keys(PEERS).filter(function (b) { return PEERS[b].items && PEERS[b].up; }).map(function (b) {
      var p = PEERS[b]; return { base: b, sid: p.sid, name: p.name, etag: p.etag, artRaw: p.artRaw, items: p.items, hiddenPaths: p.hiddenPaths, hiddenFiles: p.hiddenFiles };
    });
    if (!peers.length) return;
    snapDb().then(function (db) {
      var tx = db.transaction('snap', 'readwrite');
      tx.objectStore('snap').put({ ver: VER, peers: peers, recent: lastRecent, watched: LIB_PROG, watcher: WATCHER_STATS }, 'menu');
      tx.oncomplete = function () { db.close(); };
      tx.onerror = function () { db.close(); send('snap', 'save failed: ' + tx.error, 0); };
    });
  }
  var bootDone = false;
  function finishBoot(added, recent) {
    if (bootDone) return; bootDone = true;
    setRecent(recent);
    applyLibraryItems(added);   // sets RECENTLY_ADDED + LIB + DOWNLOADING (and the tab)
    if (RECENTLY_ADDED.length) { CATALOG = RECENTLY_ADDED; catalogLabel = 'Recently added'; }
    else if (SERVER_RECENT.length) { CATALOG = dedupeCatalog(SERVER_RECENT); catalogLabel = 'Recently watched'; }
    else { CATALOG = DEMO; catalogLabel = 'Sample library'; }
    blog('load', 'browse recent ' + SERVER_RECENT.length + ', added ' + RECENTLY_ADDED.length + ', dl ' + DOWNLOADING.length);
    if (B.view === 'home') renderHome();
    perfBoot('shown');
    fetchScores(LIB); fetchCerts(LIB); // series-keyed + cached, so home rows read the same badges
    indexedDB.deleteDatabase('upcast-art');   // the art cache of older receivers, tens of MB nothing reads now
    later(prepLibrary);
    refreshBrowse(false); // what changed since the saved menu, or the servers it was not drawn from
  }

  // ---- tick ----------------------------------------------------------------
  var tick = safe('tick', function () {
    wireVideo(); var v = videoEl(); if (v) videoChecks(v);
    styleSubtitles();
    syncMedia();
    reportProgress(false);   // beacon the receiver's own playhead (real cast only)
    updateScreens();
    if (UI.ctlOn && ctlEl && ctlEl.classList.contains('on')) ctlUpdate();
  });

  // ---- hls.js takeover of the frozen CAF/MPL HLS player --------------------
  // The Videostream CAF receiver's default MPL HLS engine hard-freezes on some
  // HLS streams (Google issuetracker 139175785: the same stream plays fine under
  // hls.js). We inject AFTER the receiver has start()ed, so we cannot set
  // skipPlayersLoad to keep MPL out. Instead we let MPL try, capture the stream
  // URL from the LOAD, and if the media element has NOT reached a healthy state a
  // few seconds later (the freeze), we take the SAME element over with hls.js
  // (the engine the preview already uses). CAF's PlayerManager keeps owning the
  // element, so play/pause/seek + MEDIA_STATUS keep flowing. Strictly additive:
  // no CAF present means a no-op (the mock), and a false trigger is harmless
  // because hls.js plays the stream fine either way. The hls instance lives on a
  // window global so a hot-swap never stops an in-flight video.
  var TAKEOVER_GRACE = 4000;
  var toUrl = null, toTimer = null, toActive = false, toInstalled = false, toPM = null, toLOAD = null;
  function castPM() {
    try { if (window.cast && cast.framework && cast.framework.CastReceiverContext) return cast.framework.CastReceiverContext.getInstance().getPlayerManager(); } catch (e) {}
    return null;
  }
  function castMediaEl() {
    var v = videoEl(); if (v) return v;
    try { var p = document.getElementById('player'); if (p && p.shadowRoot) { var s = p.shadowRoot.querySelector('video'); if (s) return s; } } catch (e) {}
    return null;
  }
  // ---- progress reporting: the receiver (client) is the source of truth ----
  // The patch beacons the real playhead to /set-progress on a live cast, so the
  // server never derives progress from the ffmpeg/transcode position. A client
  // that disconnects just stops beaconing - it can never be advanced or marked
  // finished for footage the viewer never watched. Real cast ONLY: the
  // mock/APK harness reports its own <video> (reportServerProgress) and swallows
  // Image beacons, and getMediaInformation() is CAF-only, so this no-ops there.
  // mediaId + offset + duration come from the LOAD's customData, so the report is
  // the ABSOLUTE media position and stays correct across a server-driven
  // auto-advance (the customData carries the new episode's mediaId).
  function cafMediaId() {
    try { var pm = castPM(); if (!pm || !pm.getMediaInformation) return ''; var mi = pm.getMediaInformation(); var cd = mi && mi.customData; return (cd && typeof cd.mediaId === 'string') ? cd.mediaId : ''; } catch (e) { return ''; }
  }
  function reportProgress(force) {
    if (MOCK) return;
    var v = castMediaEl(); if (!v) return;
    var id = cafMediaId() || pickId;
    if (!id || !isRealPath(id)) return;
    var cd = {};
    try { var pm = castPM(); var mi = pm && pm.getMediaInformation && pm.getMediaInformation(); cd = (mi && mi.customData) || {}; } catch (e) {}
    var off = (typeof cd.offset === 'number') ? cd.offset : 0;
    var dur = (typeof cd.duration === 'number' && cd.duration > 0) ? cd.duration : v.duration;
    var sec = (v.currentTime || 0) + off;
    if (!(dur > 0) || !isFinite(dur) || isNaN(sec) || sec < 0) return;
    if (!force && (v.paused || v.ended)) return;      // only while actually playing
    var now = Date.now();
    if (!force && now - lastProgAt < 5000) return;     // ~5s cadence, like the PWA/APK
    lastProgAt = now;
    act('/set-progress?mediaId=' + encodeURIComponent(id) + '&seconds=' + sec.toFixed(1) + '&duration=' + dur.toFixed(1));
  }
  // Suppress the platform's native video controls so ONLY our overlay shows: drop the
  // <video controls> attribute (the browser's own bar). CAF's default control bar, if
  // any, lives in the player shadow root; its exact markup is captured in the debug
  // bundle (caf.shadow) so it can be hidden precisely from a real-TV capture.
  function hideNativeUI() {
    try { var v = castMediaEl(); if (v && (v.controls || v.hasAttribute('controls'))) { v.controls = false; v.removeAttribute('controls'); } } catch (e) {}
  }
  function isHlsUrl(u) { return typeof u === 'string' && /\.m3u8(\?|$)/i.test(u); }
  function toDestroy() { try { if (window.__upcastTakeoverHls) window.__upcastTakeoverHls.destroy(); } catch (e) {} window.__upcastTakeoverHls = null; }
  function armTakeover(url) {
    toDestroy(); toActive = false; toUrl = url;
    if (toTimer) { clearTimeout(toTimer); toTimer = null; }
    send('takeover', 'armed ' + fileBase(('' + url).split('?')[0]), 800);
    toTimer = setTimeout(function () {
      toTimer = null;
      var v = castMediaEl();
      if (!v) { send('takeover', 'no-media-el', 800); return; }
      if (v.readyState >= 3 && !v.error) { send('takeover', 'mpl-ok ready=' + v.readyState, 800); return; } // MPL played it: leave alone
      doTakeover(v, toUrl);
    }, TAKEOVER_GRACE);
  }
  function doTakeover(v, url) {
    if (toActive || !isHlsUrl(url) || !v) return;
    toActive = true;
    send('takeover', 'ENGAGING ready=' + v.readyState + (v.error ? (' err=' + v.error.code) : '') + ' ' + fileBase(('' + url).split('?')[0]), 0);
    loadHlsLib().then(function (Hls) {
      if (!toActive) return;
      if (!Hls || !Hls.isSupported()) { send('takeover', 'no-hlsjs', 0); toActive = false; return; }
      toDestroy();
      // Same buffer config as the APK host engine (mock-receiver.html playHls): evict the
      // back-buffer (hls.js defaults backBufferLength to Infinity, which fills the MSE quota and
      // stalls forward appends on a VOD) and read ~2 min ahead. See that file for the rationale.
      var hls = window.__upcastTakeoverHls = new Hls({ enableWorker: true, backBufferLength: 30, maxBufferLength: 120, maxMaxBufferLength: 120 });
      hls.on(Hls.Events.ERROR, function (e, d) { if (d && d.fatal) send('takeover', 'hls-error ' + ((d && d.details) || '') + ' ' + ((d && d.type) || ''), 0); });
      hls.on(Hls.Events.MEDIA_ATTACHED, function () { hls.loadSource(url); });
      hls.on(Hls.Events.MANIFEST_PARSED, function () { send('takeover', 'manifest-parsed, playing', 0); var pp = v.play(); if (pp && pp.then) pp.catch(function () {}); try { if (toPM && toPM.broadcastStatus) toPM.broadcastStatus(true); } catch (e) {} });
      hls.attachMedia(v);
    });
  }
  function installCastTakeover() {
    if (toInstalled) return;
    var pm = castPM();
    if (!pm) { send('takeover', 'no-caf (mock/non-CAF): staying out of playback', 0); return; }
    toPM = pm; toInstalled = true;
    try {
      toLOAD = cast.framework.messages.MessageType.LOAD;
      pm.setMessageInterceptor(toLOAD, function (req) {
        try { var u = req && req.media && (req.media.contentUrl || req.media.contentId); if (isHlsUrl(u)) armTakeover(u); } catch (e) {}
        return req; // non-invasive: MPL still loads; we only step in if it freezes
      });
      send('takeover', 'installed (LOAD interceptor, grace ' + TAKEOVER_GRACE + 'ms)', 0);
    } catch (e) { send('takeover', 'install-fail ' + ((e && e.message) || e), 0); toInstalled = false; }
  }
  function teardownTakeover() {
    if (toTimer) { clearTimeout(toTimer); toTimer = null; }
    try { if (toPM && toLOAD != null) toPM.setMessageInterceptor(toLOAD, null); } catch (e) {}
    toActive = false; toInstalled = false; toPM = null;
    // An actively-playing window.__upcastTakeoverHls is LEFT running so a hot-swap
    // does not stop the current video; the next mount's takeover destroys it.
  }

  // Teardown removes EVERY patch node + listener + the interval, so the next
  // deployed version hot-swaps into a clean slate (no duplicate overlays, one
  // keydown handler). Registered before boot so a mid-boot swap is still clean.
  window.__upcastPatchTeardown = function () {
    try {
      cancelPreview(true); warmStop();
      if (tickInt) { clearInterval(tickInt); tickInt = null; }
      if (clockInt) { clearInterval(clockInt); clockInt = null; }
      if (patchPollInt) { clearInterval(patchPollInt); patchPollInt = null; }
      if (browseRefreshInt) { clearInterval(browseRefreshInt); browseRefreshInt = null; }
      teardownTakeover();
      document.removeEventListener('keydown', keyHandler, true);
      perfFlush(); if (perfObs) { perfObs.disconnect(); perfObs = null; } if (perfFrames) { perfFrames.disconnect(); perfFrames = null; }
      window.removeEventListener('blur', stopOnBlur);
      window.removeEventListener('resize', onResize);
      document.removeEventListener('visibilitychange', onVisibility);
      window.removeEventListener('error', errHandler, true);
      window.removeEventListener('unhandledrejection', rejHandler);
      NODES.forEach(function (n) { try { if (n && n.parentNode) n.parentNode.removeChild(n); } catch (e) {} });
      NODES = [];
      window.__upcastPatchMounted = null;
      window.__upcastPatchLoaded = false;
      window.__upcastPatchTeardown = null;
    } catch (e) {}
  };
  // AUTO-REFRESH during idle browse. The patch is loaded once (the LOAD-title
  // bootstrap) and never re-fetched, so a redeployed patch otherwise only reaches
  // the TV on the next cast. Poll a tiny self-acting version script: a SCRIPT load
  // works cross-origin on the real receiver where a fetch is mixed-content blocked
  // (https CDN page -> http LAN). That script injects the full patch ONLY when the
  // server's version differs from the LIVE mounted one; the version-aware mount
  // then tears this instance down and mounts the new one. Idle-only: never hot-swap
  // mid-playback (playerActive gates it), so a live cast is untouched.
  var patchPollBusy = false;
  function pollPatchVersion() {
    try {
      if (patchPollBusy || playerActive()) return;
      patchPollBusy = true;
      var s = document.createElement('script');
      s.src = BASE + '/receiver-patch-version.js?_=' + Date.now();
      s.onload = s.onerror = function () { patchPollBusy = false; try { if (s.parentNode) s.parentNode.removeChild(s); } catch (e) {} };
      (document.head || document.documentElement).appendChild(s);
    } catch (e) { patchPollBusy = false; }
  }
  try {
    // TV DIAGNOSTIC (temporary): a distinct env beacon FIRST, so it lands even if
    // a later boot step throws, and it identifies the ACTUAL receiver (ua, real
    // viewport, dpr, CSS feature support) - the "cards do not move on the real TV"
    // report needs to know it is the current patch on the device, not a stale one.
    try { send('env', 'v' + (VER || '?') + ' ua=' + navigator.userAgent + ' vp=' + window.innerWidth + 'x' + window.innerHeight + ' dpr=' + (window.devicePixelRatio || 1) + ' insetOK=' + !!(window.CSS && CSS.supports && CSS.supports('inset', '0px')) + ' flexgapOK=' + !!(window.CSS && CSS.supports && CSS.supports('gap', '1px')), 0); } catch (e) {}
    browse(); bootBrowse(); installCastTakeover();
    tick(); tickInt = setInterval(tick, 1000);
    patchPollInt = setInterval(pollPatchVersion, 90000); // auto-refresh a stale patch while idle (was 30s: poll the server less, user)
    browseRefreshInt = setInterval(function () { if (B.shown && !playerActive() && !document.hidden) refreshBrowse(false); }, 60000); // skip while backgrounded; onVisibility force-refreshes on return // keep recently-added / library / downloading fresh (was 20s: poll less; a re-render still only happens when the signature changes, and readiness is throttled 5min server-side)
    send('info', 'patch v' + (VER || '?') + ' mounted (browse + controls, one codebase) | ua=' + navigator.userAgent, 0);
    // no boot pill: it fired on every mount + idle auto-refresh, for no user value
  } catch (e) { send('boot-error', (e && e.stack) || ('' + e), 0); }

  // ---- browse CSS (injected) ----------------------------------------------
  function BROWSE_CSS() {
    return [
      '#upcast-browse{position:fixed;inset:0;z-index:99990;background:radial-gradient(130% 120% at 70% 8%,#141826 0%,#07080c 62%);font-family:' + FONT + ';color:#f2f4fa;opacity:0;visibility:hidden;transition:opacity .3s;overflow:hidden;',
      '--glide:.18s cubic-bezier(.22,.61,.36,1);--accent:#ff7a18;--accent2:#ffb347;--accent-soft:rgba(255,122,24,.16);--muted:#9aa1b0;--ink:#f2f4fa;--mono:ui-monospace,Menlo,Consolas,monospace;--ui:' + FONT + ';}',
      '#upcast-browse.on{opacity:1;visibility:visible;}',
      '#upcast-browse *{box-sizing:border-box;}',
      // content-visibility:hidden on an INACTIVE view skips its layout + paint entirely (not just
      // visibility:hidden, which still lays the subtree out every frame). So a heavy view - a big
      // Home, a long library grid, a full episode list - costs nothing while another view is up,
      // which is what kept Settings (and every switch) slow. State is preserved (unlike display:none),
      // so scroll position and built cards survive; the .active rule below flips it back on.
      '#upcast-browse .ub-view{position:absolute;inset:0;opacity:0;visibility:hidden;content-visibility:hidden;display:flex;flex-direction:column;padding:2.4vh 2.6vw;}',
      '#upcast-browse .ub-view.active{opacity:1;visibility:visible;content-visibility:visible;transition:opacity .16s ease;}',
      // What moves with every press animates by transform alone, which the TV's compositor runs by
      // itself. Colours, outlines and shadows change at once: animating them (as they did) repaints
      // the page about ten times per press, and a TV has no time for that. Everything one press moves
      // (the card, its rail, the page) glides for the same time, --glide: each glide wakes the page
      // about four times as it starts and again as it ends, so ones that end apart cost twice.
      '.browse-head{display:flex;align-items:center;gap:20px;padding:38px 60px 10px;flex:none;}',
      '.browse-head .wm-logo{height:40px;width:40px;border-radius:10px;flex:none;object-fit:contain;}',
      '.browse-head .brand{display:flex;align-items:center;gap:13px;}',
      '.browse-head .brand .wm{font:800 27px/1 ' + FONT + ';letter-spacing:.4px;background:linear-gradient(90deg,#ff7a18,#ffb347);-webkit-background-clip:text;background-clip:text;color:transparent;}',
      '.browse-head .spacer{flex:1;}',
      '.browse-head .clock{font:600 20px/1 var(--mono);color:#9aa1b0;font-variant-numeric:tabular-nums;}',
      '.nav{display:flex;gap:4px;margin-left:10px;}',
      '.nav .nav-item{font:700 18px/1 ' + FONT + ';color:#9aa1b0;padding:8px 16px;border-radius:10px;cursor:pointer;transition:transform .16s ease;}',
      '.nav .nav-item[hidden]{display:none;}',
      '.nav .nav-item.sel{color:#ffb347;}',
      '.nav .nav-item.focus{background:#fff;color:#161616;transform:translateY(-1px);}',
      '#home-scroll,#lib-scroll,#ep-scroll{position:relative;flex:1;overflow:hidden;}',
      // The fade at the foot of a scrolling list: a gradient over it. A mask did it before, which
      // makes the TV draw the whole list to a separate surface on every frame of a scroll.
      '#home-scroll::after,#lib-scroll::after,#ep-scroll::after{content:"";position:absolute;left:0;right:0;bottom:0;height:10%;z-index:90;pointer-events:none;background:linear-gradient(to bottom,rgba(7,8,12,0),#07080c);}',
      '#home-rows{position:relative;padding-top:26px;will-change:transform;transition:transform var(--glide);}',
      '.row{position:absolute;left:0;right:0;padding-left:60px;}',
      '#home-hero{position:relative;width:100%;overflow:hidden;margin:0;}',
      '#home-hero .hh-bg{position:absolute;inset:0;background:#05060a right center/cover no-repeat;}',
      '#home-hero .hh-scrim{position:absolute;inset:0;background:linear-gradient(to right,rgba(5,6,10,.97) 0%,rgba(5,6,10,.86) 28%,rgba(5,6,10,.4) 62%,rgba(5,6,10,.08) 100%),linear-gradient(to top,#05060a 2%,rgba(5,6,10,.35) 26%,rgba(5,6,10,0) 55%);}',
      '#home-hero .hh-info{position:absolute;left:60px;bottom:38px;max-width:620px;display:flex;flex-direction:column;gap:12px;}',
      '#home-hero .hh-eyebrow{font:800 14px/1 ' + FONT + ';letter-spacing:3px;text-transform:uppercase;color:#e9edf5;opacity:.82;}',
      '#home-hero .hh-eyebrow:empty{display:none;}',
      '#home-hero .hh-title{font:800 46px/1.03 ' + FONT + ';text-shadow:0 2px 16px rgba(0,0,0,.72);}',
      '#home-hero .hh-meta{display:flex;align-items:center;gap:12px;font:700 16px/1 ' + FONT + ';color:#c7ccd8;flex-wrap:wrap;}',
      '#home-hero .hh-meta .dt-tag{color:#c7ccd8;}',
      '#home-hero .hh-meta .dt-badge{font:800 12px/1 ' + FONT + ';letter-spacing:.5px;padding:4px 7px;border-radius:5px;border:1px solid rgba(255,255,255,.5);color:#eef1f7;}',
      '#home-hero .hh-meta .dt-cert{font:800 12px/1 ' + FONT + ';padding:4px 8px;border-radius:5px;border:1px solid rgba(255,255,255,.42);color:#dfe3ec;}',
      '#home-hero .hh-meta .dt-cert.kids{border-color:rgba(84,209,140,.6);color:#8fe6b3;}',
      '#home-hero .hh-meta .dt-score{display:flex;align-items:center;gap:5px;color:#ffcf5c;font-weight:800;}',
      '#home-hero .hh-desc{font:500 16px/1.42 ' + FONT + ';color:#d3d7e0;max-width:560px;text-shadow:0 1px 8px rgba(0,0,0,.6);display:-webkit-box;-webkit-line-clamp:2;-webkit-box-orient:vertical;overflow:hidden;}',
      '#home-hero .hh-desc:empty{display:none;}',
      '#home-hero .hh-actions{display:flex;gap:12px;margin-top:6px;}',
      '#home-hero .hh-btn{display:flex;align-items:center;gap:10px;height:46px;padding:0 26px;border-radius:8px;background:rgba(109,115,130,.5);color:#fff;font:700 18px/1 ' + FONT + ';cursor:pointer;transition:transform .12s ease;}',
      '#home-hero .hh-btn.focus{background:#fff;color:#161616;transform:translateY(-1px);box-shadow:0 10px 26px rgba(0,0,0,.5);}',
      '#home-hero .hh-btn .ic{font-size:16px;}',
      '#home-hero .hh-dots{position:absolute;right:60px;bottom:40px;display:flex;gap:8px;}',
      '#home-hero .hh-dot{width:8px;height:8px;border-radius:50%;background:rgba(255,255,255,.32);transition:background .2s;}',
      '#home-hero .hh-dot.on{background:#ffb347;}',
      '.row .row-title{font:700 19px/1 ' + FONT + ';color:#d7dbe6;margin:0 0 13px 2px;letter-spacing:.2px;}',
      '.row .row-title .cw{color:#ffb347;}',
      '.rail{position:relative;transition:transform var(--glide);will-change:transform;}',
      '.card{position:absolute;width:158px;cursor:pointer;contain:layout style;transition:transform var(--glide);}',
      '.card .thumb{position:relative;width:158px;height:237px;border-radius:12px;overflow:hidden;background:#1b1f2b;outline:2px solid transparent;}',
      '.card .thumb .ph{position:absolute;inset:0;background:center/cover no-repeat;}',
      'img.art{position:absolute;inset:0;width:100%;height:100%;object-fit:cover;}',
      'img.art:not([src]){visibility:hidden;}',   // no picture (yet): the colour behind it shows, not the browser's empty-image outline
      '.card .thumb .play{position:absolute;inset:0;z-index:3;display:flex;align-items:center;justify-content:center;font-size:34px;color:rgba(255,255,255,.92);opacity:0;text-shadow:0 2px 10px rgba(0,0,0,.6);}',
      '.card .thumb .watched{position:absolute;bottom:9px;right:9px;z-index:3;width:26px;height:26px;border-radius:50%;background:rgba(84,209,140,.96);color:#04120a;display:flex;align-items:center;justify-content:center;font:800 15px/1 ' + FONT + ';box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.card .thumb .pbar{position:absolute;left:0;right:0;bottom:0;z-index:3;height:5px;background:rgba(0,0,0,.5);}',
      '.card .thumb .pbar i{display:block;height:100%;background:linear-gradient(90deg,#ff7a18,#ffb347);}',
      '.card .thumb .score{position:absolute;top:8px;left:8px;z-index:3;display:flex;align-items:center;gap:4px;padding:4px 9px;border-radius:8px;background:rgba(8,10,14,.82);font:800 14px/1 ' + FONT + ';color:#fff;box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.card .thumb .bkbadge,.ec-thumb .bkbadge{position:absolute;left:8px;bottom:8px;z-index:3;display:flex;align-items:center;gap:4px;padding:4px 8px;border-radius:8px;background:rgba(214,48,49,.95);color:#fff;font:800 12px/1 ' + FONT + ';box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.lr-thumb .bkbadge{position:absolute;left:3px;bottom:3px;z-index:3;padding:2px 5px;border-radius:6px;background:rgba(214,48,49,.95);color:#fff;font:800 10px/1 ' + FONT + ';}',
      '.card .thumb .dlbadge{position:absolute;left:8px;bottom:8px;z-index:3;display:flex;align-items:center;gap:3px;padding:4px 8px;border-radius:8px;background:rgba(255,138,0,.94);color:#160a02;font:800 12px/1 ' + FONT + ';box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.card .thumb .score .st{color:#ffcf5c;font-size:13px;}',
      '.card .thumb .certb{position:absolute;top:8px;right:8px;z-index:3;font:800 12px/1 ' + FONT + ';letter-spacing:.3px;padding:5px 8px;border-radius:8px;background:rgba(8,10,14,.82);border:1px solid rgba(255,255,255,.42);color:#eef1f7;box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.card .thumb .certb.kids{border-color:rgba(84,209,140,.7);color:#8fe6b3;}',
      '.card .cap{margin-top:10px;height:38px;}',
      '.card .cap .t{font:600 15px/19px ' + FONT + ';color:#eef1f7;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.card .cap .s{margin-top:3px;font:500 13px/16px ' + FONT + ';color:#9aa1b0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.card.focus{z-index:2;transform:translateY(-6px) scale(1.045);}',
      '.card.focus .thumb{outline-color:#ff7a18;box-shadow:0 14px 34px rgba(0,0,0,.6),0 0 0 4px rgba(255,122,24,.16);}',
      '.card.focus .thumb .play{opacity:1;}',
      '.rail-ep .card{width:246px;}',
      '.rail-ep .ec-thumb{height:138px;}',
      '.rail-ep .card.focus{transform:translateY(-4px);}',
      '.rail-ep .card.focus .ec-thumb{outline-color:#fff;box-shadow:0 14px 34px rgba(0,0,0,.62);}',
      '.rail-ep .card.focus .ec-thumb .ec-play{opacity:1;}',
      '.rail-ep .card .cap{margin-top:8px;}',
      '.rail-ep .card .cap .t{font-size:14px;}',
      '#home-empty{margin:40px 62px;color:#9aa1b0;font:500 16px/1.5 ' + FONT + ';max-width:640px;}',
      '#library-view{}',
      '.lib-cats{display:flex;gap:10px;align-items:center;padding:2px 60px 6px;flex:none;}',
      '.lib-cat{font:700 15px/1 ' + FONT + ';color:#9aa1b0;padding:8px 16px;border-radius:999px;cursor:pointer;background:rgba(255,255,255,.06);transition:transform .16s ease;}',
      '.lib-cat.sel{color:#161616;background:#cfd3dc;}',
      '.lib-cat.focus{color:#161616;background:#fff;transform:translateY(-1px);box-shadow:0 8px 22px rgba(0,0,0,.45);}',
      '#lib-pad{display:flex;gap:34px;align-items:center;padding:2px 60px 4px;flex:none;}',
      '.pad-keys{display:grid;grid-template-columns:repeat(13,58px);gap:6px;}',
      '.pad-key{font:700 19px/40px ' + FONT + ';text-align:center;color:#cfd3dc;border-radius:10px;cursor:pointer;background:rgba(255,255,255,.06);}',
      '.pad-key.word{font-size:13px;}',
      '.pad-key.focus{color:#161616;background:#fff;}',
      '.pad-q{flex:1;min-width:0;font:700 30px/1.2 ' + FONT + ';color:#fff;overflow-wrap:anywhere;max-height:108px;overflow:hidden;}',
      '.pad-q.empty{color:#5f6675;}',
      '#lib-grid.list{max-width:980px;}',
      '.lib-row{position:absolute;right:0;display:flex;align-items:center;gap:15px;height:81px;padding:6px 15px;border-radius:12px;background:rgba(255,255,255,.035);outline:2px solid transparent;}',
      '.lib-row.focus{background:rgba(255,255,255,.11);outline-color:rgba(255,122,24,.55);}',
      '.lr-thumb{position:relative;flex:none;width:46px;height:69px;border-radius:7px;overflow:hidden;background:#1b1f2b;box-shadow:0 4px 11px rgba(0,0,0,.42);}',
      '.lr-thumb .ph{position:absolute;inset:0;background:center/cover no-repeat;}',
      '.lr-thumb .cpv{position:absolute;inset:0;z-index:2;width:100%;height:100%;object-fit:cover;background:transparent;display:none;}',
      '.lib-row.previewing .lr-thumb .cpv.on{display:block;}',
      '.lr-thumb .cpv-spin{position:absolute;left:50%;top:50%;width:20px;height:20px;margin:-10px;z-index:4;border:2px solid rgba(255,255,255,.25);border-top-color:#ffb347;border-radius:50%;animation:ucspin 1s linear infinite;}',
      '.lib-row.previewing .lr-thumb.playing .cpv-spin{opacity:0;animation:none;}',
      '.lr-thumb .watched{position:absolute;bottom:4px;right:4px;z-index:3;width:20px;height:20px;border-radius:50%;background:rgba(84,209,140,.96);color:#04120a;display:flex;align-items:center;justify-content:center;font:800 12px/1 ' + FONT + ';}',
      '.lr-thumb .dlbadge{position:absolute;left:3px;bottom:3px;z-index:3;padding:2px 5px;border-radius:6px;background:rgba(255,138,0,.94);color:#160a02;font:800 10px/1 ' + FONT + ';}',
      '.lr-body{flex:1;min-width:0;display:flex;flex-direction:column;gap:5px;}',
      '.lr-title{font:700 20px/1.2 ' + FONT + ';color:#f4f6fb;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.lib-row.focus .lr-title{color:#fff;}',
      '.lr-sub{font:500 15px/1.2 ' + FONT + ';color:#9aa1b0;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.lr-bar{height:5px;border-radius:3px;background:rgba(255,255,255,.16);overflow:hidden;max-width:320px;margin-top:3px;}',
      '.lr-bar i{display:block;height:100%;background:linear-gradient(90deg,#ff7a18,#ffb347);}',
      '.lr-meta,.lr-marks{flex:none;display:flex;align-items:center;gap:12px;}',
      '.lr-seen:empty{display:none;}',
      '.lr-meta .score{display:inline-flex;align-items:center;gap:4px;padding:4px 9px;border-radius:8px;background:rgba(8,10,14,.82);font:800 14px/1 ' + FONT + ';color:#fff;}',
      '.lr-meta .score .st{color:#ffcf5c;font-size:13px;}',
      '.lr-meta .certb{display:inline-flex;font:800 12px/1 ' + FONT + ';letter-spacing:.3px;padding:5px 8px;border-radius:7px;background:rgba(8,10,14,.82);border:1px solid rgba(255,255,255,.4);color:#eef1f7;}',
      '.lr-meta .certb.kids{border-color:rgba(84,209,140,.7);color:#8fe6b3;}',
      '.lr-go{color:#5b6272;font-size:23px;}',
      '.lr-go-eps{font-size:27px;line-height:1;}',                                   // series drill-in chevron (thinner glyph, sized to match the play triangle)
      '.lr-thumb.stacked{box-shadow:0 4px 11px rgba(0,0,0,.42),5px -4px 0 -1px #333c4d,9px -8px 0 -3px #262d3b;}', // stacked-poster edge = a series
      '.lr-sub.eps{color:#aab2c2;}',                                                 // episode-count subtitle: a hair brighter than a movie year',
      '.lib-row.focus .lr-go{color:#ffb347;}',
      '#lib-scroll .lib-count{padding:20px 2px 2px;font:600 14px/1 ' + FONT + ';color:#9aa1b0;}',
      '#lib-scroll{padding:0 60px 44px;}',
      '#lib-body{will-change:transform;transition:transform var(--glide);}',
      '#lib-grid{position:relative;margin-top:12px;}',
      '#lib-grid .card{width:190px;}',
      '#lib-grid .card .thumb{width:190px;height:285px;}',
      '#lib-grid .card .cap .t{font-size:16px;}',
      '#lib-grid .card.focus{transform:translateY(-10px) scale(1.08);}',
      '#lib-grid .card.focus .thumb{box-shadow:0 22px 46px rgba(0,0,0,.65),0 0 0 4px rgba(255,122,24,.16);}',
      '.lib-empty{color:#9aa1b0;padding:24px 4px;font:500 15px/1.5 ' + FONT + ';max-width:640px;}',
      // Settings tab.
      '#set-scroll{flex:1;overflow:hidden;padding:6px 60px 44px;-webkit-mask-image:linear-gradient(to bottom,#000 0,#000 92%,transparent);mask-image:linear-gradient(to bottom,#000 0,#000 92%,transparent);}',
      '#set-content{position:relative;transition:transform .3s cubic-bezier(.22,.61,.36,1);}',
      '#set-title{font:800 27px/1 ' + FONT + ';color:#f2f4fa;padding:12px 0 20px 2px;}',
      '#set-list{display:flex;flex-direction:column;gap:14px;max-width:960px;}',
      '.set-row{display:flex;align-items:center;justify-content:space-between;gap:28px;padding:18px 24px;border-radius:16px;background:rgba(255,255,255,.045);border:1px solid rgba(255,255,255,.07);transition:transform .15s;}',
      '.set-row.focus{background:#fff;border-color:#fff;transform:translateX(5px);box-shadow:0 12px 34px rgba(0,0,0,.55);}',
      '.set-main{min-width:0;}',
      '.set-label{font:700 21px/1.2 ' + FONT + ';color:#f2f4fa;}',
      '.set-row.focus .set-label{color:#161616;}',
      '.set-hint{margin-top:6px;font:500 14px/1.35 ' + FONT + ';color:#9aa1b0;max-width:560px;}',
      '.set-row.focus .set-hint{color:#4a4a4a;}',
      '.set-value{flex:none;display:flex;align-items:center;gap:14px;font:800 18px/1 ' + FONT + ';color:#ffb347;}',
      '.set-row.focus .set-value{color:#c2410c;}',
      '.set-arr{opacity:.45;font-size:15px;}',
      '.set-row.focus .set-arr{opacity:.85;}',
      '.set-cur{min-width:150px;text-align:center;}',
      '.set-info{opacity:.92;}',
      '.set-info .set-value{color:#9aa1b0;font:600 14px/1 var(--mono);}',
      '.set-versions{max-width:960px;margin:2px 0 6px;padding:16px 22px;border-radius:16px;background:rgba(255,255,255,.03);border:1px solid rgba(255,255,255,.06);display:flex;flex-direction:column;gap:8px;}',
      '.set-vrow{display:flex;align-items:baseline;gap:16px;font:600 16px/1.3 ' + FONT + ';}',
      '.set-vk{flex:none;width:130px;color:#9aa1b0;}',
      '.set-vv{color:#eef1f7;font-weight:800;font-family:var(--mono);}',
      '.set-va{margin-left:auto;color:#ffb347;font:700 14px/1 ' + FONT + ';}',
      '.set-va.warn{color:#ff5a4d;}',
      '.set-vwarn{background:rgba(255,90,77,.09);margin-top:2px;padding:7px 10px;border-radius:8px;}',
      '.set-vwarn .set-vk{color:#ff8a7a;}',
      '.set-go{flex:none;font:800 14px/1 ' + FONT + ';letter-spacing:.5px;color:#ffb347;background:rgba(255,179,71,.14);padding:8px 14px;border-radius:9px;}',
      '.set-row.focus .set-go{color:#160a00;background:#ffb347;}',
      '.set-cur{flex:none;font:800 16px/1 ' + FONT + ';color:#ffb347;background:rgba(255,179,71,.14);padding:8px 16px;border-radius:9px;}',
      '.set-row.focus .set-cur{color:#160a00;background:#ffb347;}',
      '.set-qr{position:fixed;top:0;right:0;bottom:0;left:0;z-index:100060;display:flex;align-items:center;justify-content:center;background:rgba(4,6,10,.74);}',
      '.set-qr[hidden]{display:none;}',
      '.set-qr-card{display:flex;flex-direction:column;align-items:center;gap:12px;padding:30px 34px;border-radius:20px;background:#12151c;border:1px solid rgba(255,255,255,.12);box-shadow:0 24px 70px rgba(0,0,0,.6);}',
      '.set-qr-h{font:800 24px/1 ' + FONT + ';color:#fff;}',
      '.set-qr-id{font:700 13px/1 monospace;color:#8b93a7;}',
      '.set-qr-img{width:300px;height:300px;image-rendering:pixelated;background:#fff;padding:12px;border-radius:14px;box-shadow:0 12px 34px rgba(0,0,0,.5);}',
      '.set-qr-cap{font:600 15px/1.4 ' + FONT + ';color:#d7dbe6;text-align:center;max-width:360px;}',
      '.set-qr-x{font:600 14px/1 ' + FONT + ';color:rgba(255,255,255,.55);}',
      '.set-apk-dl{display:inline-flex;align-items:center;gap:10px;padding:13px 30px;border-radius:11px;background:#ffb347;color:#160a00;font:800 18px/1 ' + FONT + ';cursor:pointer;box-shadow:0 8px 22px rgba(255,179,71,.28);}',
      '.set-apk-dl .ic{font-size:17px;}',
      '.set-qr-img.small{width:172px;height:172px;padding:9px;}',
      '.set-apk-alt{margin-top:6px;font:700 12px/1 ' + FONT + ';letter-spacing:1.2px;text-transform:uppercase;color:#8b93a7;}',
      '.set-qr-x b{color:#ff9a3c;}',
      // In-place wide preview: the focused CARD itself expands to a big 16:9
      // (its width is set inline in JS from the poster height), so it grows wide
      // where it sits and to the RIGHT in every view - the rail reflows its
      // neighbors, the grid tile overflows over its right neighbors + lifts -
      // instead of a floating overlay. The video fills it; a gradient +
      // title/score/cert sit over the bottom.
      '@keyframes ucspin{to{transform:rotate(360deg);}}',
      '.card.previewing{z-index:80;}',
      '.card.previewing .thumb{box-shadow:0 26px 60px rgba(0,0,0,.7),0 0 0 4px rgba(255,122,24,.35);}',
      // Hide the POSTER (the .ph gradient AND the .art image) the moment the card
      // starts previewing, restore it on teardown (the .previewing class lifecycle).
      // On the real TV the preview <video> renders to a hardware plane BEHIND the
      // page, so an opaque poster/thumb in front of it occludes the video (audio
      // plays, no picture); with the poster gone the plane shows through. On the
      // mock the video composites on top anyway, so this is a no-op there.
      '.card.previewing .thumb .ph,.card.previewing .art,.card.previewing .thumb .play,.card.previewing .thumb .bdg{opacity:0;}',
      '.card.previewing .thumb{background:transparent;}',
      '.card .thumb .cpv{position:absolute;inset:0;z-index:2;width:100%;height:100%;object-fit:cover;background:transparent;display:none;}',
      // Hide the Android WebView native <video> chrome (the big overlay play button + loading UI
      // that occasionally flashed before a clip started) on EVERY video - player, preview, intro.
      NATIVE_CTRL_CSS,   // document-scope copy (mock/APK video lives in the document; the shadow-root copy is injected by styleSubtitles)
      '.card.previewing .thumb .cpv.on{display:block;}',
      '.card .thumb .cpv-grad{position:absolute;left:0;right:0;bottom:0;height:58%;z-index:3;background:linear-gradient(to top,rgba(5,6,10,.94),rgba(5,6,10,0));opacity:0;transition:opacity .2s;}',
      '.card.previewing .thumb .cpv-grad{opacity:1;}',
      '.card .thumb .cpv-badge{position:absolute;left:11px;top:11px;z-index:5;font:800 11px/1 ' + FONT + ';letter-spacing:.5px;text-transform:uppercase;color:#160a00;background:linear-gradient(90deg,#ff7a18,#ffb347);padding:5px 9px;border-radius:6px;}',
      '.card .thumb .cpv-spin{position:absolute;left:50%;top:50%;width:36px;height:36px;margin:-18px;z-index:4;border:3px solid rgba(255,255,255,.22);border-top-color:#ffb347;border-radius:50%;animation:ucspin 1s linear infinite;opacity:.95;}',
      '.card.previewing .thumb.playing .cpv-spin{opacity:0;animation:none;}',
      '.card .thumb .cpv-info{position:absolute;left:14px;right:14px;bottom:12px;z-index:5;display:flex;align-items:center;gap:10px;}',
      '.card .thumb .cpv-info .cpv-t{font:800 19px/1.15 ' + FONT + ';color:#fff;text-shadow:0 2px 8px rgba(0,0,0,.75);white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.card .thumb .cpv-info .st{flex:none;color:#ffcf5c;font:800 15px/1 ' + FONT + ';}',
      '.card .thumb .cpv-info .cert{flex:none;font:800 12px/1 ' + FONT + ';border:1.5px solid rgba(255,255,255,.5);border-radius:4px;padding:2px 5px;color:#eef1f7;}',
      '.card .thumb .cpv-info .cert.kids{border-color:rgba(84,209,140,.7);color:#8fe6b3;}',
      '.card .thumb .cpv-info .mute{flex:none;margin-left:auto;font:700 10px/1.1 ' + FONT + ';color:#dfe3ec;background:rgba(0,0,0,.5);border-radius:5px;padding:4px 6px;}',
      '#episodes-view{background:#05060a;}',
      '#episodes-view .ep-bg{position:absolute;inset:0;background:#05060a right top/cover no-repeat;opacity:.5;}',
      '#episodes-view .ep-scrim{position:absolute;inset:0;background:linear-gradient(to bottom,rgba(5,6,10,.8) 0%,rgba(5,6,10,.58) 26%,rgba(5,6,10,.92) 70%,#05060a 100%);}',
      '#ep-head{position:relative;display:flex;flex-direction:column;gap:7px;padding:30px 60px 12px;flex:none;}',
      '#ep-head .ep-back{font:700 13px/1 ' + FONT + ';color:#ffb347;letter-spacing:.4px;}',
      '#ep-head .ep-title{font:800 34px/1 ' + FONT + ';color:#f2f4fa;text-shadow:0 2px 12px rgba(0,0,0,.6);}',
      '#ep-head .ep-meta{font:600 15px/1 ' + FONT + ';color:#c7ccd8;}',
      '#ep-head .ep-actions{display:flex;margin:12px 0 4px;}',
      '#ep-head .ep-actions:empty{display:none;}',
      '.ep-play{display:inline-flex;align-items:center;gap:12px;min-width:280px;min-height:54px;padding:0 32px;border-radius:10px;cursor:pointer;background:rgba(255,255,255,.14);border:1px solid rgba(255,255,255,.18);color:#f2f4fa;font:800 21px/1 ' + FONT + ';transition:transform .12s;}',
      '.ep-play .ic{flex:none;font-size:18px;}',
      '.ep-play.focus{background:#fff;border-color:#fff;color:#12151d;transform:translateY(-1px);box-shadow:0 12px 30px rgba(0,0,0,.5);}',
      '.ep-seasons{display:flex;gap:10px;align-items:center;margin-top:6px;flex-wrap:wrap;}',
      '.ep-seasons:empty{display:none;}',
      '.ep-chip{display:inline-flex;align-items:center;gap:8px;font:700 15px/1 ' + FONT + ';color:#c7ccd8;padding:9px 16px;border-radius:999px;background:rgba(255,255,255,.06);border:1px solid transparent;cursor:pointer;transition:transform .15s;}',
      '.ep-chip.sel{color:#0f1116;background:#cfd3dc;}',
      '.ep-chip.shuffle{background:rgba(255,179,71,.14);color:#ffb347;}',
      '.ep-chip.focus{color:#12151d;background:#fff;transform:translateY(-1px);box-shadow:0 8px 22px rgba(0,0,0,.45);}',
      '.ep-chip .i{display:inline-flex;width:18px;height:18px;color:#ffb347;}',
      '.ep-chip .i svg{width:100%;height:100%;}',
      '.ep-chip.focus .i{color:#c2410c;}',
      '#ep-scroll{padding:8px 60px 40px;}',
      '#ep-list{position:relative;will-change:transform;transition:transform var(--glide);}',
      '.ep-card{position:absolute;cursor:pointer;contain:layout style;border-radius:12px;transition:transform var(--glide);}',
      '.ep-card.focus{transform:translateY(-4px);}',
      '.ec-thumb{position:relative;width:100%;aspect-ratio:16/9;border-radius:12px;overflow:hidden;background:#1b1f2b;outline:2px solid transparent;}',
      '.ep-card.focus .ec-thumb{outline-color:#fff;box-shadow:0 16px 40px rgba(0,0,0,.62);}',
      '.ec-thumb .ph{position:absolute;inset:0;background:center/cover no-repeat;}',
      '.ec-thumb .ec-play{position:absolute;inset:0;display:flex;align-items:center;justify-content:center;font-size:40px;color:rgba(255,255,255,.95);opacity:0;text-shadow:0 2px 12px rgba(0,0,0,.7);}',
      '.ep-card.focus .ec-thumb .ec-play{opacity:1;}',
      '.ec-thumb .watched{position:absolute;top:8px;right:8px;z-index:3;width:26px;height:26px;border-radius:50%;background:rgba(84,209,140,.96);color:#04120a;display:flex;align-items:center;justify-content:center;font:800 15px/1 ' + FONT + ';}',
      '.ec-thumb .nowbadge{position:absolute;left:8px;top:8px;z-index:3;font:800 11px/1 ' + FONT + ';letter-spacing:.4px;text-transform:uppercase;color:#160a00;background:linear-gradient(90deg,#ff7a18,#ffb347);padding:5px 8px;border-radius:5px;}',
      '.ec-thumb .pbar{position:absolute;left:0;right:0;bottom:0;z-index:3;height:5px;background:rgba(0,0,0,.5);}',
      '.ec-thumb .pbar i{display:block;height:100%;background:linear-gradient(90deg,#ff7a18,#ffb347);}',
      '.ec-thumb .dlbadge{position:absolute;left:8px;bottom:8px;z-index:3;display:flex;align-items:center;gap:3px;padding:4px 8px;border-radius:8px;background:rgba(255,138,0,.94);color:#160a02;font:800 12px/1 ' + FONT + ';box-shadow:0 2px 8px rgba(0,0,0,.5);}',
      '.ec-body{padding:11px 4px 0;}',
      '.ec-num{font:800 12px/1 var(--mono);letter-spacing:.4px;color:#ffb347;text-transform:uppercase;}',
      '.ec-title{margin-top:5px;font:700 18px/1.2 ' + FONT + ';color:#f2f4fa;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.ec-desc{margin-top:6px;font:500 14px/1.42 ' + FONT + ';color:#9aa1b0;display:-webkit-box;-webkit-line-clamp:3;-webkit-box-orient:vertical;overflow:hidden;}',
      '#ep-list.list{max-width:1080px;}',
      '.ep-lrow{position:absolute;right:0;display:flex;align-items:center;gap:18px;height:103px;padding:9px 12px;border-radius:12px;cursor:pointer;background:rgba(255,255,255,.03);outline:2px solid transparent;}',
      '.ep-lrow.focus{background:rgba(255,255,255,.11);outline-color:rgba(255,122,24,.55);}',
      '.ep-lrow .ec-thumb{flex:none;width:150px;height:85px;}',
      '.ep-lrow.focus .ec-thumb{outline-color:#fff;}',
      '.ep-lrow .ec-thumb .ec-play{font-size:26px;}',
      '.ep-lrow .ec-body{flex:1;min-width:0;padding:0;}',
      '.ep-lrow .ec-title{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;}',
      '.ep-lrow .ec-desc{-webkit-line-clamp:2;margin-top:4px;}',
      '#detail-view{background:#05060a;}',
      '#detail-view .dt-bg{position:absolute;inset:0;background:#05060a right center/cover no-repeat;}',
      '#detail-view .dt-scrim{position:absolute;inset:0;background:linear-gradient(to right,rgba(5,6,10,.98) 0%,rgba(5,6,10,.9) 30%,rgba(5,6,10,.55) 56%,rgba(5,6,10,.12) 100%),linear-gradient(to top,rgba(5,6,10,.86),rgba(5,6,10,0) 55%);}',
      '#detail-view .dt-info{position:absolute;left:84px;top:50%;transform:translateY(-50%);max-width:620px;display:flex;flex-direction:column;gap:16px;min-width:0;}',
      '#detail-view .dt-eyebrow{font:800 15px/1 ' + FONT + ';letter-spacing:3px;text-transform:uppercase;color:#e9edf5;opacity:.82;}',
      '#detail-view .dt-eyebrow:empty{display:none;}',
      '#detail-view .dt-title{font:800 56px/1.03 ' + FONT + ';text-shadow:0 2px 18px rgba(0,0,0,.7);}',
      '#detail-view .dt-meta{display:flex;align-items:center;gap:14px;font:700 18px/1 ' + FONT + ';color:#c7ccd8;flex-wrap:wrap;}',
      '#detail-view .dt-meta .dt-badge{font:800 13px/1 ' + FONT + ';letter-spacing:.5px;padding:4px 8px;border-radius:5px;border:1px solid rgba(255,255,255,.5);color:#eef1f7;}',
      '#detail-view .dt-meta .dt-score{display:flex;align-items:center;gap:6px;color:#ffcf5c;font-weight:800;}',
      '#detail-view .dt-meta .dt-cert{font:800 13px/1 ' + FONT + ';padding:5px 9px;border-radius:5px;border:1px solid rgba(255,255,255,.42);color:#dfe3ec;}',
      '#detail-view .dt-meta .dt-cert.kids{border-color:rgba(84,209,140,.6);color:#8fe6b3;}',
      '#detail-view .dt-desc{font:500 19px/1.45 ' + FONT + ';color:#d3d7e0;max-width:600px;text-shadow:0 1px 8px rgba(0,0,0,.65);display:-webkit-box;-webkit-line-clamp:3;-webkit-box-orient:vertical;overflow:hidden;}',
      '#detail-view .dt-actions{display:flex;flex-direction:column;gap:8px;margin-top:8px;align-items:flex-start;}',
      '#detail-view .dt-btn{display:flex;align-items:center;gap:14px;min-width:300px;max-width:470px;min-height:52px;padding:0 24px;border-radius:10px;cursor:pointer;background:transparent;border:1px solid transparent;color:#dfe3ec;font:700 21px/1 ' + FONT + ';transition:transform .12s;}',
      '#detail-view .dt-btn .ic{flex:none;width:22px;height:22px;display:flex;align-items:center;justify-content:center;font-size:20px;}',
      '#detail-view .dt-btn .ic svg{width:22px;height:22px;}',
      '#detail-view .dt-btn.focus{background:#fff;color:#161616;border-color:#fff;transform:translateX(4px);box-shadow:0 12px 30px rgba(0,0,0,.5);}',
      '#detail-view .dt-hint{margin-top:12px;font:500 14px/1 ' + FONT + ';color:rgba(255,255,255,.5);display:flex;gap:20px;}',
      '#detail-view .dt-hint b{color:#ffb347;}'
    ].join('');
  }
})();
