// Upcast PWA - the remote control. All state comes from the
// server's keystone API (same origin): pair → library → pick a TV → cast →
// transport. No Cast SDK, no GMS, no store - works from any browser on the LAN.
//
// Conventions kept from the previous client:
//   - api() appends keystoneId + keystoneVersion=2 to every call
//   - localStorage 'upcast.pwa.id' holds the keystoneId (survives reloads)
//   - localStorage 'upcast.pwa.resume.<path>' holds fallback resume positions
//   - localStorage 'upcast.pwa.theme' holds the night-mode choice
//   - localStorage 'upcast.pwa.key' holds the issue #39 authorization key
//     (a remote device uses it to change folders; presented as the Bearer
//     header, never in the URL)
//   - sessionStorage 'upcast.pwa.view' holds the F5-restore descriptor (issue
//     #46); localStorage 'upcast.pwa.lastTab' mirrors the tab for new tabs
//
// The server is the SOLE authority for playback + next-episode state: /status
// carries mediaId (current path), nextEpisode + nextEpisodeIn (auto-advance),
// volume (incl. 0), sessionId + mediaTitle. The client only reflects it and
// vetoes/confirms next-episode via /play-next and /cancel-next-episode. There
// is NO client-side next-episode guessing or countdown-that-loads.

'use strict';

const $ = (id) => document.getElementById(id);
const LS_ID = 'upcast.pwa.id';
const LS_RESUME = 'upcast.pwa.resume.'; // per-media-path positions
const LS_THEME = 'upcast.pwa.theme';    // 'auto' | 'light' | 'dark'
const LS_ALT_HOSTS = 'upcast.pwa.altHosts'; // QR-delivered address candidates
const LS_KEY = 'upcast.pwa.key';        // issue #39: authorization key (durable per-device key; the QR pair flow stores it)
const LS_VIEW = 'upcast.pwa.view';      // sessionStorage F5-restore descriptor
const LS_LASTTAB = 'upcast.pwa.lastTab'; // localStorage - new tab opens on the last tab
const LS_LASTDEV = 'upcast.pwa.lastDevice'; // sticky cast target: a TV name, or LOCAL_TARGET
const LOCAL_TARGET = '__local__';           // "This device" as the sticky-target sentinel
const STALE_CONTACT_MS = 45000;             // no successful /status contact in 45s = disconnected / no ping
const AWAY_MS = 5 * 60000;                  // app backgrounded 5+ min = "away a while" → re-confirm the host
const LS_SUBSCALE = 'upcast.pwa.subScale'; // local subtitle size multiplier (issues #30/#85)
const LS_SUBOFFSET = 'upcast.pwa.subOffset'; // local subtitle sync offset, seconds (issue #30)
const LS_DEBUG = 'upcast.pwa.debug';    // client debug logger flag (issue #108/#106)

// --- client debug log (issue #108/#106) -------------------------------------
// dlog(...) traces the cast / status-poll / transport / hls flow to the console
// AND a bounded ring buffer that the #108 "Attach Me" diagnostics bundle folds
// in - so a mobile-only playback bug (frozen seek bar, cast that never plays)
// is reproducible from the report without a devtools cable. Near-zero cost when
// off: dlog returns before touching its arguments. Enable with ?debug=1 (the
// choice is persisted) or localStorage['upcast.pwa.debug']='1' or, from the
// console, upcastDebug(true); ?debug=0 / upcastDebug(false) turns it back off.
let DEBUG = false;
try {
  const _q = new URLSearchParams(location.search);
  if (_q.has('debug')) {
    DEBUG = _q.get('debug') !== '0';
    localStorage.setItem(LS_DEBUG, DEBUG ? '1' : '0');
  } else {
    DEBUG = localStorage.getItem(LS_DEBUG) === '1';
  }
} catch (e) { /* URL/storage blocked - leave DEBUG off */ }

const DLOG_MAX = 500;                   // ring buffer cap (recent lines kept)
const dlogRing = [];
function dlog(...args) {
  if (!DEBUG) return;                    // flag off → no formatting, no capture
  let msg;
  try {
    msg = args.map((a) => (typeof a === 'string' ? a : JSON.stringify(a))).join(' ');
  } catch (e) { msg = args.join(' '); }
  const line = new Date().toISOString().slice(11, 23) + ' ' + msg;
  dlogRing.push(line);
  if (dlogRing.length > DLOG_MAX) dlogRing.splice(0, dlogRing.length - DLOG_MAX);
  try { console.log('[upcast]', ...args); } catch (e) { /* ignore */ }
}
// clientLogText renders the captured ring for the diagnostics bundle fold-in.
function clientLogText() {
  if (dlogRing.length) return dlogRing.join('\n');
  return DEBUG
    ? '(client debug log on - no lines captured yet)'
    : '(client debug log off - reload with ?debug=1 and reproduce to capture the PWA-side trace)';
}
// Console toggle so a user can enable logging live without a query param.
function upcastDebug(on) {
  DEBUG = on !== false;
  try { localStorage.setItem(LS_DEBUG, DEBUG ? '1' : '0'); } catch (e) { /* ignore */ }
  dlog('debug logging enabled');
  return DEBUG;
}
try { window.upcastDebug = upcastDebug; } catch (e) { /* ignore */ }

// --- identity ---------------------------------------------------------------

let deviceId = localStorage.getItem(LS_ID);
if (!deviceId) {
  deviceId = (crypto.randomUUID && crypto.randomUUID()) || 'pwa-' + Date.now() + '-' + Math.floor(Math.random() * 1e9);
  localStorage.setItem(LS_ID, deviceId);
}

// --- remote access (issue #39) -------------------------------------------------
// A key issued by the host (or redeemed from a pairing code, or delivered by the
// QR pair flow) authorizes this device to make mutating changes (watched
// folders) from outside the host. Presented as the Authorization: Bearer header
// - preferred over a key= query fallback, which could land in server logs.

let authKey = localStorage.getItem(LS_KEY) || '';

const api = (path) => path + (path.includes('?') ? '&' : '?') +
  'keystoneId=' + encodeURIComponent(deviceId) + '&keystoneVersion=2';

async function jget(path) {
  const headers = {};
  if (authKey) headers['Authorization'] = 'Bearer ' + authKey;
  const r = await fetch(api(path), { headers });
  if (!r.ok) throw new Error(path + ' → HTTP ' + r.status);
  return r.json();
}

// jgetT is jget with a hard per-request timeout (AbortController), so a slow cast
// connect/load cannot hang forever: the caller times out and retries. A default
// fetch has no timeout, which is why a stalled join left the connect spinning.
async function jgetT(path, ms) {
  const headers = {};
  if (authKey) headers['Authorization'] = 'Bearer ' + authKey;
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), ms);
  try {
    const r = await fetch(api(path), { headers, signal: ctl.signal });
    if (!r.ok) throw new Error(path + ' → HTTP ' + r.status);
    return r.json();
  } finally {
    clearTimeout(timer);
  }
}

function sleep(ms) { return new Promise((res) => setTimeout(res, ms)); }

// jpost posts a JSON body (the QR pairing endpoints accept JSON only).
async function jpost(path, body) {
  const r = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!r.ok) throw new Error(path + ' → HTTP ' + r.status);
  return r.json();
}

// isAuthDenied reports whether a jget failure was the tier gate refusing the
// call (401 key-required / 403 forbidden) rather than a network error.
function isAuthDenied(e) {
  return !!e && (e.message.indexOf('HTTP 401') >= 0 || e.message.indexOf('HTTP 403') >= 0);
}

// --- theme (Auto / Light / Dark night mode) ----------------------------------
// The <head> inline script sets data-theme + theme-color BEFORE first paint so
// there is no flash of the wrong theme. Here we persist the choice, cycle it
// from the app-bar button (and the Settings segmented control), keep the
// theme-color meta in sync, and - while in Auto - follow the OS if it changes.

const THEME_ORDER = ['auto', 'light', 'dark'];
function currentTheme() { return localStorage.getItem(LS_THEME) || 'auto'; }
function effectiveDark(t) {
  if (t === 'dark') return true;
  if (t === 'light') return false;
  return !!(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
}
function applyTheme() {
  const t = currentTheme();
  const root = document.documentElement;
  if (t === 'light' || t === 'dark') root.setAttribute('data-theme', t);
  else root.removeAttribute('data-theme');
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute('content', effectiveDark(t) ? '#191919' : '#ef6c00');
  // app-bar toggle icon reflects the chosen mode
  const icons = { auto: 'theme-ico-auto', light: 'theme-ico-light', dark: 'theme-ico-dark' };
  for (const k in icons) { const el = $(icons[k]); if (el) el.hidden = (k !== t); }
  const btn = $('theme-btn');
  if (btn) btn.title = 'Theme: ' + t.charAt(0).toUpperCase() + t.slice(1);
  // Settings segmented control
  document.querySelectorAll('#theme-seg .seg-btn').forEach((b) =>
    b.classList.toggle('active', b.dataset.themeChoice === t));
}
function setTheme(t) {
  if (THEME_ORDER.indexOf(t) < 0) t = 'auto';
  localStorage.setItem(LS_THEME, t);
  applyTheme();
}
function cycleTheme() {
  const next = THEME_ORDER[(THEME_ORDER.indexOf(currentTheme()) + 1) % THEME_ORDER.length];
  setTheme(next);
  toast('Theme: ' + next.charAt(0).toUpperCase() + next.slice(1));
}

// --- pairing ----------------------------------------------------------------
//
// Two paths:
//   - Keyless auto-pair (ensurePaired) - the historical flow, unchanged.
//   - QR pairing (#50): the server/desktop shows a QR encoding a PWA URL
//     with a one-time secret in the FRAGMENT (#pair?v=1&id=…&t=…&h=…). A
//     phone's native camera opens it; this page claims the secret
//     (POST /pair/claim), the server answers a set of candidate codes, and
//     the user taps the one shown on the server's screen
//     (POST /pair/confirm). The secret is single-use and 2-min-TTL - a
//     wrong pick or timeout burns it and a fresh QR is needed. The QR never
//     carries a durable key (#39 seam: the confirm response's `key` field).

async function ensurePaired() {
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      const j = await jget('/pair?name=' + encodeURIComponent('Upcast Web'));
      if (j.success) return;
    } catch (e) { /* retry */ }
    await new Promise((r) => setTimeout(r, 1500));
  }
  throw new Error('Pairing with the server failed');
}

// b64urlToB64 converts the payload's base64url (RFC 4648 §5) to plain
// base64 for atob.
function b64urlToB64(s) {
  s = s.replace(/-/g, '+').replace(/_/g, '/');
  while (s.length % 4) s += '=';
  return s;
}

// parsePairHash reads the #pair fragment the QR encoded. Returns null when
// the page was not opened from a pairing QR.
function parsePairHash() {
  const h = location.hash;
  if (!h || h.indexOf('#pair?') !== 0) return null;
  const q = new URLSearchParams(h.slice('#pair?'.length));
  const pair = { id: q.get('id'), t: q.get('t'), h: q.get('h') };
  if (!pair.t) return null;
  if (pair.h) {
    try {
      pair.altHosts = atob(b64urlToB64(pair.h)).split(',').filter(Boolean);
    } catch (e) { pair.altHosts = []; }
  }
  return pair;
}

// deviceName/platform identify this browser for the paired-devices registry
// ("Sam's iPhone - revoke").
function deviceName() {
  const ua = navigator.userAgent || '';
  if (/iPhone|iPad|iPod/.test(ua)) return 'iPhone';
  if (/Android/.test(ua)) return 'Android phone';
  if (/Macintosh/.test(ua)) return 'Mac browser';
  if (/Windows/.test(ua)) return 'Windows browser';
  if (/Linux/.test(ua)) return 'Linux browser';
  return 'Upcast Web';
}
function devicePlatform() {
  return (navigator.userAgentData && navigator.userAgentData.platform) ||
    navigator.platform || '';
}

// claimPair is the phone half of the QR flow: present the one-time secret +
// device identity, show the candidate codes, and confirm the user's pick.
// Returns true when the pairing completed.
async function claimPair(pair) {
  const body = { token: pair.t, keystoneId: deviceId, name: deviceName(), platform: devicePlatform() };
  let j;
  try {
    j = await jpost('/pair/claim', body);
  } catch (e) {
    toast('Pairing failed - is the server reachable?');
    throw e;
  }
  if (!j.success) throw new Error('Pairing code expired or already used - scan a fresh code');
  const candidates = Array.isArray(j.candidates) ? j.candidates : [];
  const chosen = await pickCode(candidates);
  if (chosen === null) throw new Error('Pairing cancelled');
  const c = await jpost('/pair/confirm', { token: pair.t, code: chosen, keystoneId: deviceId });
  if (!c.success) {
    // Wrong pick or timeout: the secret is burned server-side.
    throw new Error('Code didn\'t match the server screen - scan a fresh QR');
  }
  // #39: c.key is the durable per-device key the host issues on a successful
  // pair. Store it and set authKey so jget attaches the Authorization: Bearer
  // header on the next call (mirrors redeemPairCode). Absent/"" stays keyless.
  if (c.key) {
    authKey = c.key;
    localStorage.setItem(LS_KEY, authKey);
  }
  if (pair.altHosts && pair.altHosts.length) {
    localStorage.setItem(LS_ALT_HOSTS, pair.altHosts.join(','));
  }
  return true;
}

// pickCode shows the confirm-the-matching-code modal; resolves to the chosen
// code, or null when the user cancels. The connecting overlay is dismissed
// first: the claim succeeded, and the user must act on the code now.
function pickCode(candidates) {
  return new Promise((resolve) => {
    const conn = $('connecting');
    if (conn) conn.hidden = true;
    const grid = $('pair-candidates');
    grid.textContent = '';
    for (const code of candidates) {
      const b = document.createElement('button');
      b.className = 'cand-btn';
      b.textContent = code;
      b.addEventListener('click', () => {
        closePairConfirm();
        resolve(code);
      });
      grid.appendChild(b);
    }
    $('pair-confirm').hidden = false;
    document.body.classList.add('no-scroll');
    const cancel = () => { closePairConfirm(); resolve(null); };
    $('pair-confirm-cancel').onclick = cancel;
    $('pair-confirm').querySelector('.modal-scrim').onclick = cancel;
  });
}

function closePairConfirm() {
  $('pair-confirm').hidden = true;
  if ($('view-settings').hidden && $('scan-sheet').hidden) {
    document.body.classList.remove('no-scroll');
  }
}

// --- scan to connect ----------------------------------------------------------
//
// Native BarcodeDetector first, then manual entry - deliberately NO bundled
// JS decoder (a decoder only helps where in-PWA camera scanning works at
// all, i.e. a secure context; the reliable first-pair path is the phone's
// NATIVE camera opening the QR's URL). On plain http://<LAN-IP> the camera
// is blocked regardless of decoder, so the sheet falls back to a note +
// manual entry.

let scanStream = null;
let scanTimer = null;

function openScanSheet() {
  closeSheets();
  closeResume();
  $('scan-sheet').hidden = false;
  document.body.classList.add('no-scroll');
  $('scan-note').hidden = true;
  $('scan-video').hidden = false;
  startScanner();
}

function closeScanSheet() {
  stopScanner();
  $('scan-sheet').hidden = true;
  if ($('view-settings').hidden) document.body.classList.remove('no-scroll');
}

function startScanner() {
  const note = $('scan-note');
  if (!window.isSecureContext) {
    note.hidden = false;
    note.textContent = 'Camera scanning needs HTTPS or localhost. Use your phone\'s native camera app to scan the QR, or paste the code below.';
    return;
  }
  if (!('BarcodeDetector' in window)) {
    note.hidden = false;
    note.textContent = 'This browser can\'t scan QR codes. Use your phone\'s native camera app, or paste the code below.';
    return;
  }
  const video = $('scan-video');
  navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment' } }).then((stream) => {
    scanStream = stream;
    video.srcObject = stream;
    video.play().catch(() => {});
    const canvas = $('scan-canvas');
    const ctx = canvas.getContext('2d', { willReadFrequently: true });
    const detector = new BarcodeDetector({ formats: ['qr_code'] });
    scanTimer = setInterval(async () => {
      if (video.readyState < 2) return;
      if (!video.videoWidth) return;
      canvas.width = video.videoWidth;
      canvas.height = video.videoHeight;
      ctx.drawImage(video, 0, 0);
      try {
        const results = await detector.detect(canvas);
        for (const r of results) {
          const url = pairingURLFromRaw(r.rawValue);
          if (url) { stopScanner(); location.assign(url); return; }
        }
      } catch (e) { /* frame decode errors are transient */ }
    }, 250);
  }).catch(() => {
    note.hidden = false;
    note.textContent = 'Camera unavailable. Use your phone\'s native camera app to scan the QR, or paste the code below.';
    $('scan-video').hidden = true;
  });
}

function stopScanner() {
  if (scanTimer) { clearInterval(scanTimer); scanTimer = null; }
  if (scanStream) {
    scanStream.getTracks().forEach((tr) => tr.stop());
    scanStream = null;
  }
}

// pairingURLFromRaw accepts a scanned/pasted value: a PWA URL with a #pair
// fragment (navigate), or a bare pairing code (claim against THIS server).
function pairingURLFromRaw(raw) {
  raw = String(raw || '').trim();
  if (/^https?:\/\//.test(raw)) {
    return raw.indexOf('#pair?') >= 0 ? raw : null;
  }
  return null;
}

// handlePairInput routes manual entry: URL → navigate; bare code → claim.
function handlePairInput() {
  const v = $('scan-input').value.trim();
  if (!v) { toast('Paste the pairing URL or code first'); return; }
  const url = pairingURLFromRaw(v);
  if (url) { closeScanSheet(); location.assign(url); return; }
  if (/^[A-Za-z0-9_-]{10,64}$/.test(v)) {
    closeScanSheet();
    startPairBootstrap({ t: v, id: '', altHosts: [] }).catch((e) => toast('Pairing failed: ' + e.message));
    return;
  }
  toast('That doesn\'t look like a pairing code - scan a QR or paste its URL');
}

// startPairBootstrap drives the fragment → claim → confirm flow and clears
// the secret from the address bar (it must never linger in the URL).
async function startPairBootstrap(pair) {
  try {
    await claimPair(pair);
    toast('Paired - this phone is connected');
  } finally {
    if (location.hash) history.replaceState(null, '', location.pathname + location.search);
  }
}

// tryAltHosts: the QR carried the server's other addresses (Tailscale
// 100.x, MagicDNS). If the current origin is unreachable, hop to the first
// reachable one.
async function tryAltHosts() {
  const hosts = (localStorage.getItem(LS_ALT_HOSTS) || '').split(',').filter(Boolean);
  for (const host of hosts) {
    if (!host || host === location.host) continue;
    try {
      const ctl = AbortSignal.timeout ? AbortSignal.timeout(2500) : undefined;
      const r = await fetch('http://' + host + '/status?keystoneId=' + encodeURIComponent(deviceId) + '&keystoneVersion=2', { signal: ctl });
      if (r.ok) { location.assign('http://' + host + '/app'); return true; }
    } catch (e) { /* try the next candidate */ }
  }
  return false;
}

// --- state ------------------------------------------------------------------

let libraryDocs = [];     // raw docs from /library
// dedupeByPath keeps one doc per path. The server self-heals duplicate scan
// records, but drop any that slip through so a file is never listed twice.
function dedupeByPath(docs) {
  const seen = new Set();
  return docs.filter((d) => {
    if (!d || !d.path) return true; // nothing to dedup on
    if (seen.has(d.path)) return false;
    seen.add(d.path);
    return true;
  });
}
let recentWatched = [];   // the server's progress DB ("Continue watching")
let hiddenPaths = new Set(); // durably hidden clip paths (issue 34 - /library/hidden)
let showGroups = [];      // shows grouped by series, episodes in order
let pendingCast = null;   // {path, title, startTime} waiting for the TV pick
let playerCtx = null;     // {path, title, device}
let playerReturn = null;  // {view:'library'|'series', groupKey}
let seriesKey = null;     // currently open series key
let currentSeriesGroup = null; // the open series group (for Watch All)
let lastStatus = null;    // most recent /status (drives mini-player + header)
let lastContactAt = 0;    // Date.now() of the last successful /status contact (host reachable)
let hiddenSince = 0;      // Date.now() when the app was last backgrounded
let awayLong = false;     // returned from a long absence (background OR foreground idle) → re-ask which host before casting
let lastActive = Date.now(); // last meaningful activity: a user interaction, or a cast actively playing (kept fresh in pollStatus)
let currentDevice = '';   // last TV we joined (for "Playing on <device>")
let libView = 'library';  // 'library' | 'recent'
let searchQuery = '';      // active library search text
let infoPath = null;       // path of the open info sheet's doc (F5 restore)
let restoringView = false; // true while boot() re-applies the saved view

// --- helpers ----------------------------------------------------------------

function basename(p) { p = String(p || ''); return p.split('/').pop().split('\\').pop(); }
function stem(p) {
  const b = basename(p);
  const i = b.lastIndexOf('.');
  return i > 0 ? b.slice(0, i) : b;
}
function escapeHtml(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (c) =>
    ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}
function pad2(n) { return String(n).padStart(2, '0'); }
function fmt(s) {
  s = Math.max(0, Math.floor(s));
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
  return h > 0 ? h + ':' + pad2(m) + ':' + pad2(sec) : m + ':' + pad2(sec);
}
function div(cls, text) {
  const d = document.createElement('div');
  if (cls) d.className = cls;
  if (text != null) d.textContent = text;
  return d;
}
function imgEl(cls, src) {
  const i = document.createElement('img');
  if (cls) i.className = cls;
  if (src) i.src = src;
  i.alt = '';
  return i;
}
function b64Art(b) { return b ? 'data:image/jpeg;base64,' + b : ''; }
function artSrc(doc) { return doc && doc.screenshotBase64 ? b64Art(doc.screenshotBase64) : ''; }
function isPathLike(s) {
  return /[\/\\]/.test(s) || /\.(mp4|mkv|avi|mov|wmv|flv|webm|m4v|ts|m2ts|mpg|mpeg|ogv|3gp)$/i.test(s);
}
function num(a, dflt) { const n = parseInt(a, 10); return isFinite(n) ? n : dflt; }
function epCmp(a, b) {
  const sa = num(a.season, 0), sb = num(b.season, 0);
  if (sa !== sb) return sa - sb;
  const na = a.epNums.length ? num(a.epNums[0], 9999) : 9999;
  const nb = b.epNums.length ? num(b.epNums[0], 9999) : 9999;
  if (na !== nb) return na - nb;
  return (a.path || '').localeCompare(b.path || '');
}
function epLabel(e, idx) {
  let s = e.season ? 'S' + pad2(e.season) : '';
  if (e.epNums && e.epNums.length) {
    s += 'E' + pad2(e.epNums[0]);
    if (e.epNums.length > 1) s += '-' + pad2(e.epNums[e.epNums.length - 1]);
  }
  if (!s) s = 'Episode ' + ((idx != null ? idx : 0) + 1);
  return s;
}
function docForPath(path) {
  if (!path) return null;
  return libraryDocs.find((d) => d.path === path) || null;
}

// --- hybrid tiles -----------------------------------------------------------
// A tile shows the server's screenshotBase64 thumbnail when the doc has one and
// FALLS BACK to a deterministic color square with the item's first letter.
// calculateColor hashes the series/title name into a
// fixed 16-color palette, so a given name always maps to the same pleasant
// color on every screen (Alphabetical, Recent, series detail, mini-player, …).
//
// NOTE (issue #16): leave the hash and the palette as they are, or every tile
// changes its color.

const TILE_PALETTE = [
  '#3f51b5', '#5c6bc0', '#7e57c2', '#8e24aa', '#c2185b', '#d81b60', '#e53935', '#f4511e',
  '#00897b', '#00838f', '#0277bd', '#283593', '#2e7d32', '#558b2f', '#6d4c41', '#455a64',
];
function hashString(s) {
  s = String(s == null ? '' : s);
  let h = 5381;
  for (let i = 0; i < s.length; i++) h = ((h << 5) + h + s.charCodeAt(i)) | 0;
  return h;
}
function calculateColor(name) {
  return TILE_PALETTE[Math.abs(hashString(name)) % TILE_PALETTE.length];
}
function firstLetter(name) {
  const s = String(name == null ? '' : name).trim();
  for (const ch of s) { if (/[a-z0-9]/i.test(ch)) return ch.toUpperCase(); }
  return s ? s[0].toUpperCase() : '?';
}
// Fill a square/thumb element with art (when present) or a color+letter square.
// `label` overrides the letter (e.g. an episode number).
function fillArt(el, art, name, label) {
  if (art) {
    // Reuse an existing <img> when the source is unchanged, so a re-render never
    // tears the poster down and forces the browser to re-decode it (that made
    // tiles visibly flash / disappear on every background refresh). Assigning an
    // identical .src is a no-op; a different one swaps in place with no gap.
    const cur = el.firstElementChild;
    if (cur && cur.tagName === 'IMG' && el.childNodes.length === 1) {
      if (cur.getAttribute('src') !== art) cur.src = art;
      el.classList.remove('art-letter');
      el.style.background = '';
      return;
    }
  }
  el.textContent = '';
  el.classList.remove('art-letter');
  el.style.background = '';
  if (art) {
    el.appendChild(imgEl('', art));
  } else {
    el.classList.add('art-letter');
    el.style.background = calculateColor(name);
    el.appendChild(div('art-ch', label != null ? label : firstLetter(name)));
  }
}

// --- art on demand (issue #16 close-out) -------------------------------------
// When the server caps the inline tile art (config UPCAST_ART_CAP - the
// /library full-sync answers artOnDemand:true and only the first docs embed
// screenshotBase64), tiles past the cap render the color+letter fallback
// immediately and UPGRADE to the thumbnail from /art?path= - lazily, only
// when the tile scrolls near the viewport, so a capped payload is not
// replaced by an equivalent burst of requests. Off by default: without the
// server flag, artOnDemand stays false and tile behavior is exactly as before
// (fallback only, no extra requests).
let artOnDemand = false;

const artPending = new WeakMap();
async function loadArtNow(el, doc, name, label, role) {
  const path = (doc && (doc.path || doc.shortPath)) || '';
  if (!path) return;
  // A role (e.g. "seriesPoster") caches on its own key so a series tile's show
  // cover never collides with an episode's inline still (screenshotBase64).
  const key = role ? 'art_' + role : 'screenshotBase64';
  if (doc && doc[key]) { fillArt(el, b64Art(doc[key]), name, label); return; }
  try {
    const r = await jget('/art?path=' + encodeURIComponent(path) + (role ? '&role=' + encodeURIComponent(role) : ''));
    if (r && r.success && r.art) {
      if (doc) doc[key] = r.art; // cache so re-renders keep the art (no re-fetch, no reload)
      fillArt(el, b64Art(r.art), name, label);
    }
    // else: keep the color+letter fallback (no art on the server either).
  } catch (e) { /* keep the fallback; a transient fetch error must not break the tile */ }
}
let artObserver = null;
function maybeLoadArt(el, doc, name, label, role) {
  if (!artOnDemand || !doc) return;
  if (role) {
    // A role (series poster) caches separately from the inline still: show the
    // cached one if we have it, else fall through to fetch it.
    const cached = doc['art_' + role];
    if (cached) { fillArt(el, b64Art(cached), name, label); return; }
  } else if (doc.screenshotBase64) {
    return; // default role: the inline still was already shown by the caller
  }
  if (!('IntersectionObserver' in window)) { loadArtNow(el, doc, name, label, role); return; }
  artPending.set(el, { doc, name, label, role });
  if (!artObserver) {
    artObserver = new IntersectionObserver((entries) => {
      for (const en of entries) {
        if (!en.isIntersecting) continue;
        artObserver.unobserve(en.target);
        const p = artPending.get(en.target);
        artPending.delete(en.target);
        if (p) loadArtNow(en.target, p.doc, p.name, p.label, p.role);
      }
    }, { rootMargin: '300px' });
  }
  artObserver.observe(el);
}

// "Other" library section: Home Movies + Uncategorized group docs.
function isHomeMovie(d) { return d && d.title === '_HOMEMOVIE_'; }
function isUncategorized(d) { return d && d.title === '_UNCATAGORIZED_'; }
function isOtherMovie(d) { return isHomeMovie(d) || isUncategorized(d); }
function movieDisplayName(m) {
  if (isHomeMovie(m)) return m.subtitle || stem(m.path);
  if (isUncategorized(m)) return stem(m.path);
  return m.title || stem(m.path);
}
function movieSubLabel(m) {
  if (isHomeMovie(m)) return 'Home movie';
  if (isUncategorized(m)) return 'Uncategorized';
  return m.year ? '(' + m.year + ')' : '';
}
function seasonCountLabel(g) {
  const n = g.seasonCount || 0;
  if (n > 0) return n + (n === 1 ? ' Season' : ' Seasons');
  const c = g.epCount || g.episodes.length;
  return c + (c === 1 ? ' Episode' : ' Episodes');
}

// Locate the episode object (and its group) for a playing path, so the player
// and mini-player can render "Season N - Episode NN".
function findEpisode(path) {
  if (!path) return null;
  for (const g of showGroups) {
    const idx = g.episodes.findIndex((e) => e.path === path);
    if (idx >= 0) return { g, e: g.episodes[idx], idx };
  }
  return null;
}
function seasonEpText(path) {
  const f = findEpisode(path);
  if (!f) return '';
  const s = num(f.e.season, 0);
  const ep = (f.e.epNums && f.e.epNums.length) ? num(f.e.epNums[0], 0) : 0;
  let out = '';
  if (s) out = 'Season ' + s;
  if (ep) out += (out ? ' - ' : '') + 'Episode ' + pad2(ep);
  return out;
}

// Series-level resume estimate for the "Watch All" button label AND for the
// watchAll() fallback when /watch-all is unreachable. Mirrors the
// SERVER resolver (store/library.go GetFirstUnwatchedEpisode + episodeFinished):
// the start episode is the first one NOT basically-finished, in order; if every
// episode is finished it restarts at episode 1. Read from the LOCAL recentWatched
// rows only (the SAME source as the per-episode progress bars on this screen),
// so the label is exactly as accurate as those bars. The actual play still
// resolves authoritatively through /watch-all in watchAll(); this only chooses
// the WORD (Resume vs Watch All) and the sub-line.
function episodeProgressRow(path) {
  const r = recentWatched.find((p) => p.path === path);
  return (r && r.duration > 0 && r.progress > 0) ? r : null;
}
// Which episodes of a series (in order) count as watched: a finished record (watchedAt), or one
// never played or last played before a later episode was finished - watching on past an episode
// means it was seen; a record saved after that later finish keeps its own state (the server's
// watched.Expand, which Watch All uses).
function episodesWatched(eps) {
  const done = new Array(eps.length).fill(false);
  let latestFinish = -1;
  for (let i = eps.length - 1; i >= 0; i--) {
    const r = episodeProgressRow(eps[i].path);
    const own = !!r && watchedAt(r.progress, r.duration);
    const added = (eps[i].doc && eps[i].doc.dateAdded) || 0; // an episode added after that finish was not there to be seen
    done[i] = own || latestFinish > Math.max(r ? (r.lastWatched || 0) : -1, added);
    if (own && (r.lastWatched || 0) > latestFinish) latestFinish = r.lastWatched || 0;
  }
  return done;
}
function seriesResumeState(eps) {
  let target = null, started = false, watchedAny = false;
  const done = episodesWatched(eps);
  for (let i = 0; i < eps.length; i++) {
    const e = eps[i];
    const r = episodeProgressRow(e.path);
    if (r) watchedAny = true;
    if (!target && !done[i]) {
      target = e;
      started = !!r; // resuming mid-episode vs starting this episode fresh
    }
  }
  if (!target) target = eps[0] || null; // all finished -> rewatch from the top
  // Resume only for a genuine continuation: a partially-watched target, or a
  // later episode reached because earlier ones are finished. An all-fresh or
  // all-finished series starts at episode 1 = "Watch All".
  const resume = !!target && (started || target !== eps[0]);
  const row = (target && started) ? episodeProgressRow(target.path) : null;
  return { target, started, resume, watchedAny, position: row ? row.progress : 0 };
}

// Token-prefix search (mirrors the Android FTS4 "each token + *" prefix
// match): every query token must be a prefix of some word in the haystack.
function tokenize(s) { return String(s || '').toLowerCase().split(/[^a-z0-9]+/i).filter(Boolean); }
function matchesTokens(words, tokens) {
  return tokens.every((t) => words.some((w) => w.startsWith(t)));
}

// --- library ----------------------------------------------------------------

// loadLibrary syncs the library without always forcing a full resync: the
// server answers resync:true (fresh pair, needsRefresh, journal over the
// cap) or an incremental delta; both are applied here. After the first full
// load the live SSE stream + the /status poll keep it current, so a drop,
// delete or rename appears in place with no reload.
async function loadLibrary() {
  $('lib-status').textContent = 'Loading library…';
  const [j, r, h] = await Promise.all([
    jget('/library'),
    jget('/progress?recent=1').catch(() => null),
    jget('/library/hidden').catch(() => null), // issue 34: keep hidden clips out of Continue watching
  ]);
  if (!j.success) throw new Error('Library sync failed');
  applyLibrarySync(j);
  // Server with UPCAST_ART_CAP: docs past the cap carry no inline art - the
  // tiles render the letter fallback and lazy-load their art from /art?path=.
  artOnDemand = j.artOnDemand === true;
  recentWatched = (r && r.success && Array.isArray(r.recent)) ? r.recent : [];
  recentWatched.sort((a, b) => (b.lastWatched || 0) - (a.lastWatched || 0));
  if (h && h.success && Array.isArray(h.hidden)) {
    hiddenPaths = new Set(h.hidden.map((e) => e.path));
  }
  showGroups = groupShows();
  renderLibrary();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  renderContinue();
  $('lib-status').textContent = '';
}

// Keep the library current without a reload. /library is journal-gated (a second call
// returns only deltas and can no-op if the SSE stream already drained the journal, or if
// the stream dropped while backgrounded), so force a full sync, then re-render ONLY when
// the data actually changed - so an idle re-poll never disturbs the user's scroll. Runs on
// focus, on return-to-tab, and on a slow timer: the moments the home/library would
// otherwise look out of date.
let lastLibFreshSig = '';
function libFreshSig() {
  let maxMod = 0, ip = 0;
  for (const d of libraryDocs) { const m = d.dateModified || d.dateAdded || 0; if (m > maxMod) maxMod = m; if (d.inProgress) ip++; }
  return libraryDocs.length + ':' + ip + ':' + maxMod;
}
async function refreshLibraryFull(force) {
  try {
    const j = await jget('/library?forceFullSync=1');
    if (!j || !j.success) return;
    applyLibrarySync(j);
    const sig = libFreshSig();
    if (!force && sig === lastLibFreshSig) { updateDownloadingTab(); return; } // unchanged: leave the view alone
    lastLibFreshSig = sig;
    showGroups = groupShows();
    renderLibrary();
    if (libView === 'recent') renderRecent();
    else if (libView === 'downloading') renderDownloading();
    updateDownloadingTab();
    renderContinue();
  } catch (e) {}
}

// applyLibrarySync applies a /library response: resync:true replaces the
// whole list, otherwise the change stream is applied in place.
function applyLibrarySync(j) {
  if (!j || !j.success) return;
  if (j.resync) {
    libraryDocs = dedupeByPath((j.changes || []).filter((d) => d && (d.type === 'movie' || d.type === 'show')));
  } else {
    applyLibraryDelta(j.changes || []);
  }
}

// applyLibraryDelta mutates libraryDocs/showGroups/recentWatched in place for
// one batch of server deltas (CREATED / MODIFIED / MOVED / DELETED /
// DELETED_DIRECTORY) and re-renders the affected tiles. Shared by the SSE
// stream (/events delta), the poll fallback and loadLibrary.
function applyLibraryDelta(changes) {
  if (!Array.isArray(changes)) return;
  let touched = false;
  for (const c of changes) {
    if (!c || !c.changeType) continue;
    switch (c.changeType) {
      case 'CREATED':
      case 'MODIFIED':
        // incremental changeDocs carry documentType; full-sync docs carry type
        if ((c.type || c.documentType) !== 'movie' && (c.type || c.documentType) !== 'show') break;
        upsertLibraryDoc(c);
        touched = true;
        break;
      case 'MOVED':
        moveLibraryDoc(c);
        touched = true;
        break;
      case 'DELETED':
        touched = removeLibraryDocs((p) => p === c.path) || touched;
        break;
      case 'DELETED_DIRECTORY':
        // one doc per episode file; a whole directory gone removes them all
        touched = removeLibraryDocs((p) => p === c.path || p.indexOf(c.path + '/') === 0) || touched;
        break;
    }
  }
  if (!touched) return;
  recentWatched = recentWatched.filter((p) => libraryDocs.some((d) => d.path === p.path));
  showGroups = groupShows();
  renderLibrary();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
}

// upsertLibraryDoc replaces (or inserts) the doc with the change's path.
// Incremental changeDocs carry the type as documentType; normalize it to
// type so the renderers (which filter on d.type) see the doc like a
// full-sync doc.
function upsertLibraryDoc(c) {
  const doc = Object.assign({}, c);
  if (!doc.type && doc.documentType) doc.type = doc.documentType;
  const idx = libraryDocs.findIndex((d) => d.path === doc.path);
  if (idx >= 0) libraryDocs[idx] = doc;
  else libraryDocs.push(doc);
}

// moveLibraryDoc re-keys the doc at oldPath to newPath (resume + hidden are
// preserved server-side) and refreshes the display fields the server
// re-scraped for the new name; Continue-watching follows the new path too.
function moveLibraryDoc(c) {
  const oldPath = c.oldPath, newPath = c.path;
  const idx = libraryDocs.findIndex((d) => d.path === oldPath);
  if (idx >= 0) {
    const fresh = {
      path: newPath,
      type: c.type || c.documentType,
      title: c.title, subtitle: c.subtitle, series: c.series,
      season: c.season, episodes: c.episodes, year: c.year,
      airDate: c.airDate, part: c.part,
      dateAdded: c.dateAdded, dateModified: c.dateModified,
    };
    libraryDocs[idx] = Object.assign({}, libraryDocs[idx], fresh);
  }
  for (const p of recentWatched) {
    if (p.path === oldPath) p.path = newPath;
  }
}

// removeLibraryDocs drops every doc whose path matches, returning whether
// anything was removed.
function removeLibraryDocs(match) {
  const kept = libraryDocs.filter((d) => !match(d.path));
  const removed = kept.length !== libraryDocs.length;
  libraryDocs = kept;
  return removed;
}

// syncLibraryDelta pulls the pending /library delta (incremental or full
// per the server's resync flag) - the degraded fallback when the SSE stream
// is not held, and the first thing a reconnected stream does.
let deltaBusy = false;
async function syncLibraryDelta() {
  if (deltaBusy) return;
  deltaBusy = true;
  try {
    const j = await jget('/library');
    if (!j.success) return;
    if (j.resync) {
      libraryDocs = dedupeByPath((j.changes || []).filter((d) => d && (d.type === 'movie' || d.type === 'show')));
      recentWatched = recentWatched.filter((p) => libraryDocs.some((d) => d.path === p.path));
      showGroups = groupShows();
      renderLibrary();
      if (libView === 'recent') renderRecent();
  updateDownloadingTab();
    } else {
      applyLibraryDelta(j.changes || []);
    }
  } catch (e) { /* next poll retries */ }
  deltaBusy = false;
}

// openDeltaStream subscribes to the server's read-only live-delta SSE stream
// (/events, issue #38). Deltas apply in place; the connected ping triggers
// one incremental /library fetch, and the browser auto-reconnects (the
// /status poll remains the fallback either way).
let deltaStream = null;
function openDeltaStream() {
  if (deltaStream || !deviceId) return;
  try {
    const es = new EventSource('/events?keystoneId=' + encodeURIComponent(deviceId) + '&keystoneVersion=2');
    es.addEventListener('library-changed', () => { syncLibraryDelta(); });
    es.addEventListener('delta', (ev) => {
      try {
        const d = JSON.parse(ev.data);
        if (d && Array.isArray(d.changes)) applyLibraryDelta(d.changes);
      } catch (e) { /* malformed frame; poll fallback covers it */ }
    });
    es.onerror = () => { /* EventSource reconnects automatically */ };
    deltaStream = es;
  } catch (e) { /* poll fallback */ }
}

// Lightweight refresh: re-pull progress only (no heavy full library sync) and
// re-render - used after leaving the player so Continue-watching stays fresh.
async function refreshProgress() {
  try {
    const r = await jget('/progress?recent=1');
    recentWatched = (r && r.success && Array.isArray(r.recent)) ? r.recent : [];
    recentWatched.sort((a, b) => (b.lastWatched || 0) - (a.lastWatched || 0));
  } catch (e) { /* keep last */ }
  renderLibrary();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
}

// Watch history lives in the server's shared progress DB, so every device
// should converge on it without a reload. syncSharedProgress re-pulls it and
// updates Continue watching + the tile progress bars IN PLACE (no full
// renderLibrary, so it never disturbs the user's scroll position).
let sharedProgressBusy = false;
async function syncSharedProgress() {
  if (sharedProgressBusy) return;
  sharedProgressBusy = true;
  try {
    const r = await jget('/progress?recent=1');
    if (r && r.success && Array.isArray(r.recent)) {
      recentWatched = r.recent.slice().sort((a, b) => (b.lastWatched || 0) - (a.lastWatched || 0));
    }
  } catch (e) { return; } finally { sharedProgressBusy = false; }
  renderContinue();
  updateOuterProgress();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  // Keep the open series view's Watch All / Resume label in step with progress
  // that just arrived from another device.
  if (currentSeriesGroup && $('view-series') && $('view-series').hidden === false) {
    updateWatchAllButton(currentSeriesGroup);
  }
}

// Converge on the shared history when this device becomes active again, but
// never while hidden or while the local player is open (it owns live progress).
function maybeRefreshProgress() {
  if (document.hidden || !deviceId) return;
  if ($('view-player') && $('view-player').hidden === false) return;
  syncSharedProgress();
}

// The full-sync library carries one doc per episode file (episodes = episode
// numbers, path = the file). Older/newer builds may instead carry one
// aggregate show doc whose episodes array holds the file paths - groupShows
// normalizes both shapes into {series, episodes:[{path, season, epNums,
// title, doc}]} ordered by season then episode number.
function groupShows() {
  const map = new Map();
  for (const d of libraryDocs) {
    if (d.type !== 'show') continue;
    const eps = Array.isArray(d.episodes) ? d.episodes : [];
    const aggregate = eps.length > 0 && isPathLike(eps[0]);
    const key = d.series || (aggregate ? d.title || d.path : d.path);
    if (!key) continue;
    let g = map.get(key);
    if (!g) { g = { series: key, episodes: [], art: '', normalizedName: '' }; map.set(key, g); }
    // The server's Watch All resolver keys series by normalizedName - keep it
    // on the group so watchAll() can ask the server for the authoritative
    // start episode.
    if (!g.normalizedName && d.normalizedName) g.normalizedName = d.normalizedName;
    if (aggregate) {
      for (const p of eps) {
        g.episodes.push({ path: p, season: d.season || '', epNums: [], title: '', doc: d });
      }
      if (!g.art) g.art = artSrc(d);
    } else {
      g.episodes.push({ path: d.path, season: d.season || '', epNums: eps.slice(), title: d.title || '', doc: d });
      if (!g.art && d.screenshotBase64) g.art = artSrc(d);
    }
  }
  const out = [];
  for (const g of map.values()) {
    g.episodes.sort(epCmp);
    if (!g.art && g.episodes.length) g.art = artSrc(g.episodes[0].doc);
    const seasons = [...new Set(g.episodes.map((e) => String(e.season)).filter(Boolean))];
    seasons.sort((a, b) => num(a, 0) - num(b, 0));
    g.seasonSummary = seasons.length ? seasons[0] : '';
    g.multiSeason = seasons.length > 1;
    g.seasonCount = seasons.length;
    g.epCount = g.episodes.length;
    out.push(g);
  }
  out.sort((a, b) => (a.series || '').localeCompare(b.series || ''));
  return out;
}

function showSummaryLine(g) {
  const s = g.seasonSummary ? 'S' + pad2(g.seasonSummary) : '';
  const c = g.epCount + (g.epCount === 1 ? ' episode' : ' episodes');
  if (s && g.multiSeason) return 'S' + pad2(g.seasonSummary) + '+ · ' + c;
  return (s ? s + ' · ' : '') + c;
}

// Haystacks for search.
function groupWords(g) {
  let s = g.series || '';
  for (const e of g.episodes) { s += ' ' + (e.title || '') + ' ' + (e.path || ''); }
  return tokenize(s);
}
function movieWords(m) {
  return tokenize((m.title || '') + ' ' + (m.path || '') + ' ' + (m.year || '') + ' ' + (m.subtitle || ''));
}

// Continue watching: positions live in the server's progress DB so they
// follow the user across devices. Cards are shown for items more than the
// finished window in with more than that window left (finishedWindow(),
// the server-owned constant from /status).
// Cards Continue-watching last rendered, keyed by identity + type (NOT by the
// live progress fraction). A background progress sync fires every 30s / on focus
// / on shared-history change; when it changes nothing structural we must not
// tear the row down and rebuild it, because that re-created every poster <img>
// and made them flash "for no reason". On an unchanged signature we only nudge
// the existing fill widths in place.
let continueSig = null;
function continueRowItems() {
  const w = finishedWindow();
  // recentWatched is sorted most-recent-first; cap the row so a long shared
  // history does not become a wall of cards.
  return recentWatched.filter((p) =>
    !hiddenPaths.has(p.path) &&
    p.progress > w && p.duration > 0 && !watchedAt(p.progress, p.duration)).slice(0, 12);
}
function cwProgressPct(p) { return Math.min(100, Math.max(0, (p.progress / p.duration) * 100)); }
// Update just the fill widths of the already-rendered cards. Safe to zip by
// index: we only reach here when the signature matched, so the cards line up
// one-to-one with items in the same order.
function updateContinueProgress(items) {
  const cards = $('continue-row').children;
  for (let i = 0; i < items.length && i < cards.length; i++) {
    const fill = cards[i].querySelector('.cw-progress .fill');
    if (fill) fill.style.width = cwProgressPct(items[i]) + '%';
  }
}
function renderContinue() {
  const wrap = $('continue-wrap');
  const row = $('continue-row');
  const items = continueRowItems();
  const sig = items.map((p) => {
    const doc = docForPath(p.path);
    return p.path + '#' + (doc ? doc.type : '?');
  }).join('~');
  if (sig === continueSig) { wrap.hidden = !items.length; updateContinueProgress(items); return; }
  continueSig = sig;
  row.textContent = '';
  if (!items.length) { wrap.hidden = true; return; }
  wrap.hidden = false;

  for (const p of items) {
    const doc = docForPath(p.path);
    const card = div('cw-card');
    card.dataset.cwPath = p.path;

    let title, colorName;
    if (doc && doc.type === 'show') {
      const g = showGroups.find((x) => x.episodes.some((e) => e.path === p.path));
      const ep = g && g.episodes.find((e) => e.path === p.path);
      const series = doc.series || doc.title || stem(doc.path);
      title = series + (ep ? ' · ' + epLabel(ep, g.episodes.indexOf(ep)) : '');
      colorName = series;
    } else if (doc) {
      title = movieDisplayName(doc);
      colorName = title;
    } else {
      title = stem(p.path);
      colorName = title;
    }

    const art = div('cw-art');
    if (doc && doc.type === 'show') {
      // Show: the whole-show poster (2:3), not the episode still.
      fillArt(art, '', colorName);
      maybeLoadArt(art, doc, colorName, null, 'seriesPoster');
    } else {
      fillArt(art, artSrc(doc), colorName); // movie: its own poster
      maybeLoadArt(art, doc, colorName);
    }
    card.appendChild(art);

    // Hide affordance (issue #34): remove the clip from the library + Continue
    // watching (durable server hide). stopPropagation so it doesn't start play.
    const hide = document.createElement('button');
    hide.className = 'cw-hide';
    hide.setAttribute('aria-label', 'Hide from library');
    hide.title = 'Hide from library';
    hide.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M19 6.41 17.59 5 12 10.59 6.41 5 5 6.41 10.59 12 5 17.59 6.41 19 12 13.41 17.59 19 19 17.59 13.41 12z"/></svg>';
    hide.addEventListener('click', (ev) => { ev.stopPropagation(); hideFromLibrary(p.path); });
    card.appendChild(hide);

    const body = div('cw-body');
    const t = div('cw-title', title);
    body.appendChild(t);

    const prog = div('cw-progress');
    const fill = div('fill');
    fill.style.width = Math.min(100, Math.max(0, (p.progress / p.duration) * 100)) + '%';
    prog.appendChild(fill);
    body.appendChild(prog);
    card.appendChild(body);

    card.addEventListener('click', () => resumePrompt(p, doc, t.textContent));
    row.appendChild(card);
  }
}

// --- outer (library-tile) watched progress (issue #106) ----------------------
// Watched fraction (0..1) for a single media path, from the progress DB / local
// fallback; 0 when nothing is recorded.
function pathWatchedFrac(path) {
  const pr = progressFor(path);
  return (pr && pr.duration > 0) ? Math.min(1, Math.max(0, pr.progress / pr.duration)) : 0;
}
// For a series tile: the fraction of its most-recently-watched in-progress
// episode, so a partly-watched show reads at a glance in the library.
function seriesWatchedFrac(g) {
  let best = null;
  for (const e of g.episodes) {
    const hit = recentWatched.find((p) => p.path === e.path);
    if (hit && hit.duration > 0 && hit.progress > 0 && (!best || (hit.lastWatched || 0) > (best.lastWatched || 0))) best = hit;
  }
  return best ? Math.min(1, best.progress / best.duration) : 0;
}
// Add / update / remove a row's progress bar in place (no full re-render).
function setLibRowProgress(row, frac) {
  const body = row.querySelector('.lib-body');
  if (!body) return;
  let bar = body.querySelector('.lib-progress');
  if (frac > 0.005) {
    if (!bar) { bar = div('lib-progress'); bar.appendChild(div('fill')); body.appendChild(bar); }
    bar.firstChild.style.width = Math.min(100, Math.max(0, frac * 100)) + '%';
  } else if (bar) {
    bar.remove();
  }
}
// Refresh every visible tile's progress bar from the current progress data -
// called as playback advances (saveResume) and at play-start, so the outer list
// tracks how far you've watched without rebuilding the whole library.
function updateOuterProgress() {
  const list = $('alpha-list');
  if (!list) return;
  list.querySelectorAll('.lib-row').forEach((row) => {
    let frac = 0;
    if (row.dataset.progPath) {
      frac = pathWatchedFrac(row.dataset.progPath);
    } else if (row.dataset.progKey) {
      const g = showGroups.find((x) => x.series === row.dataset.progKey);
      if (g) frac = seriesWatchedFrac(g);
    }
    setLibRowProgress(row, frac);
  });
}

// The eye-slash "Hide from library" glyph (issue #34), shared by every hide
// affordance so a clip row, a series row, a season header and an episode row
// all read the same.
const HIDE_SVG = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 6.5c3.79 0 7.17 2.13 8.82 5.5a11.6 11.6 0 0 1-1.66 2.37l1.42 1.42A12.9 12.9 0 0 0 23 12c-1.73-4.39-6-7.5-11-7.5-1.23 0-2.42.2-3.53.54l1.72 1.72c.58-.16 1.19-.26 1.81-.26zM2.4 3.15 1.13 4.42l3.09 3.09A12.7 12.7 0 0 0 1 12c1.73 4.39 6 7.5 11 7.5 1.83 0 3.58-.42 5.14-1.17l3.44 3.44 1.27-1.27L2.4 3.15zM12 17.5c-3.79 0-7.17-2.13-8.82-5.5a11.6 11.6 0 0 1 3.05-3.86l1.96 1.96a3.5 3.5 0 0 0 4.62 4.62l1.57 1.57c-.75.2-1.55.31-2.38.31zm2.5-5.5a2.5 2.5 0 0 1-2.5 2.5l-.28-.02L14.48 12.28 14.5 12z"/></svg>';

// makeHideButton builds one eye-slash hide button. stopPropagation keeps the
// click off the row/play button behind it; the caller supplies what to hide.
function makeHideButton(cls, label, onClick) {
  const b = document.createElement('button');
  b.className = cls;
  b.setAttribute('aria-label', label);
  b.title = label;
  b.innerHTML = HIDE_SVG;
  b.addEventListener('click', (ev) => { ev.stopPropagation(); onClick(); });
  return b;
}

// --- long-press row actions (mobile real-estate) ----------------------------
// The per-row "+"/hide buttons eat horizontal space on a phone. On touch they
// are hidden (CSS @media hover:none) and a LONG-PRESS opens this sheet with the
// same actions instead; desktop keeps the inline buttons and also gets the menu
// via right-click. actions: [{label, danger?, onSelect}].
function openRowMenu(title, actions) {
  const list = $('rowmenu-actions');
  list.textContent = '';
  for (const a of actions) {
    const b = document.createElement('button');
    b.className = 'rowmenu-btn' + (a.danger ? ' danger' : '');
    b.textContent = a.label;
    b.addEventListener('click', () => { closeRowMenu(); a.onSelect(); });
    list.appendChild(b);
  }
  $('rowmenu-title').textContent = title || 'Options';
  $('view-rowmenu').hidden = false;
  document.body.classList.add('no-scroll');
}
function closeRowMenu() {
  $('view-rowmenu').hidden = true;
  document.body.classList.remove('no-scroll');
}
function attachRowActions(el, title, actions) {
  if (!actions || !actions.length) return;
  el.addEventListener('contextmenu', (e) => { e.preventDefault(); openRowMenu(title, actions); });
  let timer = null, fired = false, sx = 0, sy = 0;
  el.addEventListener('touchstart', (e) => {
    if (!e.touches || !e.touches.length) return;
    fired = false; sx = e.touches[0].clientX; sy = e.touches[0].clientY;
    timer = setTimeout(() => {
      timer = null; fired = true;
      if (navigator.vibrate) { try { navigator.vibrate(12); } catch (err) { /* ignore */ } }
      openRowMenu(title, actions);
    }, 480);
  }, { passive: true });
  const cancel = () => { if (timer) { clearTimeout(timer); timer = null; } };
  el.addEventListener('touchmove', (e) => {
    if (e.touches && e.touches.length &&
      (Math.abs(e.touches[0].clientX - sx) > 10 || Math.abs(e.touches[0].clientY - sy) > 10)) cancel();
  }, { passive: true });
  el.addEventListener('touchend', cancel);
  el.addEventListener('touchcancel', cancel);
  // Suppress the click a long-press would otherwise fire on the row (capture).
  el.addEventListener('click', (e) => { if (fired) { fired = false; e.stopPropagation(); e.preventDefault(); } }, true);
}

// rowActionsFor builds the {label,onSelect} list a library row exposes, shared
// by the inline buttons (desktop) and the long-press menu (touch).
function libRowActions(it) {
  const a = [];
  if (it.addPath) a.push({ label: 'Add to playlist', onSelect: () => addToPlaylistFromLibrary(it.addPath, it.addTitle) });
  if (it.hidePath) a.push({ label: 'Hide from library', danger: true, onSelect: () => hideFromLibrary(it.hidePath) });
  else if (it.hideGroup) {
    const hg = it.hideGroup;
    a.push({ label: 'Hide "' + hg.series + '"', danger: true, onSelect: () =>
      askConfirm('Hide "' + hg.series + '"?',
        'This hides all ' + hg.episodes.length + ' episodes and keeps them out of future scans. Restore them anytime from Settings > Hidden items.',
        'Hide series', () => hideSeriesFromLibrary(hg)) });
  }
  return a;
}

// One library list row: a 64px hybrid tile + title + subtitle.
function libRow(it) {
  const row = div('lib-row');
  const thumb = div('lib-thumb');
  if (it.poster) thumb.classList.add('poster'); // movie/series tiles are 2:3 poster shaped
  fillArt(thumb, it.art, it.colorName);
  maybeLoadArt(thumb, it.lazyDoc, it.colorName, null, it.artRole);
  row.appendChild(thumb);
  const body = div('lib-body');
  body.appendChild(div('lib-rowtitle', it.name));
  if (it.sub) body.appendChild(div('lib-rowsub', it.sub));
  row.appendChild(body);
  // Outer watched-progress bar (issue #106): how far the item was watched, from
  // the /progress data. The row is tagged so updateOuterProgress() can refresh
  // it in place as playback advances (no full library re-render).
  if (it.progPath) row.dataset.progPath = it.progPath;
  else if (it.progKey) row.dataset.progKey = it.progKey;
  setLibRowProgress(row, it.frac || 0);
  // Hide-from-library (issue #34): a visible eye-slash on every clip row AND
  // every series/season group row. A clip hides its own path; a series group
  // has no single path, so it hides all its episode paths at once (the missing
  // "hide a season" the issue's last round asked for). Tapping the row
  // plays/opens it, so stopPropagation keeps the click here. Un-hide in
  // Settings -> Hidden items.
  if (it.hidePath) {
    row.appendChild(makeHideButton('lib-hide', 'Hide from library', () => hideFromLibrary(it.hidePath)));
  } else if (it.hideGroup) {
    row.appendChild(makeHideButton('lib-hide', 'Hide "' + it.hideGroup.series + '" from library', () => {
      const hg = it.hideGroup;
      askConfirm('Hide "' + hg.series + '"?',
        'This hides all ' + hg.episodes.length + ' episodes and keeps them out of future scans. Restore them anytime from Settings > Hidden items.',
        'Hide series', () => hideSeriesFromLibrary(hg));
    }));
  }
  // "+" adds the row's media to a playlist (movies only - a series group has
  // no single path; use the episode rows inside it).
  if (it.addPath) {
    const add = document.createElement('button');
    add.className = 'lib-add';
    add.setAttribute('aria-label', 'Add to playlist');
    add.title = 'Add to playlist';
    add.innerHTML = '<svg viewBox="0 0 24 24"><path d="M19 13h-6v6h-2v-6H5v-2h6V5h2v6h6v2z"/></svg>';
    add.addEventListener('click', (ev) => {
      ev.stopPropagation();
      addToPlaylistFromLibrary(it.addPath, it.addTitle);
    });
    row.appendChild(add);
  }
  row.addEventListener('click', it.onClick);
  attachRowActions(row, it.name, libRowActions(it)); // touch long-press / desktop right-click
  return row;
}

// The A→Z section a title falls under; non-letters bucket into "#".
function sectionKey(name) {
  const l = firstLetter(name);
  return /[A-Z]/.test(l) ? l : '#';
}

// Alphabetical tab: letter-grouped list of shows + movies, with Home Movies
// and Uncategorized diverted to a trailing "Other" section.
let librarySig = null;
function renderLibrary() {
  const q = searchQuery.trim().toLowerCase();
  const searching = q.length > 0;
  const tokens = searching ? tokenize(q) : [];

  $('lib-tabs').hidden = searching;
  if (searching) { $('lib-main').hidden = false; $('lib-recent').hidden = true; }

  const allMovies = libraryDocs.filter((d) => d.type === 'movie');
  let groups = showGroups;
  let normalMovies = allMovies.filter((d) => !isOtherMovie(d));
  let otherMovies = allMovies.filter(isOtherMovie);

  if (searching) {
    groups = groups.filter((g) => matchesTokens(groupWords(g), tokens));
    normalMovies = normalMovies.filter((m) => matchesTokens(movieWords(m), tokens));
    otherMovies = otherMovies.filter((m) => matchesTokens(movieWords(m), tokens));
    $('continue-wrap').hidden = true;
  } else {
    renderContinue();
  }

  // Skip the full teardown+rebuild of the list when nothing structural changed
  // (same shows/movies, same search); a rebuild re-creates every tile's poster
  // <img> and makes them flash. Progress bars are refreshed in place instead, so
  // a background /progress sync never disturbs the artwork. The signature omits
  // the watched fraction on purpose; only add/remove/rename/search busts it.
  const libSig = JSON.stringify([
    searching ? 'q:' + q : 'all',
    groups.map((g) => g.series + ':' + seasonCountLabel(g)),
    normalMovies.map((m) => (m.title || stem(m.path)) + ':' + movieSubLabel(m)),
    otherMovies.map((m) => movieDisplayName(m)),
  ]);
  if (libSig === librarySig) { updateOuterProgress(); return; }
  librarySig = libSig;

  // Build the (sortable) row items for the main A→Z sections. lazyDoc lets a
  // capped doc's tile upgrade to its /art thumbnail (issue #16 close-out).
  const mainItems = [];
  for (const g of groups) {
    mainItems.push({ name: g.series, sub: seasonCountLabel(g), art: '', artRole: 'seriesPoster', poster: true, colorName: g.series, lazyDoc: g.episodes[0] && g.episodes[0].doc, frac: seriesWatchedFrac(g), progKey: g.series, hideGroup: g, onClick: () => openSeries(g) });
  }
  for (const m of normalMovies) {
    const name = m.title || stem(m.path);
    mainItems.push({ name, sub: movieSubLabel(m), art: artSrc(m), poster: true, colorName: name, lazyDoc: m, addPath: m.path, addTitle: name, hidePath: m.path, frac: pathWatchedFrac(m.path), progPath: m.path, onClick: () => startCast(m.path, name, null) });
  }
  mainItems.sort((a, b) => a.name.toLowerCase().localeCompare(b.name.toLowerCase()));

  const otherItems = otherMovies.map((m) => {
    const name = movieDisplayName(m);
    return { name, sub: movieSubLabel(m), art: artSrc(m), colorName: name, lazyDoc: m, hidePath: m.path, frac: pathWatchedFrac(m.path), progPath: m.path, onClick: () => startCast(m.path, name, null) };
  });
  otherItems.sort((a, b) => a.name.toLowerCase().localeCompare(b.name.toLowerCase()));

  // Group the (pre-sorted) main items into letter sections.
  const sections = new Map();
  for (const it of mainItems) {
    const k = sectionKey(it.name);
    if (!sections.has(k)) sections.set(k, []);
    sections.get(k).push(it);
  }
  const keys = [...sections.keys()].sort((a, b) =>
    a === '#' ? 1 : b === '#' ? -1 : a.localeCompare(b));

  const list = $('alpha-list');
  list.textContent = '';
  for (const k of keys) {
    list.appendChild(div('lib-sect', k));
    for (const it of sections.get(k)) list.appendChild(libRow(it));
  }
  if (otherItems.length) {
    list.appendChild(div('lib-sect', 'Other'));
    for (const it of otherItems) list.appendChild(libRow(it));
  }

  const hasAny = mainItems.length > 0 || otherItems.length > 0;
  if (searching) {
    $('lib-empty').hidden = true;
    $('search-empty').hidden = hasAny;
    list.hidden = !hasAny;
  } else {
    $('search-empty').hidden = true;
    list.hidden = false;
    $('lib-empty').hidden = (libraryDocs.length > 0);
  }
}

// --- Recent Downloads (2nd library tab) --------------------------------------

function dateBucket(ms) {
  if (!ms) return 'Older';
  const now = new Date();
  const startToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  if (ms >= startToday) return 'Today';
  if (ms >= startToday - 86400000) return 'Yesterday';
  if (ms >= startToday - 7 * 86400000) return 'This Week';
  return 'Older';
}

// "Season X Episode Y: <episode title>" for a per-episode show doc; movies show
// their year / category label instead.
function recentEpLine(d) {
  if (d.type !== 'show') return movieSubLabel(d);
  const eps = Array.isArray(d.episodes) ? d.episodes.filter((x) => !isPathLike(x)) : [];
  let out = '';
  const s = num(d.season, 0);
  if (s) out = 'Season ' + s;
  if (eps.length) {
    let ep = 'Episode ' + num(eps[0], eps[0]);
    if (eps.length > 1) ep += '-' + num(eps[eps.length - 1], eps[eps.length - 1]);
    out += (out ? ' ' : '') + ep;
  }
  if (d.title) out += (out ? ': ' : '') + d.title;
  return out;
}
function recentTitleLine(d) {
  return d.type === 'show' ? (d.series || d.title || stem(d.path)) : movieDisplayName(d);
}
function fmtDate(ms) {
  if (!ms) return '-';
  try { return new Date(ms).toLocaleString(); } catch (e) { return String(ms); }
}

function renderRecent(opts) {
  opts = opts || {};
  const list = $(opts.list || 'recent-list');
  const emptyId = opts.empty || 'recent-empty';
  const buckets = opts.buckets !== false;
  list.textContent = '';
  // Recent Downloads excludes in-progress items now (they get their own
  // Downloading tab, renderDownloading, so this list stays uncluttered).
  const docs = opts.docs || libraryDocs
    .filter((d) => (d.type === 'movie' || d.type === 'show') && d.path && !d.inProgress && !isPathLike((d.episodes || [])[0] || ''))
    .slice()
    .sort((a, b) => (b.dateModified || b.dateAdded || 0) - (a.dateModified || a.dateAdded || 0))
    .slice(0, 30);

  if (!docs.length) { $(emptyId).hidden = false; return; }
  $(emptyId).hidden = true;

  let lastBucket = null;
  for (const d of docs) {
    if (buckets) {
      const bucket = dateBucket(d.dateModified || d.dateAdded || 0);
      if (bucket !== lastBucket) { list.appendChild(div('lib-sect', bucket)); lastBucket = bucket; }
    }

    const titleLine = recentTitleLine(d);
    const colorName = d.type === 'show' ? (d.series || d.title || stem(d.path)) : titleLine;

    const row = div('lib-row recent');
    const thumb = div('lib-thumb');
    thumb.classList.add(d.type === 'movie' ? 'poster' : 'still'); // match art shape per type
    fillArt(thumb, artSrc(d), colorName);
    maybeLoadArt(thumb, d, colorName);
    row.appendChild(thumb);

    const body = div('lib-body');
    body.appendChild(div('lib-rowtitle', titleLine));
    const ep = recentEpLine(d);
    if (ep) body.appendChild(div('recent-eplabel', ep));
    body.appendChild(div('recent-path', d.shortPath || d.path));
    const prog = progressFor(d.path);
    if (prog && prog.duration > 0 && prog.progress > finishedWindow() && !watchedAt(prog.progress, prog.duration)) {
      const bar = div('recent-progress');
      const fill = div('fill');
      fill.style.width = Math.min(100, Math.max(0, (prog.progress / prog.duration) * 100)) + '%';
      bar.appendChild(fill);
      body.appendChild(bar);
    }
    // Issue #43: an in-progress sequential download surfaces its readiness
    // block here - buffered %, rate, ETA and a Play button gated until the
    // gate flips (live values polled from /status?mediaId=<path>).
    if (d.inProgress) body.appendChild(streamBlock(d));
    row.appendChild(body);

    // (i) details - stopPropagation so tapping it doesn't start a cast.
    const info = document.createElement('button');
    info.className = 'recent-info';
    info.setAttribute('aria-label', 'Details');
    info.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M11 7h2v2h-2zm0 4h2v6h-2zm1-9C6.48 2 2 6.48 2 12s4.48 10 10 10 10-4.48 10-10S17.52 2 12 2zm0 18c-4.41 0-8-3.59-8-8s3.59-8 8-8 8 3.59 8 8-3.59 8-8 8z"/></svg>';
    info.addEventListener('click', (e) => { e.stopPropagation(); openInfo(d, titleLine); });
    row.appendChild(info);

    if (d.inProgress) {
      row.addEventListener('click', () => streamRowClick(d, titleLine));
    } else {
      row.addEventListener('click', () => startCast(d.path, titleLine, null));
    }
    list.appendChild(row);
  }
}

// renderDownloading lists ONLY unfinished (in-progress) downloads in their own
// tab, so the Recent Downloads and Alphabetical views stay clean (user ask:
// group unfinished downloads separately). Reuses renderRecent's row builder.
function renderDownloading() {
  const docs = libraryDocs
    .filter((d) => d.inProgress && d.path)
    .slice()
    .sort((a, b) => (b.dateModified || b.dateAdded || 0) - (a.dateModified || a.dateAdded || 0));
  renderRecent({ docs, list: 'downloading-list', empty: 'downloading-empty', buckets: false });
}

// updateDownloadingTab reveals the Downloading tab (with a live count) only when
// something is actually downloading, and falls off it when the last one
// finishes. Called on every library update and stream poll.
function updateDownloadingTab() {
  const tab = $('tab-downloading');
  if (!tab) return;
  const n = libraryDocs.filter((d) => d.inProgress).length;
  tab.hidden = n === 0;
  tab.textContent = n > 0 ? 'Downloading (' + n + ')' : 'Downloading';
  if (n === 0 && libView === 'downloading') setLibTab('recent');
  else if (libView === 'downloading') renderDownloading();
}

// --- in-progress download readiness (issue #43) -----------------------------
// The Recent tab renders one readiness block per sequential in-progress
// download: buffered %, download rate, ETA, progress bar, and a Play button
// gated until the server's readiness gate flips to streamable. Initial
// values come from the library doc; live values are polled from
// /status?mediaId=<path> (the server recomputes frontier/rate/ETA per poll).

// fmtRate renders a bytes-per-second download rate ("44 KB/s", "1.2 MB/s").
function fmtRate(bps) {
  if (!isFinite(bps) || bps <= 0) return 'measuring…';
  if (bps >= 1048576) return (bps / 1048576).toFixed(1) + ' MB/s';
  if (bps >= 1024) return Math.round(bps / 1024) + ' KB/s';
  return Math.round(bps) + ' B/s';
}
// fmtEta renders a whole-seconds ETA ("~7h 08m", "~12m", "~45s").
function fmtEta(s) {
  s = Math.max(0, Math.round(s));
  if (s <= 0) return null;
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
  if (h) return '~' + h + 'h ' + String(m).padStart(2, '0') + 'm';
  if (m) return '~' + m + 'm';
  return '~' + sec + 's';
}
// streamState returns {ready, pct, etaText, rateText, pctText} from a doc or
// /status snapshot of an in-progress item.
function streamState(snap) {
  const ready = !!snap.streamable;
  const pct = Math.max(0, Math.min(100, num(snap.readiness, 0)));
  const eta = snap.etaSeconds > 0 ? fmtEta(snap.etaSeconds) : null;
  const etaText = ready ? 'Ready to play'
    : (eta ? 'Playable in ' + eta : 'Buffering - measuring download rate…');
  const rateText = fmtRate(snap.rateBps);
  return { ready, pct, etaText, rateText };
}
// streamBlock builds the readiness block for a Recent-row doc. Initial
// values come from the doc snapshot (discovery time); live values replace
// them via renderStreamInto on each /status poll.
function streamBlock(d) {
  const st = streamState(d);
  const wrap = div('stream');
  wrap.setAttribute('data-stream-path', d.path);
  const top = div('stream-top');
  const pct = div('stream-pct'); // markup (styled unit) needs innerHTML, not the
  pct.innerHTML = Math.round(st.pct) + '<span class="u">% buffered</span>'; // div() textContent, which showed raw tags
  top.appendChild(pct);
  const chip = div('stream-state ' + (st.ready ? 'ready' : 'buffering'), st.etaText);
  top.appendChild(chip);
  wrap.appendChild(top);
  const bar = div('stream-bar');
  const fill = div('fill', '');
  fill.style.width = st.pct + '%';
  if (st.ready) fill.classList.add('ok');
  bar.appendChild(fill);
  wrap.appendChild(bar);
  const meta = div('stream-meta');
  if (d.sequential) meta.appendChild(div('stream-tag', 'Sequential'));
  meta.appendChild(document.createTextNode(st.rateText));
  wrap.appendChild(meta);
  const row = div('stream-row');
  const btn = document.createElement('button');
  btn.className = 'stream-play ' + (st.ready ? '' : 'off');
  btn.innerHTML = st.ready
    ? '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg><span>PLAY</span>'
    : '<span class="spinner"></span><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg><span>BUFFERING</span>';
  row.appendChild(btn);
  row.appendChild(div('stream-hint', st.ready ? 'Download outruns playback - safe to watch' : ''));
  wrap.appendChild(row);
  return wrap;
}
// renderStreamInto refreshes one stream block in place from a live /status
// snapshot (or the doc's discovery-time values).
function renderStreamInto(path, snap) {
  const wrap = document.querySelector('[data-stream-path="' + CSS.escape(path) + '"]');
  if (!wrap) return;
  const st = streamState(snap);
  wrap.querySelector('.stream-pct').innerHTML =
    Math.round(st.pct) + '<span class="u">% buffered</span>';
  const chip = wrap.querySelector('.stream-state');
  chip.textContent = st.etaText;
  chip.classList.toggle('ready', st.ready);
  chip.classList.toggle('buffering', !st.ready);
  const fill = wrap.querySelector('.stream-bar .fill');
  fill.style.width = st.pct + '%';
  fill.classList.toggle('ok', st.ready);
  const meta = wrap.querySelector('.stream-meta');
  meta.textContent = '';
  if (snap.sequential) meta.appendChild(div('stream-tag', 'Sequential'));
  meta.appendChild(document.createTextNode(st.rateText));
  if (snap.size > 0 && snap.frontierBytes > 0) {
    const downloaded = Math.min(100, (snap.frontierBytes / snap.size) * 100);
    meta.appendChild(document.createTextNode(' · ' + Math.round(downloaded) + '% downloaded'));
  }
  const btn = wrap.querySelector('.stream-play');
  btn.classList.toggle('off', !st.ready);
  btn.innerHTML = st.ready
    ? '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg><span>PLAY</span>'
    : (st.etaText.indexOf('measuring') >= 0
        ? '<span class="spinner"></span><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg><span>BUFFERING</span>'
        : '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg><span>BUFFERING</span>');
  const hint = wrap.querySelector('.stream-hint');
  hint.textContent = st.ready ? 'Download outruns playback - safe to watch' : '';
}
// streamRowClick gates the Recent-row tap: ready items cast normally;
// buffering ones explain the gate instead of failing at load.
function streamRowClick(d, title) {
  const st = streamState(d);
  if (st.ready) { startCast(d.path, title, null); return; }
  toast('Still downloading - ' + (st.etaText === 'Ready to play' ? 'playable soon' : st.etaText.toLowerCase()));
}
// streamPollTimer keeps visible in-progress rows live while the Recent tab
// is shown (the server recomputes frontier/rate/ETA on every /status poll).
let streamPollTimer = null;
function startStreamPoll() {
  stopStreamPoll();
  streamPollTimer = setInterval(refreshStreamRows, 6000);
  refreshStreamRows();
}
function stopStreamPoll() {
  if (streamPollTimer) { clearInterval(streamPollTimer); streamPollTimer = null; }
}
async function refreshStreamRows() {
  const paths = [];
  document.querySelectorAll('[data-stream-path]').forEach((el) => {
    const p = el.getAttribute('data-stream-path');
    if (p && paths.indexOf(p) < 0) paths.push(p);
  });
  if (!paths.length) return;
  for (const p of paths) {
    try {
      const j = await jget('/status?mediaId=' + encodeURIComponent(p));
      if (j.success && j.inProgressStream) renderStreamInto(p, j.inProgressStream);
    } catch (e) { /* next poll */ }
  }
}

// Recent-item details sheet. The library docs carry path + dates but NO file
// size, so size is intentionally omitted (would need a new server field).
let infoDoc = null; // the doc the details sheet is showing (for "Hide")
function openInfo(d, title) {
  closeSheets();
  infoDoc = d;
  infoPath = d.path;
  $('info-title').textContent = title || recentTitleLine(d);
  const body = $('info-body');
  body.textContent = '';
  const add = (k, v) => {
    const row = div('info-row');
    row.appendChild(div('info-k', k));
    row.appendChild(div('info-v', v));
    body.appendChild(row);
  };
  const ep = recentEpLine(d);
  if (ep) add('Episode', ep);
  add('File path', d.path || '-');
  add('Date modified', fmtDate(d.dateModified || d.dateAdded));
  $('info-hide').hidden = false;
  $('view-info').hidden = false;
  document.body.classList.add('no-scroll');
  saveViewState();
}

// "Hide from library" (issue 34): the server's durable hide list removes the
// clip from the library now and keeps it out of every future scan and
// restart, until it is un-hidden in Settings -> Hidden items. hidePaths is the
// shared core: a movie hides one path; a series/season/episode hides the set of
// episode paths behind it (a group has no single path of its own). Returns how
// many paths the server confirmed hidden; a partial failure still hides the
// rest and drops those from the local view.
async function hidePaths(paths) {
  const list = [...new Set((paths || []).filter(Boolean))];
  if (!list.length) return 0;
  let ok = 0;
  for (const p of list) {
    try {
      const j = await jget('/library/hide?path=' + encodeURIComponent(p));
      if (j && j.success) { ok++; hiddenPaths.add(p); }
    } catch (e) { /* keep going - a partial failure still hides the rest */ }
  }
  if (ok) {
    const drop = new Set(list);
    libraryDocs = libraryDocs.filter((d) => !drop.has(d.path));
    showGroups = groupShows();
  }
  return ok;
}

// askConfirm gates a destructive action behind the shared confirm modal so an
// accidental tap does nothing (issue #34): the bulk-hide controls sit right next
// to Play and are easy to mis-hit, and hiding removes items from the library.
// onOk runs only when the user confirms.
let confirmOkFn = null;
function askConfirm(title, message, okLabel, onOk) {
  $('confirm-title').textContent = title || 'Are you sure?';
  $('confirm-msg').textContent = message || '';
  $('confirm-ok').textContent = okLabel || 'Confirm';
  confirmOkFn = onOk || null;
  $('confirm-modal').hidden = false;
}
function closeConfirm() { $('confirm-modal').hidden = true; confirmOkFn = null; }
$('confirm-ok').addEventListener('click', () => { const fn = confirmOkFn; closeConfirm(); if (fn) fn(); });
$('confirm-cancel').addEventListener('click', closeConfirm);
$('confirm-modal').addEventListener('click', (e) => {
  if (e.target === $('confirm-modal') || e.target.classList.contains('modal-scrim')) closeConfirm();
});

// Hide a single clip (a movie row's eye-slash, or the detail sheet's button).
async function hideFromLibrary(path) {
  const ok = await hidePaths([path]);
  if (!ok) { toast('Could not hide this clip'); return; }
  toast('Hidden - it stays out of future scans');
  closeSheets();
  renderLibrary();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  renderContinue();
}

// Hide a whole series group (its library-row eye-slash): every episode path is
// put on the durable hide list, so the series leaves the library and no future
// scan re-adds it. Un-hide the episodes from Settings -> Hidden items.
async function hideSeriesFromLibrary(g) {
  if (!g || !g.episodes || !g.episodes.length) return;
  const ok = await hidePaths(g.episodes.map((e) => e.path));
  if (!ok) { toast('Could not hide this series'); return; }
  toast('Hidden ' + ok + ' episode' + (ok === 1 ? '' : 's'));
  closeSheets();
  renderLibrary();
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  renderContinue();
}

// Hide one season inside the open series view (a season header's eye-slash).
// Any remaining seasons re-render in place; an emptied series drops back to
// the library.
async function hideSeasonFromSeries(g, season, label) {
  const scope = String(season == null ? '' : season);
  const eps = g.episodes.filter((e) => scope === '' ? true : String(e.season) === scope);
  const ok = await hidePaths(eps.map((e) => e.path));
  if (!ok) { toast('Could not hide ' + (label || 'this season')); return; }
  toast('Hidden ' + (label || 'season') + ' (' + ok + ')');
  reopenSeriesOrBack(g.series);
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  renderContinue();
}

// Hide one episode inside the open series view (an episode row's eye-slash) -
// also the escape hatch when a folder is mis-grouped as a series and the user
// just wants the stray clips gone.
async function hideEpisodeFromSeries(g, path) {
  const ok = await hidePaths([path]);
  if (!ok) { toast('Could not hide this episode'); return; }
  toast('Hidden - it stays out of future scans');
  reopenSeriesOrBack(g.series);
  if (libView === 'recent') renderRecent();
  updateDownloadingTab();
  renderContinue();
}

// After hiding inside the series view, re-render the library underneath and
// either re-open the series (from the freshly grouped data, without the hidden
// rows) or fall back to the library when nothing is left - mirroring the back
// arrow so the route and title stay consistent.
function reopenSeriesOrBack(key) {
  renderLibrary();
  const g = showGroups.find((x) => x.series === key);
  if (g && g.episodes.length) {
    currentSeriesGroup = g;
    showSeries(g);
  } else {
    seriesKey = null;
    currentSeriesGroup = null;
    showView('library');
    syncRoute();
  }
}

$('info-hide').addEventListener('click', () => {
  if (infoDoc && infoDoc.path) hideFromLibrary(infoDoc.path);
});

function setLibTab(tab) {
  if (searchQuery.trim()) tab = 'library';
  if (tab === 'downloading' && $('tab-downloading').hidden) tab = 'recent'; // tab gone: nothing downloading
  libView = tab;
  $('tab-library').classList.toggle('active', tab === 'library');
  $('tab-recent').classList.toggle('active', tab === 'recent');
  $('tab-downloading').classList.toggle('active', tab === 'downloading');
  $('lib-main').hidden = tab !== 'library';
  $('lib-recent').hidden = tab !== 'recent';
  $('lib-downloading').hidden = tab !== 'downloading';
  if (tab === 'recent' || tab === 'downloading') {
    if (tab === 'downloading') renderDownloading(); else renderRecent();
    // Live readiness polling for visible in-progress rows (issue #43).
    if (document.querySelector('[data-stream-path]')) startStreamPoll();
  } else {
    stopStreamPoll();
  }
  setDocTitle(); // "Recent Downloads" / "Search" / bare "Upcast" per tab + query
  saveViewState();
}
$('tab-library').addEventListener('click', () => setLibTab('library'));
$('tab-recent').addEventListener('click', () => setLibTab('recent'));
$('tab-downloading').addEventListener('click', () => setLibTab('downloading'));

// --- search UI ---------------------------------------------------------------

function openSearch() {
  showView('library');
  $('searchbar').hidden = false;
  setDocTitle(); // the search screen is now up: "Search · Upcast"
  $('search-input').focus();
  saveViewState();
}
function closeSearch() {
  $('searchbar').hidden = true;
  if (searchQuery) { searchQuery = ''; $('search-input').value = ''; renderLibrary(); }
  setDocTitle(); // back to the plain library/recent title
  saveViewState();
}
$('search-btn').addEventListener('click', () => {
  if ($('searchbar').hidden) openSearch(); else closeSearch();
});
$('search-input').addEventListener('input', () => {
  searchQuery = $('search-input').value;
  setLibTab('library');
  renderLibrary();
  saveViewState();
});
$('search-clear').addEventListener('click', () => {
  searchQuery = '';
  $('search-input').value = '';
  $('search-input').focus();
  renderLibrary();
  setDocTitle(); // query cleared but the search bar stays open: "Search · Upcast"
  saveViewState();
});
$('search-input').addEventListener('keydown', (e) => { if (e.key === 'Escape') closeSearch(); });

// --- series view ------------------------------------------------------------

// --- series hero slideshow --------------------------------------------------
// The hero crossfades through the series poster and then each per-episode still.
// Two layers (#ssl-a/#ssl-b) alternate; images load async and join the rotation
// as they arrive. Runs only while the same series stays open.
let seriesSlideTimer = null;
function stopSeriesSlideshow() {
  if (seriesSlideTimer) { clearInterval(seriesSlideTimer); seriesSlideTimer = null; }
}
function paintSlide(slot, dataUrl) {
  const bg = slot.querySelector('.ssl-bg');
  const fg = slot.querySelector('.ssl-fg');
  if (bg) bg.src = dataUrl;
  if (fg) fg.src = dataUrl;
}
async function startSeriesSlideshow(g) {
  if (!artOnDemand) return; // /art disabled: keep the placeholder
  const slots = [$('ssl-a'), $('ssl-b')];
  const ph = $('series-art-ph');
  const wrap = $('series-art-wrap');
  const slides = [];
  let cur = -1, idx = -1;
  const advance = () => {
    if (currentSeriesGroup !== g || !slides.length) return;
    idx = (idx + 1) % slides.length;
    const next = cur === 0 ? 1 : 0;
    paintSlide(slots[next], slides[idx]);
    slots[next].classList.add('show');
    if (cur >= 0) slots[cur].classList.remove('show');
    cur = next;
    ph.hidden = true; wrap.style.background = '';
  };
  const addSlide = (dataUrl) => {
    if (!dataUrl || currentSeriesGroup !== g) return;
    slides.push(dataUrl);
    if (slides.length === 1) advance(); // show the poster the moment it lands
    else if (slides.length === 2 && !seriesSlideTimer) {
      seriesSlideTimer = setInterval(() => {
        if (currentSeriesGroup === g) advance(); else stopSeriesSlideshow();
      }, 5000);
    }
  };
  // 1) the whole-show poster first
  const headDoc = g.episodes[0] && g.episodes[0].doc;
  if (headDoc && headDoc.art_seriesPoster) addSlide(b64Art(headDoc.art_seriesPoster));
  else if (headDoc) {
    const hp = headDoc.path || headDoc.shortPath || '';
    if (hp) {
      try {
        const r = await jget('/art?path=' + encodeURIComponent(hp) + '&role=seriesPoster');
        if (r && r.success && r.art) { headDoc.art_seriesPoster = r.art; addSlide(b64Art(r.art)); }
      } catch (e) { /* ignore */ }
    }
  }
  // 2) then each per-episode still, in order (capped so a long season is bounded)
  for (const e of g.episodes.slice(0, 14)) {
    if (currentSeriesGroup !== g) return;
    const p = (e.doc && (e.doc.path || e.doc.shortPath)) || e.path || '';
    if (!p) continue;
    let still = (e.doc && e.doc.screenshotBase64) ? b64Art(e.doc.screenshotBase64) : '';
    if (!still) {
      try {
        const r = await jget('/art?path=' + encodeURIComponent(p));
        if (r && r.success && r.art) { if (e.doc) e.doc.screenshotBase64 = r.art; still = b64Art(r.art); }
      } catch (er) { /* ignore */ }
    }
    addSlide(still);
  }
}

function showSeries(g) {
  seriesKey = g.series;
  currentSeriesGroup = g;
  updateWatchAllButton(g);
  const shBtn = $('shuffle-all');
  if (shBtn) shBtn.hidden = !(g && g.episodes && g.episodes.length > 1); // nothing to shuffle for a lone episode

  // Hero: a crossfading slideshow, the series poster first then each per-episode
  // still (startSeriesSlideshow). The series name is overlaid on the image; on
  // touch it is dropped from the app bar (CSS) to save that width.
  const wrap = $('series-art-wrap');
  const ph = $('series-art-ph');
  $('series-name').textContent = g.series;
  stopSeriesSlideshow();
  $('ssl-a').classList.remove('show');
  $('ssl-b').classList.remove('show');
  ph.hidden = false;
  wrap.style.background = calculateColor(g.series);
  startSeriesSlideshow(g);
  $('series-meta').textContent = showSummaryLine(g);

  const list = $('episode-list');
  list.textContent = '';
  // Per-season episode counts so the "hide whole season" bulk control only
  // appears when a season really groups more than one episode. A single clip
  // mis-grouped as a series/season (e.g. a date-stamped one-off like
  // "Lounge B - 4-1-2021,") then shows only its per-episode hide, not a
  // nonsensical "hide the whole season" (issue #34).
  const seasonCounts = {};
  g.episodes.forEach((e) => { const k = e.season || ''; seasonCounts[k] = (seasonCounts[k] || 0) + 1; });
  let lastSeason;
  g.episodes.forEach((e, idx) => {
    // Season-header grouping: emit a "Season N" row (with its own "watch all in
    // order" play button) when the season changes in the ordered episode loop.
    const seasonKey = e.season || '';
    if (seasonKey !== lastSeason) {
      lastSeason = seasonKey;
      const label = seasonKey ? 'Season ' + num(seasonKey, seasonKey) : 'Episodes';
      const hdr = div('season-header');
      hdr.appendChild(div('season-name', label));
      const btns = div('season-btns');
      // Hide the whole season (issue #34): every episode under this header goes
      // on the durable hide list. Placed left of Play so a mis-tap plays. Shown
      // only when the season has more than one episode; for a lone clip the
      // per-episode hide below is the right (and only) control.
      if (seasonCounts[seasonKey] > 1) {
        btns.appendChild(makeHideButton('season-hide', 'Hide ' + label + ' from library', () => {
          askConfirm('Hide ' + label + '?',
            'This hides all ' + seasonCounts[seasonKey] + ' episodes and keeps them out of future scans. Restore them anytime from Settings > Hidden items.',
            'Hide ' + label, () => hideSeasonFromSeries(g, seasonKey, label));
        }));
      }
      const play = document.createElement('button');
      play.className = 'season-play';
      play.setAttribute('aria-label', 'Watch ' + label + ' in order');
      play.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>';
      play.addEventListener('click', (ev) => { ev.stopPropagation(); watchAll(g, seasonKey); });
      btns.appendChild(play);
      hdr.appendChild(btns);
      list.appendChild(hdr);
    }

    const row = div('ep-row');
    const thumb = div('ep-thumb');
    const epNum = (e.epNums && e.epNums.length) ? String(num(e.epNums[0], e.epNums[0])) : String(idx + 1);
    fillArt(thumb, artSrc(e.doc), g.series, epNum);
    maybeLoadArt(thumb, e.doc, g.series, epNum);
    row.appendChild(thumb);

    const add = document.createElement('button');
    add.className = 'lib-add ep-add';
    add.setAttribute('aria-label', 'Add to playlist');
    add.title = 'Add to playlist';
    add.innerHTML = '<svg viewBox="0 0 24 24"><path d="M19 13h-6v6h-2v-6H5v-2h6V5h2v6h6v2z"/></svg>';
    add.addEventListener('click', (ev) => {
      ev.stopPropagation();
      addToPlaylistFromLibrary(e.path, g.series + ' · ' + epLabel(e, idx));
    });
    row.appendChild(add);

    // Per-episode hide (issue #34): the finest-grained control, and the way out
    // when a folder is mis-grouped as a series - hide the stray clips one by one.
    row.appendChild(makeHideButton('lib-hide ep-hide', 'Hide from library', () => hideEpisodeFromSeries(g, e.path)));

    const main = div('ep-main');
    // Issue #35: a show episode with no resolved title renders a clean
    // "Episode NN" - NEVER the filename stem (the parsed title is sanitized
    // server-side, so e.title is '' for junk release tags like "ATVP").
    const epName = e.title || '';
    const epn = (e.epNums && e.epNums.length) ? pad2(e.epNums[0]) : pad2(idx + 1);
    main.appendChild(div('ep-label', 'Episode ' + epn + (epName ? ': ' + epName : '')));
    const prog = progressFor(e.path);
    const bar = div('ep-progress');
    const fill = div('fill');
    const pct = (prog && prog.duration > 0) ? Math.min(100, Math.max(0, (prog.progress / prog.duration) * 100)) : 0;
    fill.style.width = pct + '%';
    bar.appendChild(fill);
    main.appendChild(bar);
    row.appendChild(main);

    row.addEventListener('click', () => startCast(e.path, g.series + ' · ' + epLabel(e, idx), null));
    attachRowActions(row, 'Episode ' + epn + (epName ? ': ' + epName : ''), [
      { label: 'Add to playlist', onSelect: () => addToPlaylistFromLibrary(e.path, g.series + ' · ' + epLabel(e, idx)) },
      { label: 'Hide from library', danger: true, onSelect: () => hideEpisodeFromSeries(g, e.path) },
    ]);
    list.appendChild(row);
  });
  $('series-status').textContent = g.episodes.length ? '' : 'No episodes found.';
  showView('series');
  saveViewState();
}

// Watch All: play the series (or a chosen season) in order. Loads the
// first-unwatched episode; the SERVER drives every advance after that.
// The start path is resolved by the SERVER (/watch-all) over the FULL
// progress store - the local recentWatched fallback only sees the 5 most
// recent rows, so a long series would silently restart at episode 1.
// A season scope rides the load (/load-media?season=N) so the server stops
// the chain at the season boundary.
async function watchAll(g, season) {
  if (!g || !g.episodes.length) return;
  let eps = g.episodes;
  const scope = (season != null && season !== '') ? String(season) : '';
  if (scope) {
    const filtered = eps.filter((e) => String(e.season) === scope);
    if (filtered.length) eps = filtered;
  }
  let target = null;
  if (g.normalizedName) {
    try {
      const q = 'series=' + encodeURIComponent(g.normalizedName) +
        (scope ? '&season=' + encodeURIComponent(scope) : '');
      const j = await jget('/watch-all?' + q);
      if (j && j.success && j.path) target = g.episodes.find((e) => e.path === j.path) || null;
    } catch (e) { /* server busy - fall back to the local estimate below */ }
  }
  if (!target) target = seriesResumeState(eps).target; // server unreachable: same first-not-finished estimate the label uses
  if (!target) return;
  startCast(target.path, g.series + ' · ' + epLabel(target, g.episodes.indexOf(target)), null, scope || null);
}

// Reflect resume-vs-fresh on the top "Watch All" button so the verb matches
// what a tap actually does (the server resumes the first not-finished episode).
// Fresh/finished series: "Watch All". Mid-series: "Resume" + the episode and,
// when we left off inside it, the timestamp.
function updateWatchAllButton(g) {
  const btn = $('watch-all');
  if (!btn) return;
  const main = btn.querySelector('.wa-main');
  const sub = btn.querySelector('.wa-sub');
  if (!main || !sub) return;
  const eps = (g && g.episodes) || [];
  const st = seriesResumeState(eps);
  if (st.resume && st.target) {
    const lbl = epLabel(st.target, g.episodes.indexOf(st.target));
    const time = st.started ? ' · ' + fmt(st.position) : '';
    main.textContent = 'Resume';
    sub.textContent = lbl + time;
    btn.setAttribute('aria-label',
      'Resume ' + g.series + ' at ' + lbl + (st.started ? ', ' + fmt(st.position) : ''));
    btn.classList.add('is-resume');
  } else {
    main.textContent = 'Watch All';
    sub.textContent = '';
    btn.setAttribute('aria-label', 'Watch ' + (g ? g.series : '') + ' from the beginning');
    btn.classList.remove('is-resume');
  }
}

// --- resume positions --------------------------------------------------------

// The "basically finished" window - one server-owned constant (issue #12
// close-out): /status.finishedWindow, so Continue-watching membership and
// resume restart agree with the session writer's zeroing. The 30s fallback
// only covers a status snapshot that hasn't arrived yet (the server's
// default is also 30).
function finishedWindow() {
  return (lastStatus && lastStatus.finishedWindow) || 30;
}
// The watched rule, the server's (watched.Finished via /status.finishedFraction + finishedWindow)
// and the TV's: 90% in (the credits), within the last finishedWindow() seconds, or the original
// app's end-of-title zero (under 1s).
function finishedFraction() {
  return (lastStatus && lastStatus.finishedFraction) || 0.9;
}
function watchedAt(progress, duration) {
  return duration > 0 && (progress < 1 || progress >= duration * finishedFraction() || progress >= duration - finishedWindow());
}

// Progress DB first (cross-device), localStorage only as a first-run fallback.
async function resumeFor(path) {
  try {
    const j = await jget('/progress?mediaId=' + encodeURIComponent(path));
    if (j.success && j.progress > 0) {
      const d = j.duration || 0;
      if (watchedAt(j.progress, d)) return 0; // watched: start over
      return j.progress;
    }
  } catch (e) { /* fall through */ }
  const v = parseFloat(localStorage.getItem(LS_RESUME + path));
  if (isFinite(v) && v > 0) {
    const doc = docForPath(path);
    const d = (doc && doc.duration) || 0;
    if (watchedAt(v, d)) return 0;
    return v;
  }
  return 0;
}

function progressFor(path) {
  const hit = recentWatched.find((p) => p.path === path);
  if (hit && hit.duration > 0 && hit.progress > 0) return hit;
  const v = parseFloat(localStorage.getItem(LS_RESUME + path));
  return isFinite(v) && v > 0 ? { progress: v, duration: 0 } : null;
}

let lastSaveAt = 0;
function saveResume(path, t, duration) {
  if (!path) return;
  const now = Date.now();
  if (now - lastSaveAt < 10000) return; // throttled: ~1 write per 10s
  lastSaveAt = now;
  localStorage.setItem(LS_RESUME + path, String(t));
  jget('/set-progress?mediaId=' + encodeURIComponent(path) +
    '&seconds=' + Math.floor(t) + '&duration=' + Math.floor(duration || 0))
    .catch(() => {});
  noteProgress(path, t, duration); // keep Continue-watching + tile progress live
}

// --- live Continue-watching / tile progress (issue #106) ---------------------
// Fold a live playback position into recentWatched and refresh the outer views,
// so Continue watching and the library-tile progress bars track playback without
// waiting for the next server /progress pull. Moves the item to the FRONT
// (most-recent) so a freshly-started title joins Continue watching in place.
function noteProgress(path, progress, duration) {
  if (!path || !(duration > 0)) return;
  const i = recentWatched.findIndex((p) => p.path === path);
  const row = i >= 0 ? recentWatched.splice(i, 1)[0] : { path };
  row.progress = progress;
  row.duration = duration;
  row.lastWatched = Date.now(); // ms, matching the server's UnixMilli lastWatched
  recentWatched.unshift(row);
  refreshContinueUI();
}
// Move an already-known item to the front at play-start (no duration needed yet)
// so a resumed title jumps to the head of Continue watching immediately.
function promoteContinue(path) {
  if (!path) return;
  const i = recentWatched.findIndex((p) => p.path === path);
  if (i > 0) { const row = recentWatched.splice(i, 1)[0]; row.lastWatched = Date.now(); recentWatched.unshift(row); }
  else if (i === 0) { recentWatched[0].lastWatched = Date.now(); }
  refreshContinueUI();
}
// Cheap re-render of the progress-bearing surfaces (Continue row + outer tiles).
function refreshContinueUI() {
  renderContinue();
  updateOuterProgress();
}

// --- persisted view state (F5 restore) ----------------------------------------
// Every navigable bit of the UI is captured as one JSON descriptor in
// sessionStorage ('upcast.pwa.view'): it survives a reload (F5) and dies with
// the tab. The durable part (last tab) is ALSO mirrored to localStorage so a
// brand-new tab opens on the last-used tab. sessionStorage stays the AUTHORITY
// for F5 restore; issue #106 adds a thin address-bar router ON TOP (the routing
// block below) that reflects the current screen in location.hash and wires the
// browser Back button - it never drives restore and degrades to this descriptor.
// The server stays the authority for a remote session (restore reconciles
// against /status), and every layer degrades gracefully when its data is gone.

const VIEW_STATE_VERSION = 1;

function pageScrollTop() {
  const se = document.scrollingElement || document.documentElement;
  return se ? se.scrollTop : 0;
}
function setPageScrollTop(y) {
  const se = document.scrollingElement || document.documentElement;
  if (!se) return;
  // Clamp to the document height (the list may be shorter after a reload).
  se.scrollTop = Math.min(Math.max(0, y), Math.max(0, se.scrollHeight - se.clientHeight));
}

// Capture the CURRENT module state as a plain JSON-able descriptor. A player
// is only recorded while the player screen is open - a minimized session keeps
// the mini-bar behaviour the /status poll already provides.
function serializeViewState() {
  const view = $('view-player').hidden === false ? 'player'
    : $('view-series').hidden === false ? 'series' : 'library';
  let player = null;
  if (view === 'player' && playerCtx) {
    player = {
      path: playerCtx.path,
      title: playerCtx.title,
      local: !!localMode,
      pos: Math.floor(localMode ? (localVideo.currentTime || 0) : lastPos),
      dur: Math.floor(localMode ? (localVideo.duration || 0) : lastDur),
    };
  }
  return {
    v: VIEW_STATE_VERSION,
    view,
    tab: libView,
    search: searchQuery,
    seriesKey,
    sheet: $('view-devices').hidden === false ? 'devices'
      : $('view-info').hidden === false ? 'info'
      : $('view-settings').hidden === false ? 'settings' : null,
    infoPath,
    scroll: pageScrollTop(),
    player,
  };
}

function writeViewState(s) {
  try {
    sessionStorage.setItem(LS_VIEW, JSON.stringify(s));
    localStorage.setItem(LS_LASTTAB, s.tab);
  } catch (e) { /* storage may be unavailable (private mode) - degrade silently */ }
}

let viewSaveTimer = null;
// Throttled write: navigation bursts (tab → series → episode) coalesce into one.
function saveViewState() {
  if (restoringView) return; // boot restore re-runs the setters below
  if (viewSaveTimer) return;
  viewSaveTimer = setTimeout(() => { viewSaveTimer = null; writeViewState(serializeViewState()); }, 250);
}
// Immediate write for pagehide/visibilitychange and the end of restore.
function flushViewState() {
  if (viewSaveTimer) { clearTimeout(viewSaveTimer); viewSaveTimer = null; }
  writeViewState(serializeViewState());
}
function clearViewState() {
  if (viewSaveTimer) { clearTimeout(viewSaveTimer); viewSaveTimer = null; }
  try { sessionStorage.removeItem(LS_VIEW); } catch (e) { /* ignore */ }
}

// Re-apply the saved descriptor against REAL loaded data (called from boot()
// once the library and the first /status poll are in). Every layer is
// stale-guarded: an unknown series key, a missing file, a dead remote session
// or a corrupt descriptor degrades to the nearest valid view - never a crash.
function restoreViewState() {
  let s = null;
  try { s = JSON.parse(sessionStorage.getItem(LS_VIEW) || 'null'); }
  catch (e) { s = null; }
  if (!s || s.v !== VIEW_STATE_VERSION) {
    // Nothing saved (or an older/future descriptor): open the last-used tab.
    const lt = localStorage.getItem(LS_LASTTAB);
    if (lt === 'recent') setLibTab('recent');
    return;
  }
  restoringView = true;
  let shown = false; // whether a non-default view was re-applied below
  try {
    // Tab + search: a search forces the library tab (same rule as setLibTab).
    if (typeof s.search === 'string' && s.search) {
      searchQuery = s.search;
      $('search-input').value = s.search;
      $('searchbar').hidden = false;
      renderLibrary();
    } else if (s.tab === 'recent') {
      setLibTab('recent');
    }

    // Series drill-down (stale key → library).
    if (s.view === 'series' && s.seriesKey) {
      const g = showGroups.find((x) => x.series === s.seriesKey);
      if (g) { showSeries(g); shown = true; }
    }

    // Sheets - only the ones safe to rebuild from data (device discovery
    // re-runs, the info sheet re-reads its doc). Transient dialogs (resume
    // prompt, toasts) are deliberately not restored.
    if (s.sheet === 'devices') showDevices();
    else if (s.sheet === 'settings') openSettings();
    else if (s.sheet === 'info' && s.infoPath) {
      const doc = docForPath(s.infoPath);
      if (doc) openInfo(doc, recentTitleLine(doc));
    }

    // Player: a LOCAL session resumes from the saved position; a REMOTE one is
    // reconciled against /status - the server is the authority, and a cast
    // that ended while we were away is never resurrected.
    if (s.view === 'player' && s.player && s.player.path) {
      if (s.player.local) {
        if (docForPath(s.player.path)) {
          const start = (s.player.pos > 0) ? s.player.pos : 0;
          enterLocalPlayer({ path: s.player.path, title: s.player.title || stem(s.player.path) }, start);
          shown = true;
        }
      } else if (lastStatus && lastStatus.sessionId) {
        restorePlayer();
        shown = true;
      }
    }

    // Scroll (clamped) - relevant to the library/series lists only.
    if (s.view !== 'player' && typeof s.scroll === 'number' && s.scroll > 0) {
      setPageScrollTop(s.scroll);
    }

    // Fall back to the library when the saved view could not be rebuilt (its
    // media/series is gone, or a remote session died while we were away) - and
    // undo the pre-paint body stamp so the appbar/decorations match.
    if (!shown) showView('library');
  } finally {
    restoringView = false;
    flushViewState(); // re-persist the (possibly corrected) view
    document.documentElement.removeAttribute('data-view'); // pre-paint stamp done
  }
}

// --- address-bar routing (issue #106) ----------------------------------------
// Reflect the current screen in the URL and make the browser Back button
// navigate WITHIN the app. Hash routes, namespaced under '#/':
//   '#/'              library
//   '#/series/<key>'  a series
//   '#/player/<path>' the player (cast or local)
// The QR '#pair?...' bootstrap (parsePairHash) is NOT ours: every function here
// bails on a pair fragment. Routing never fights the F5 view-restore - it is
// suppressed while restore runs (restoringView) and while WE apply a popped
// route (routingInternal); boot resyncs the URL to the restored screen with
// replaceState (syncRoute), never a new entry.
let routingInternal = false; // true while applyRoute() drives a view change

function hashIsPair() { return (location.hash || '').lastIndexOf('#pair', 0) === 0; }

// The route descriptor for whatever is on screen right now.
function currentViewState() {
  if ($('view-player').hidden === false && playerCtx) return { view: 'player', path: playerCtx.path };
  if ($('view-series').hidden === false && seriesKey) return { view: 'series', key: seriesKey };
  return { view: 'library' };
}
function routePath(s) {
  if (s && s.view === 'player' && s.path) return '#/player/' + encodeURIComponent(s.path);
  if (s && s.view === 'series' && s.key) return '#/series/' + encodeURIComponent(s.key);
  return '#/';
}
function routeURL(s) { return location.pathname + location.search + routePath(s); }

// pushRoute: a new history entry for a forward drill-down (library→series→player).
function pushRoute() {
  if (routingInternal || restoringView || hashIsPair()) return;
  const s = currentViewState();
  try { history.pushState(s, '', routeURL(s)); } catch (e) { /* routing is best-effort */ }
}
// syncRoute: rewrite the CURRENT entry to match the on-screen view (returning to
// a shallower screen, or resyncing after restore) - no new entry, so Back never
// "re-opens" a screen the user just left.
function syncRoute() {
  if (routingInternal || restoringView || hashIsPair()) return;
  setDocTitle(); // keep the tab title in step with the resynced screen (issue #106)
  const s = currentViewState();
  try { history.replaceState(s, '', routeURL(s)); } catch (e) { /* best-effort */ }
}
// openSeries: the FORWARD navigation (tapping a series) - drill in and push a
// history entry. showSeries() itself stays route-free so restore/minimize can
// reuse it without stacking entries.
function openSeries(g) { showSeries(g); pushRoute(); }

// popstate: the user pressed Back/Forward - reconcile the app view to the URL.
// Never re-pushes (routingInternal guards the nav functions' own route calls).
function applyRoute() {
  if (hashIsPair()) return; // the pair bootstrap owns this fragment
  const h = location.hash || '';
  routingInternal = true;
  try {
    if (h.lastIndexOf('#/player/', 0) === 0) {
      if ($('view-player').hidden) {
        if (localMode && playerCtx) restoreLocalPlayer();
        else if (lastStatus && lastStatus.sessionId) restorePlayer();
        else { // the session/local player is gone - fall back and correct the URL
          showView('library');
          try { history.replaceState({ view: 'library' }, '', routeURL({ view: 'library' })); } catch (e) { /* best-effort */ }
        }
      }
    } else if (h.lastIndexOf('#/series/', 0) === 0) {
      if ($('view-player').hidden === false) { localMode ? minimizeLocal() : minimizePlayer(); }
      const key = decodeURIComponent(h.slice('#/series/'.length));
      const g = showGroups.find((x) => x.series === key);
      if (g) showSeries(g); else showView('library');
    } else {
      // Library root.
      if ($('view-player').hidden === false) { localMode ? minimizeLocal() : minimizePlayer(); }
      seriesKey = null; currentSeriesGroup = null;
      showView('library');
    }
  } catch (e) { /* never let a route change throw */ }
  finally { routingInternal = false; }
}
window.addEventListener('popstate', applyRoute);

// --- cast flow ----------------------------------------------------------------

// castSessionActive reports whether a cast session is live to a known device -
// the state right after the user cast something: a TV we joined (currentDevice)
// plus a server session id on /status. Not local playback, and not an idle
// picker. Used to route a library tap straight to the connected TV (issue #106).
function castSessionActive() {
  return !localMode && !!currentDevice && !!(lastStatus && lastStatus.sessionId);
}

// Sticky cast target: the last target the user deliberately picked - a TV
// friendly name, or LOCAL_TARGET for "This device" - is remembered so the next
// thing they play reconnects there with NO picker. It changes only when the user
// picks a different target; a TV that is merely off is KEPT (it may just need
// turning on) and reconnects once it is back. preferredTarget reads it,
// setPreferredTarget records a pick.
function preferredTarget() {
  try { return localStorage.getItem(LS_LASTDEV) || null; } catch (e) { return null; }
}
function setPreferredTarget(t) {
  try { localStorage.setItem(LS_LASTDEV, t); } catch (e) { /* private mode: sticky is best-effort */ }
}

// The host connection is "stale" when it has not been reached recently (a drop,
// or no ping) OR the app was backgrounded for a long while. In those cases the
// sticky target may no longer be valid after a disconnect / no ping, a long
// BACKGROUND, or a long FOREGROUND idle (no play + no interaction for AWAY_MS -
// awayLong is set by the interaction handler on the first touch after the lull),
// so the next cast re-asks which host to play on instead of silently
// reconnecting (user request).
function connectionStale() {
  return awayLong || !lastContactAt || (Date.now() - lastContactAt) > STALE_CONTACT_MS;
}

function startCast(path, title, startTime, season) {
  if (!shuffleActive(path)) clearShuffle(); // playing anything outside the shuffle set ends shuffle
  pendingCast = { path, title, startTime, season };
  const pref = preferredTarget();
  // Sticky "This device" wins outright: the user chose local playback, so NEVER
  // auto-cast, even if a stale or warmed TV session is still around. Checked
  // before the live-session path so local can't be hijacked by a lingering cast.
  if (pref === LOCAL_TARGET) {
    dlog('startCast: sticky "This device" → play locally', path);
    pickLocalDevice();
    return;
  }
  // Stale host connection (disconnected / no ping) or returning after a long time
  // away: re-confirm which host to play on, instead of assuming the sticky target
  // or a lingering session that may be gone.
  if (connectionStale()) {
    dlog('startCast: connection stale (away/disconnected) → ask which host', path);
    awayLong = false; // one-shot: the picker that follows re-confirms the target
    showDevices();
    return;
  }
  // Issue #106: with a cast session already live, tapping a library title plays
  // it straight to the connected TV - no device picker. Reuse the normal cast
  // LOAD path (pickDevice); join is idempotent server-side, so re-picking the
  // current device just LOADs the new media.
  if (castSessionActive()) {
    dlog('startCast: cast session live → load to connected device', currentDevice, path);
    pickDevice(currentDevice);
    return;
  }
  // Sticky TV: reconnect to the remembered TV without prompting (pickDevice
  // clears it and falls back to the picker only if it is off or gone).
  if (pref) {
    dlog('startCast: sticky TV → reconnect', pref, path);
    pickDevice(pref);
    return;
  }
  dlog('startCast: no session and no sticky target → open device picker', path);
  showDevices();
}

// openTransportDevices: the in-player cast/device button (issue #109). It opens
// the SAME picker as the header button, but first arms pendingCast with the
// current item AND its live position so whichever target the user then picks
// hands off seamlessly - a TV resumes there (pickDevice), or "This device"
// resumes locally (pickLocalDevice). The position source is the live <video>
// clock in local mode, or the last polled /status position while casting; the
// season scope (season-scoped Watch All) is carried through so the server keeps
// auto-advancing within the same scope on the new target.
function openTransportDevices() {
  if (playerCtx) {
    const pos = localMode
      ? Math.max(0, Math.floor(localVideo.currentTime || 0))
      : Math.max(0, Math.floor((lastStatus && lastStatus.currentTime) || lastPos || 0));
    const season = (playerCtx.season != null && playerCtx.season !== '') ? playerCtx.season : undefined;
    pendingCast = { path: playerCtx.path, title: playerCtx.title, startTime: pos, season };
  } else {
    pendingCast = null; // no active player screen: open the picker join-only
  }
  showDevices();
}

// Reflect the active playback target on the in-player cast button (issue #109):
// tinted + relabelled with the current TV while casting, neutral "This device"
// while local. Called from every player-screen entry point.
function updateCastTargetUI() {
  const btn = $('player-cast-btn');
  if (!btn) return;
  const casting = !localMode && !!(playerCtx && currentDevice);
  btn.classList.toggle('casting', casting);
  const label = casting ? 'Casting to ' + currentDevice + ' - tap to switch device'
    : (localMode ? 'Playing on this device - tap to cast to a TV' : 'Cast to a TV');
  btn.title = label;
  btn.setAttribute('aria-label', label);
  // Aspect / zoom is a TV-only control: show it only while a TV is the output.
  const aspectBtn = $('aspect-btn');
  if (aspectBtn) {
    aspectBtn.hidden = !casting;
    if (!casting) { aspectMode = 'normal'; renderAspectBtn(); }
  }
  updateAirplayBtn(); // hide AirPlay while casting; show it for local native playback
}

// Resume prompt shown for Continue-watching cards (Resume / Start over).
let resumePending = null;
function resumePrompt(prog, doc, title) {
  resumePending = { path: prog.path, title, startTime: prog.progress };
  $('resume-title').textContent = title;
  $('resume-sub').textContent = 'You left off at ' + fmt(prog.progress) + '.';
  $('resume-dialog').hidden = false;
  document.body.classList.add('no-scroll');
}
function closeResume() {
  $('resume-dialog').hidden = true;
  document.body.classList.remove('no-scroll');
  resumePending = null;
}
$('resume-btn').addEventListener('click', () => {
  const p = resumePending;
  closeResume();
  if (p) startCast(p.path, p.title, p.startTime);
});
$('resume-startover').addEventListener('click', () => {
  const p = resumePending;
  closeResume();
  if (p) startCast(p.path, p.title, 0);
});
$('resume-dialog').addEventListener('click', (e) => {
  if (e.target === $('resume-dialog') || e.target.classList.contains('modal-scrim')) closeResume();
});

// --- device picker ------------------------------------------------------------

// Map the 7 keyed loadMediaFailure reasons to clear messages (Android's toast
// table). The server currently answers {success:false} without a reason, so a
// miss falls back to the generic message - forward-compatible if it starts
// sending one.
const LOAD_FAIL_MSG = {
  incompatible: 'This file format is not supported.',
  media_busy: 'The server is busy with another video.',
  network: 'Network problem reaching the server.',
  not_found: 'That file was not found on the server.',
  player_busy: 'The player is busy - try again in a moment.',
  timeout: 'The server took too long to respond.',
  // Issue #43: the server-side readiness gate refused the load because the
  // in-progress download is not playable yet.
  'still-downloading': 'Still downloading - not playable yet.',
  unknown: 'Could not load the video.',
};
function loadFailMsg(reason) { return LOAD_FAIL_MSG[reason] || LOAD_FAIL_MSG.unknown; }

async function showDevices() {
  closeSheets();
  closeResume();
  const sheet = $('view-devices');
  sheet.hidden = false;
  document.body.classList.add('no-scroll');
  setDocTitle(); // "Choose a TV · Upcast" while the picker is up
  saveViewState();

  // Connected-state row: show the current cast + a Disconnect action when a
  // session is live.
  const j = lastStatus;
  const active = !!(j && j.sessionId && j.mediaTitle);
  $('dev-connected').hidden = !active;
  if (active) {
    $('dev-connected-name').textContent = currentDevice
      ? currentDevice + (j.mediaTitle ? ' · ' + j.mediaTitle : '')
      : (j.mediaTitle || 'Casting');
  }

  const list = $('devices');
  list.textContent = '';
  // "This device": play in-page (HTML5 <video>) with no TV/cast. Contract:
  // the row and its click handler are wired SYNCHRONOUSLY here, before the
  // /devices await below - it is the one picker entry that must render and
  // stay tappable even when Chromecast discovery hangs or times out (the
  // spinner below it is pointer-events:none and never overlays it).
  const localRow = buildLocalDeviceRow();
  list.appendChild(localRow);
  // "Stream to this phone (remote)": a WebRTC peer path, inserted only when the
  // server reports WebRTC enabled (issue #49). Async so it never blocks the
  // picker; hidden entirely on the stock build.
  maybeAddRemoteRow(list);
  $('devices-loading').hidden = false;
  try {
    const dj = await jget('/devices');
    if (!dj.success) throw new Error('no session');
    $('devices-loading').hidden = true;
    // mDNS discovery order shuffles between scans - sort for a stable list.
    const devs = (dj.devices || []).slice().sort((a, b) =>
      (a.name || '').localeCompare(b.name || ''));
    if (!devs.length) {
      list.appendChild(div('sheet-loading', 'No TVs found on this network.'));
      return;
    }
    for (const d of devs) {
      const row = div('dev-row');
      const ico = div('dev-ico');
      ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M1 18v3h3c0-1.66-1.34-3-3-3zm0-4v2c2.76 0 5 2.24 5 5h2c0-3.87-3.13-7-7-7zm0-4v2c4.97 0 9 4.03 9 9h2c0-6.08-4.92-11-11-11zm20-7H3c-1.1 0-2 .9-2 2v3h2V5h18v14h-7v2h7c1.1 0 2-.9 2-2V5c0-1.1-.9-2-2-2z"/></svg>';
      row.appendChild(ico);
      const main = div('dev-main');
      main.appendChild(div('dev-name', d.name));
      main.appendChild(div('dev-sub', (d.model || 'Cast device') + ' · ' + d.address));
      row.appendChild(main);
      row.addEventListener('click', () => pickDevice(d.name, row));
      list.appendChild(row);
    }
  } catch (e) {
    $('devices-loading').hidden = true;
    list.appendChild(div('sheet-loading', 'Device discovery failed: ' + e.message));
  }
}

function closeSheets() {
  $('view-devices').hidden = true;
  $('view-settings').hidden = true;
  $('view-info').hidden = true;
  infoDoc = null;
  $('view-playlists').hidden = true;
  $('view-tracks').hidden = true;
  $('view-rowmenu').hidden = true;
  $('scan-sheet').hidden = true;
  stopScanner(); // release the camera when any sheet closes
  document.body.classList.remove('no-scroll');
  stopSettingsPoll();
  infoPath = null;
  setDocTitle(); // a sheet closed: fall back to the base view's title
  saveViewState();
}

$('devices-cancel').addEventListener('click', closeSheets);
$('view-devices').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeSheets();
});
$('dev-disconnect').addEventListener('click', disconnectCast);
$('info-close').addEventListener('click', closeSheets);
$('view-info').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeSheets();
});
$('rowmenu-cancel').addEventListener('click', closeRowMenu);
$('view-rowmenu').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeRowMenu();
});

// warmCastOutput selects a TV as the casting output and launches/attaches its
// receiver in the BACKGROUND. The ~15s receiver launch then overlaps the user's
// browsing instead of blocking at play time: by the time they pick something,
// the receiver is up and the load is fast (a warm join leaves a live session, so
// the next play takes the connected-device fast path). Non-blocking: the picker
// closes immediately and the sticky target is set right away.
function warmCastOutput(name) {
  dlog('warm: preemptive receiver launch on', name);
  setPreferredTarget(name); // this TV is the casting output now (sticky)
  closeSheets();
  const myGen = ++connectGen; // supersede any in-flight connect; selecting an output wins
  toast('Connecting to ' + name + '…');
  // Reuse the patient connect (p=null → join only): it retries and gives a
  // Google TV that must power on the TV time to wake, all in the background.
  castConnectWithRetry(name, null, myGen)
    .then((result) => {
      if (myGen !== connectGen) return; // a later pick/cancel took over
      if (result.ok) {
        currentDevice = name;
        dlog('warm: receiver ready on', name);
        toast(name + ' ready');
      } else if (result.unavailable) {
        // Keep the sticky target: the TV may just need turning on.
        toast(result.reason || (name + " isn't responding. Is the TV on?"));
      }
      // transient give-up: stay quiet in the background; the next play retries
    })
    .catch((e) => { dlog('warm: failed', name, e && e.message); });
}

async function pickDevice(name, row) {
  // "Select a casting output" with nothing queued to play: launch/attach the
  // receiver in the BACKGROUND (preemptive) so the first thing the user plays
  // starts fast, instead of blocking here on the ~15s receiver launch. Also
  // records the TV as the sticky output.
  if (!pendingCast) {
    warmCastOutput(name);
    return;
  }
  startMsAnchor(); // user gesture: start the silent lock-screen anchor (issue #14)
  // Already casting this exact item to this TV (issue #109): re-picking the
  // current device from the in-player picker is a no-op - don't reload it.
  if (!localMode && pendingCast && currentDevice === name &&
      lastStatus && lastStatus.sessionId && lastStatus.mediaId === pendingCast.path) {
    pendingCast = null;
    closeSheets();
    return;
  }
  // Seamless hand-off from local "This device" to a TV (issue #109): the live
  // position is already armed on pendingCast (openTransportDevices); release the
  // local <video> + hls.js and clear localMode BEFORE the join so only the TV
  // plays. stopLocalPlayback(true) runs the full teardown (decoder released via
  // load(), hls destroyed via destroyHls()) but keeps the player screen +
  // playerCtx, so the join transitions straight into the cast player with no
  // bounce to the library and no restart from 0.
  let handedOff = false;
  if (localMode && playerCtx && pendingCast) {
    // Capture the FRESH local position right before teardown - the picker may
    // have been open a few seconds while the <video> kept playing, so re-read
    // the live clock rather than trust the tap-time snapshot.
    pendingCast.startTime = Math.max(0, Math.floor(localVideo.currentTime || 0));
    stopLocalPlayback(true);
    handedOff = true;
  } else if (!localMode && pendingCast && lastStatus &&
             lastStatus.mediaId === pendingCast.path && lastStatus.currentTime != null) {
    // Casting → another TV: refresh the resume point from the freshest poll so
    // the new TV picks up where the old one is now.
    pendingCast.startTime = Math.max(0, Math.floor(lastStatus.currentTime));
  }
  if (row) { row.classList.add('disabled'); row.appendChild(div('dev-spin')); }
  const conn = $('connecting');
  // Keep the selection across retries so it plays once connected, even if a
  // first attempt timed out (the receiver launch can take 15s+).
  const p = pendingCast;
  showCastConnecting(p && p.path, name);
  const myGen = ++connectGen;

  const result = await castConnectWithRetry(name, p, myGen);
  if (myGen !== connectGen) {
    // Superseded or cancelled while connecting. If the connect nonetheless
    // succeeded (a session came up), stop it so the TV does not keep playing.
    if (result && result.ok) doTransport('/stop').catch(() => {});
    return;
  }

  if (result.ok) {
    pendingCast = null;
    currentDevice = name;
    setPreferredTarget(name); // remember this TV as the sticky target
    conn.hidden = true;
    closeSheets();
    if (p) enterPlayer({ path: p.path, title: p.title || stem(p.path), season: p.season }, name);
    else toast('Connected to ' + name + ' - pick something to play');
    return;
  }
  conn.hidden = true;
  if (row) row.classList.remove('disabled');
  if (result.unavailable) {
    // The TV is not responding - most likely just off (a Google TV needs the TV
    // powered on). KEEP the sticky target so it reconnects once the TV is on;
    // meanwhile open the picker so the user can turn it on or pick another.
    dlog('cast: device not responding, prompting (sticky kept)', name);
    pauseMsAnchor(); // no playback while the picker is up
    toast(result.reason || (name + " isn't responding. Is the TV on?"));
    showDevices(); // pendingCast is still set → the next pick loads it
    return;
  }
  dlog('cast: gave up on', name, result.reason);
  pendingCast = null;
  pauseMsAnchor(); // cast failed: drop the lock-screen anchor too
  toast(result.reason || ('Could not connect to ' + name));
  // A failed hand-off already tore down the local <video>: fall back to library.
  if (handedOff) { playerCtx = null; armStatusPoll(POLL_GLOBAL); showView('library'); syncRoute(); }
}

// connectGen lets a fresh device pick cancel an in-flight (retrying) connect.
let connectGen = 0;

// castConnectWithRetry drives a PATIENT connect + load. The Google TV receiver
// can take 15s+ to launch and joins/loads can drop, so it retries within a
// window, KEEPS the selection, and - crucially - treats a client-perceived
// timeout as "maybe it worked" by checking /status: the selection may already be
// playing on the TV even though our request never returned. Season scope rides
// on /load-media (refs #47) so the server auto-advances only within the season.
// Returns {ok, reason}.
async function castConnectWithRetry(name, p, gen) {
  const OVERALL_MS = 75000; // total patience before giving up
  const JOIN_MS = 30000;    // per join attempt (slow receiver launch)
  const LOAD_MS = 40000;    // per load attempt (transcode startup)
  const deadline = Date.now() + OVERALL_MS;
  let attempt = 0, joined = false, loadFails = 0, joinSent = false, notFoundTries = 0;
  const NOT_FOUND_MAX = 3; // give a Google TV that must power on the TV (HDMI-CEC) a few tries to appear
  // If a connect is superseded (a newer pick, or the user hit Cancel) after a
  // join was issued, a session may have come up server-side; tear it down so the
  // TV does not keep a launched receiver or start playing what was cancelled.
  const bailIfSuperseded = () => {
    if (gen === connectGen) return null;
    if (joinSent) doTransport('/stop').catch(() => {});
    return { ok: false, reason: '', superseded: true };
  };
  while (Date.now() < deadline && gen === connectGen) {
    attempt++;
    if (attempt > 1) setConnectingProgress(name, attempt);
    try {
      if (!joined) {
        dlog('cast: join attempt', attempt, name);
        joinSent = true;
        const j = await jgetT('/join-session?sessionId=' + encodeURIComponent(deviceId) +
          '&device=' + encodeURIComponent(name), JOIN_MS);
        const bJoin = bailIfSuperseded(); if (bJoin) return bJoin;
        if (j && j.success === false && j.reason === 'device-not-found') {
          // Not discoverable yet. A Google TV often has to power on the TV first
          // (HDMI-CEC) before it appears, so give it a few tries to wake rather
          // than concluding it is gone. The sticky target is kept either way.
          if (++notFoundTries >= NOT_FOUND_MAX) {
            return { ok: false, unavailable: true, reason: name + " isn't responding. Is the TV on?" };
          }
          throw new Error('device waking?'); // retry: the TV may be turning on
        }
        if (!j || !j.success) throw new Error('join');
        joined = true;
        currentDevice = name;
      }
      if (!p) return { ok: true }; // just a connect, nothing to load
      let start = (p.startTime != null) ? p.startTime : await resumeFor(p.path);
      start = Math.max(0, Math.floor(start));
      const extra = (p.season != null && p.season !== '') ? { season: p.season } : undefined;
      dlog('cast: load attempt', attempt, p.path, 'start', start);
      const lj = await jgetT('/load-media?' + loadMediaParams(p.path, start, extra), LOAD_MS);
      const bLoad = bailIfSuperseded(); if (bLoad) return bLoad;
      if (lj && lj.success === false) {
        // A definite server rejection (unplayable / still-downloading): retrying
        // will not help, so stop and surface the reason.
        return { ok: false, reason: loadFailMsg(lj.reason) };
      }
      if (!lj || !lj.success) throw new Error('load');
      return { ok: true };
    } catch (e) {
      dlog('cast: attempt', attempt, 'error', e && e.message);
      // The join/load may actually have landed server-side despite the
      // client-perceived timeout/drop; if the TV is already live (playing our
      // selection), we are done - the "it connected but I saw a timeout"
      // case.
      if (await castAlreadyLive(name, p)) { currentDevice = name; return { ok: true }; }
      // Loads that keep failing after a good join mean the receiver session
      // dropped; force a fresh join (attach-or-relaunch) before the next load.
      if (joined && ++loadFails >= 2) { joined = false; loadFails = 0; }
      await sleep(1500);
    }
  }
  const bEnd = bailIfSuperseded(); if (bEnd) return bEnd; // cancelled / superseded
  // Deadline hit: one last check in case the final attempt just landed.
  if (await castAlreadyLive(name, p)) { currentDevice = name; return { ok: true }; }
  return { ok: false, reason: 'Could not connect to ' + name + ' - try again' };
}

// castAlreadyLive reports whether a live cast session already exists on this
// device and (when a selection is given) is playing it: the recovery for "it was
// connected but the client saw a timeout".
async function castAlreadyLive(name, p) {
  try {
    const j = await jget('/status');
    if (!j || !j.success || !j.sessionId) return false;
    if (j.castDevice && j.castDevice !== name) return false;
    if (!p) return true;
    return j.mediaId === p.path;
  } catch (e) { return false; }
}

// setConnectingProgress reflects a retry on the connecting splash. After a few
// attempts it hints that the TV may need to be on (a Google TV powers on the TV
// via HDMI-CEC before the receiver can start).
function setConnectingProgress(name, attempt) {
  const el = $('connecting-label');
  if (!el) return;
  el.textContent = attempt >= 3
    ? 'Waking ' + name + '… make sure the TV is on'
    : 'Still connecting to ' + name + '…';
}

// cancelCastConnect bails out of an in-flight connect (the Cancel button on the
// connecting splash). It supersedes the retry loop (connectGen so the loop and
// pickDevice both back out), hides the splash, drops the selection, and tears
// down any session that already came up so the TV does not start playing what
// was cancelled - castConnectWithRetry's own supersede-cleanup catches a session
// that lands a moment later. The sticky target is left intact: cancelling is a
// one-time bail, not "use a different TV".
function cancelCastConnect() {
  dlog('cast: user cancelled connecting');
  connectGen++;
  pendingCast = null;
  pauseMsAnchor();
  $('connecting').hidden = true;
  $('connecting-cancel').hidden = true;
  closeSheets();
  const dev = currentDevice;
  currentDevice = '';
  lastStatus = null;
  if (dev) doTransport('/stop').catch(() => {}); // stop a session that is already up
  playerCtx = null;
  armStatusPoll(POLL_GLOBAL);
  showView('library');
  syncRoute();
  toast('Casting cancelled');
}

async function disconnectCast() {
  dlog('cast: disconnect', currentDevice);
  closeSheets();
  await doTransport('/stop');
  pauseMsAnchor(); // no session → no lock-screen notification (issue #14)
  currentDevice = '';
  lastStatus = null; // drop the stale snapshot so the bar stays hidden until the next poll
  if (playerCtx) { playerCtx = null; armStatusPoll(POLL_GLOBAL); showView('library'); }
  updateNowPlaying(null);
  refreshProgress();
}

// --- player -------------------------------------------------------------------

const POLL_PLAYER = 2000; // fast poll while the control screen is open
const POLL_GLOBAL = 6000; // background poll so the mini-player/header stay live
let statusTimer = null;
let statusBusy = false;
const STATUS_TIMEOUT = 8000; // bound each /status poll so a slow/hung server can't freeze the UI
let statusFails = 0;         // consecutive poll failures; drives the reconnecting banner
// showConnLost surfaces the mid-session "reconnecting" banner (server slow/gone).
function showConnLost(on) { const el = $('conn-lost'); if (el) el.hidden = !on; }
let dragging = false;
let volDragging = false;
let lastPos = 0;
let lastDur = 0;
// Cast seek-bar smoothing (issue #106): the anchor is the last polled position
// (castAnchorPos) and when it arrived (castAnchorAt). While casting + playing,
// tickCastSeek advances the displayed position from this anchor between the 2s
// /status polls, so the bar moves ~1s at a time instead of jumping. Every poll
// re-anchors to the server's authoritative currentTime.
let castAnchorPos = 0;
let castAnchorAt = 0;
let castAnchorPlaying = false;
// pendingSeek: the last issued absolute /seek target. Rapid ±30 taps compute
// from it instead of the stale polled position (two quick +30 taps land at
// +60, not +30); applyPlayerStatus clears it once the position ARRIVES at it.
let pendingSeek = null;
// When the seek was issued, so the hold can time out if the position never
// lands exactly on target (guards against a permanently stuck bar).
let pendingSeekAt = 0;
let isPlaying = false;

// --- local ("This device") playback state -----------------------------------
// When the user picks "This device" in the TV menu, playback runs in an in-page
// HTML5 <video> instead of a cast session. localMode flips the transport
// handlers (play/pause, ±30, seek, volume, CC) to drive the element, and the
// /status poll is stopped (there is no cast session to reflect). Progress still
// saves via /set-progress, and auto-advance uses the client-side series order.
let localMode = false;
let localPendingStart = 0;    // resume seconds to apply on loadedmetadata
let localTrackURL = '';       // object URL of the active subtitle track (revoked on change)
let localTrackEl = null;      // the <track> element we manage
let localSubTrack = 'off';    // selected local subtitle identifier ('off' | 'sidecar' | 'track:<idx>') - issue #113
let localAudioTrack = null;   // selected local audio stream index (null = server default first stream) - issue #2
let localMuted = false;       // user's mute toggle for local playback (#112); default UNMUTED so audio plays (#114)
let pendingLocalNext = null;  // {path,title} armed for local auto-advance
let localNextTimer = null;    // client countdown before auto-advancing
let wakeLock = null;          // Screen Wake Lock sentinel (keeps the phone awake)
let controlsHideTimer = null; // auto-hide overlay timer
let localVideoWired = false;  // one-time <video> event wiring guard
const localVideo = $('local-video');

// --- AirPlay (Safari) --------------------------------------------------------
// Safari shows Apple's own AirPlay picker on a <video> playing a NATIVE source
// (a plain file, or native HLS) - it does NOT work over hls.js/MSE. So the
// button appears only when the local player is on a native path AND Safari
// reports an AirPlay target on the network. All feature-detected: a no-op on
// Chrome/Firefox and during a cast. Lets iPhone/iPad/Mac Safari send the local
// playback to an Apple TV via Apple's own stack (no reverse-engineering, App
// Store-safe). Needs on-device Safari + an Apple TV to verify.
let localNativePlayback = false; // true when localVideo plays via src (AirPlay-able)
let airplayAvailable = false;    // Safari reports an AirPlay target on the network
function airplaySupported() {
  return !!(localVideo && typeof localVideo.webkitShowPlaybackTargetPicker === 'function');
}
function updateAirplayBtn() {
  const btn = $('airplay-btn');
  if (!btn) return;
  btn.hidden = !(airplaySupported() && airplayAvailable && localMode && localNativePlayback);
  const wireless = !!localVideo.webkitCurrentPlaybackTargetIsWireless;
  btn.classList.toggle('on', wireless);
  btn.title = wireless ? 'AirPlaying (tap to change)' : 'AirPlay';
}

// The color-square name for a playing path: the series (episodes), else the
// movie title, else the file stem.
function mediaColorName(path) {
  const info = findEpisode(path);
  if (info) return info.g.series;
  const doc = docForPath(path);
  if (doc) return movieDisplayName(doc);
  return stem(path);
}

function updatePlayerArt(path) {
  const doc = docForPath(path);
  const art = artSrc(doc);
  const backdrop = doc && doc.backdropBase64 ? b64Art(doc.backdropBase64) : '';
  const wrap = $('now-art-wrap'), img = $('now-art'), letter = $('now-art-letter');
  const bd = $('player-backdrop'), bdc = $('player-backdrop-color');
  if (art) {
    img.src = art; img.hidden = false;
    letter.hidden = true;
    wrap.style.background = '';
    // Prefer the real TMDb backdrop behind the player (issue #99); fall back to
    // the blurred poster when the item has no backdrop. .is-backdrop lightens
    // the blur for a genuine wide image.
    bd.src = backdrop || art;
    bd.classList.toggle('is-backdrop', !!backdrop);
    bd.hidden = false;
    bdc.hidden = true;
    // Lazily pull the wide backdrop and swap it in place when it arrives
    // (issue #99) - same art-on-demand path as the poster.
    if (artOnDemand && doc && !backdrop && !doc.backdropTried) fetchPlayerBackdrop(path, doc);
  } else {
    const color = calculateColor(mediaColorName(path));
    img.hidden = true;
    letter.textContent = firstLetter(mediaColorName(path));
    letter.hidden = false;
    wrap.style.background = color;
    bd.hidden = true;
    bd.classList.remove('is-backdrop');
    bdc.style.background = color; bdc.hidden = false;
    // Art-on-demand (issue #105): pull the poster from /art?path= and upgrade
    // the card + backdrop in place when it arrives (no hard reload).
    if (artOnDemand && doc) fetchPlayerArt(path, doc);
  }
  wrap.hidden = false;
}

// Fetch poster art for the player from /art?path= and cache it onto the doc so
// the now-playing card, blurred backdrop, and library tiles all upgrade from
// the color fallback without a reload (issue #105).
function fetchPlayerArt(path, doc) {
  const p = (doc && (doc.path || doc.shortPath)) || path;
  jget('/art?path=' + encodeURIComponent(p)).then((r) => {
    if (r && r.success && r.art) {
      doc.screenshotBase64 = r.art; // cache → tiles + re-renders show it too
      if (playerCtx && playerCtx.path === path) updatePlayerArt(path); // re-run with art present
    }
  }).catch(() => { /* keep the color fallback */ });
}

// Fetch the wide backdrop for the player from /art?path=...&role=backdrop and
// cache it on the doc so the blurred poster behind the player is replaced by the
// real TMDb backdrop in place (issue #99). No backdrop cached (TV episode,
// offline, no provider key) leaves the blurred poster untouched. The first miss
// warms the server-side cache, so one short retry covers a cold backdrop.
function fetchPlayerBackdrop(path, doc, retry) {
  doc.backdropTried = true; // at most two attempts - never hammer /art
  const p = (doc && (doc.path || doc.shortPath)) || path;
  jget('/art?role=backdrop&path=' + encodeURIComponent(p)).then((r) => {
    if (r && r.success && r.art) {
      doc.backdropBase64 = r.art; // cache → re-renders keep the backdrop
      if (playerCtx && playerCtx.path === path) updatePlayerArt(path); // re-run with the backdrop present
    } else if (!retry) {
      setTimeout(() => {
        if (playerCtx && playerCtx.path === path && !doc.backdropBase64) fetchPlayerBackdrop(path, doc, true);
      }, 1500);
    }
  }).catch(() => { /* keep the blurred poster */ });
}

// Title / "Season N - Episode NN" / "Connected to <device>" lines.
function setNowText(path, title, deviceName, playing) {
  const info = findEpisode(path);
  const mainTitle = info ? info.g.series : (title || stem(path));
  $('now-title').textContent = mainTitle;
  const ep = seasonEpText(path);
  $('now-ep').textContent = ep;
  $('now-ep').hidden = !ep;
  $('now-sub').textContent = deviceName ? 'Connected to ' + deviceName : (playing ? 'Playing' : 'Paused');
  // Provider plot overview under the title (issue #99): the library doc carries
  // it as `description` when a metadata provider resolved one. Empty/absent →
  // render nothing (the element stays hidden, no placeholder).
  const descEl = $('now-desc');
  if (descEl) {
    const doc = docForPath(path);
    const desc = (doc && doc.description) || '';
    descEl.textContent = desc;
    descEl.hidden = !desc;
  }
  // Top-overlay title (issue #119): shown across the top when a tap reveals the
  // local-playback chrome, so the current title is always visible. One line
  // combining the series with any "Season N - Episode NN"; hidden in cast mode
  // via CSS (the now-block already carries the title there).
  const tt = $('player-top-title');
  if (tt) tt.textContent = ep ? mainTitle + ' · ' + ep : mainTitle;
  // The now-playing item drives the tab title on the player view; refresh it
  // here too so a cast status update or a local auto-advance keeps it current.
  setDocTitle();
}

function setupPlayerUI(path, title, deviceName) {
  updatePlayerArt(path);
  setNowText(path, title, deviceName, true);
  lastPos = 0; lastDur = 0; pendingSeek = null; isPlaying = true;
  setPlayIcon(true);
  $('seek-fill').style.width = '0%';
  $('seek-thumb').style.left = '0%';
  $('pos-label').textContent = '0:00';
  $('dur-label').textContent = '0:00';
  $('cc').classList.remove('on');
  $('transcode-badge').hidden = true;
  hideUpNext();
  updateCastTargetUI(); // reflect the active TV on the in-player cast button (#109)
}

// enterPlayer: a fresh cast just loaded - show the control screen and poll fast.
function enterPlayer(p, deviceName) {
  relockBoost(); // boost is a fresh, deliberate opt-in each session (never on by default)
  currentDevice = deviceName || currentDevice || '';
  playerCtx = { path: p.path, title: p.title, device: currentDevice, season: p.season };
  playerReturn = { view: seriesKey ? 'series' : 'library', groupKey: seriesKey };
  setupPlayerUI(p.path, p.title, currentDevice);
  showView('player');
  pushRoute();               // address bar → #/player/<path> (issue #106)
  promoteContinue(p.path);   // jump this title to the head of Continue watching
  armStatusPoll(POLL_PLAYER);
  pollStatus();
}

// restorePlayer: re-open the control screen for a session already in progress
// (mini-player tap, or boot with a live /status).
function restorePlayer() {
  const j = lastStatus;
  if (!j || !j.sessionId || !j.mediaTitle) return;
  const path = j.mediaId || '';
  playerCtx = { path, title: j.mediaTitle, device: currentDevice };
  playerReturn = { view: seriesKey ? 'series' : 'library', groupKey: seriesKey };
  setupPlayerUI(path, j.mediaTitle, currentDevice);
  showView('player');
  pushRoute();               // address bar → #/player/<path> (issue #106)
  armStatusPoll(POLL_PLAYER);
  applyPlayerStatus(j);
}

// Back / minimize: leave the control screen WITHOUT stopping the cast. The
// session stays alive, polling drops back to the background rate, and the
// mini-player bar takes over.
function minimizePlayer() {
  if (playerCtx && (lastPos > 0 || lastDur > 0)) saveResume(playerCtx.path, lastPos, lastDur);
  hideUpNext();
  const ret = playerReturn;
  playerCtx = null;
  armStatusPoll(POLL_GLOBAL);
  if (ret && ret.view === 'series' && ret.groupKey) {
    const g = showGroups.find((x) => x.series === ret.groupKey);
    if (g) { showSeries(g); syncRoute(); pollStatus(); return; }
  }
  showView('library');
  syncRoute(); // address bar drops the #/player entry (issue #106)
  refreshProgress();
  pollStatus();
}

// Stop: end playback on the receiver and leave the player.
async function stopPlayback() {
  await doTransport('/stop');
  pauseMsAnchor(); // clear the lock-screen notification immediately (issue #14)
  if (playerCtx && (lastPos > 0 || lastDur > 0)) saveResume(playerCtx.path, lastPos, lastDur);
  hideUpNext();
  const ret = playerReturn;
  playerCtx = null;
  armStatusPoll(POLL_GLOBAL);
  lastStatus = null;      // drop the stale (still-playing) snapshot so the bar stays hidden
  updateNowPlaying(null); // hide the mini bar immediately
  if (ret && ret.view === 'series' && ret.groupKey) {
    const g = showGroups.find((x) => x.series === ret.groupKey);
    if (g) { showSeries(g); syncRoute(); refreshProgress(); return; }
  }
  showView('library');
  syncRoute(); // address bar drops the #/player entry (issue #106)
  refreshProgress();
}

// --- device + codec capability descriptor (refs #47) -----------------------
// The browser reports what it can actually decode (canPlayType over a fixed
// codec matrix) plus screen/network specs, so the server can decide -
// before pointing <video> at a file - whether direct play works, and
// surface honest transcode state instead of a black screen. The specs ride
// on /load-media (deviceSpecs) and the codec matrix goes to /client-caps.

// The fixed codec matrix probed with canPlayType. Names are the probe
// codec_name values the server's factory understands.
const CAPS_CODECS = {
  video: ['h264', 'hevc', 'vp9', 'av1'],
  audio: ['aac', 'ac3', 'eac3', 'opus', 'flac', 'mp3', 'vorbis'],
};

// MIME probe strings per codec (canPlayType answers '' = no, 'maybe'/'probably'
// = yes; Chrome on Linux answers '' for HEVC - the #47 scenario).
const CAPS_MIMES = {
  h264: 'video/mp4; codecs="avc1.42E01E, mp4a.40.2"',
  hevc: 'video/mp4; codecs="hev1.1.6.L93.B0"',
  vp9: 'video/webm; codecs="vp9, opus"',
  av1: 'video/mp4; codecs="av01.0.05M.08"',
  aac: 'audio/mp4; codecs="mp4a.40.2"',
  ac3: 'audio/mp4; codecs="ac-3"',
  eac3: 'audio/mp4; codecs="ec-3"',
  opus: 'audio/webm; codecs="opus"',
  flac: 'audio/flac',
  mp3: 'audio/mpeg',
  vorbis: 'audio/webm; codecs="vorbis"',
};

function probeCodec(kind, codec) {
  const mime = CAPS_MIMES[codec];
  if (!mime) return false;
  const el = document.createElement(kind === 'audio' ? 'audio' : 'video');
  if (!el.canPlayType) return false;
  const r = el.canPlayType(mime);
  return r === 'maybe' || r === 'probably';
}

// Container support, probed the same honest way (canPlayType on a container
// MIME). This is what tells the server whether the browser can DEMUX a file's
// container at all - separate from decoding its codecs. Safari/iOS answer ''
// for Matroska (and Ogg): they cannot demux a .mkv even when they can decode
// its HEVC/H.264 video, so claiming it made the server hand the phone raw .mkv
// bytes it then failed on - a black screen ("Boat Story shows no video"), or
// video that plays while the audio track is silently dropped. Chrome/Firefox
// answer 'maybe'/'probably' for Matroska and keep direct play. A container the
// browser can't demux is simply not claimed, so the server delivers an HLS
// transcode instead. Keys are the ffprobe format_name tokens the factory
// matches against the source container.
const CAPS_CONTAINERS = {
  'mp4': 'video/mp4',
  'mov,mp4,m4a,3gp,3g2,mj2': 'video/mp4',
  'webm': 'video/webm',
  'matroska,webm': 'video/x-matroska',
  'ogg': 'video/ogg',
  'mp3': 'audio/mpeg',
  'flac': 'audio/flac',
};

// MediaSource support per video codec, in fragmented MP4: the question hls.js
// actually asks. canPlayType above says a device DECODES a codec; the server
// stream-copies HEVC/AV1 (fMP4 segments, no re-encode) only when the
// MediaSource hls.js will use accepts it too, at the source's bit depth.
const MSE_CODECS = {
  h264: 'avc1.640028',
  hevc: 'hvc1.1.6.L120.90',
  hevc10: 'hvc1.2.4.L120.90',
  av1: 'av01.0.08M.08',
  av1_10: 'av01.0.08M.10',
};

function probeMSECodecs() {
  const MS = window.ManagedMediaSource || window.MediaSource || window.WebKitMediaSource;
  const out = [];
  if (!MS || !MS.isTypeSupported) return out;
  for (const k in MSE_CODECS) {
    try { if (MS.isTypeSupported('video/mp4; codecs="' + MSE_CODECS[k] + '"')) out.push(k); } catch (e) { /* unsupported probe */ }
  }
  return out;
}

function probeContainer(mime) {
  const el = document.createElement(mime.indexOf('audio/') === 0 ? 'audio' : 'video');
  if (!el.canPlayType) return false;
  const r = el.canPlayType(mime);
  return r === 'maybe' || r === 'probably';
}

// buildCapsDescriptor assembles the /client-caps payload: the canPlayType
// matrix + navigator.connection (effectiveType/saveData) + screen size/DPR.
function buildCapsDescriptor() {
  const video = [], audio = [];
  for (const c of CAPS_CODECS.video) if (probeCodec('video', c)) video.push(c);
  for (const c of CAPS_CODECS.audio) if (probeCodec('audio', c)) audio.push(c);
  const formats = [];
  for (const fmt in CAPS_CONTAINERS) if (probeContainer(CAPS_CONTAINERS[fmt])) formats.push(fmt);
  if (formats.indexOf('mp4') === -1) formats.push('mp4'); // mp4 is universally demuxable; never let a stray '' drop it
  const conn = (typeof navigator !== 'undefined' && navigator.connection) || {};
  return {
    codecs: { video, audio },
    formats,
    mse: { video: probeMSECodecs() },
    screen: { width: screen.width, height: screen.height, dpr: window.devicePixelRatio || 1 },
    net: { type: conn.type || '', effectiveType: conn.effectiveType || '', saveData: !!conn.saveData },
    maxBitrate: 0,
    qualityPref: '',
  };
}

// loadMediaParams builds the /load-media query string incl. the device specs
// (refs #47 requirement comment: screenW/screenH/dpr/netType/effectiveType/
// saveData, and the max-quality preference when set).
function loadMediaParams(path, start, extra) {
  const p = new URLSearchParams();
  p.set('mediaId', path);
  p.set('startTime', Math.max(0, Math.floor(start || 0)));
  const d = buildCapsDescriptor();
  p.set('screenW', d.screen.width);
  p.set('screenH', d.screen.height);
  p.set('dpr', d.screen.dpr);
  if (d.net.type) p.set('netType', d.net.type);
  if (d.net.effectiveType) p.set('effectiveType', d.net.effectiveType);
  if (d.net.saveData) p.set('saveData', '1');
  if (d.maxBitrate) p.set('maxBitrate', d.maxBitrate);
  if (d.qualityPref) p.set('qualityPref', d.qualityPref);
  if (extra) for (const k in extra) p.set(k, extra[k]);
  return p.toString();
}

// localPlayPreflight asks the server for the factory decision on (path,
// this browser's codec matrix) - the honest replacement for the
// react-after-error flow. null when the server didn't answer.
async function localPlayPreflight(path) {
  try {
    const res = await fetch('/client-caps?name=' + encodeURIComponent(basename(path)), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(buildCapsDescriptor()),
    });
    if (!res.ok) return null;
    return await res.json();
  } catch (e) {
    return null;
  }
}

// --- local ("This device") playback engine ----------------------------------
// The server serves any library file's bytes (with HTTP Range) at
// /<basename> - the same URL the cast LOAD uses - so a same-origin <video>
// can direct-play browser-native media (H.264/AAC MP4). The /client-caps
// preflight (refs #47) catches undecodable sources (HEVC in Chrome) up
// front with an honest message; a video error still falls back to the
// overlay.

function mediaUrl(path) { return '/' + encodeURIComponent(basename(path)); }

// The "This device" row prepended to the TV picker.
function buildLocalDeviceRow() {
  const row = div('dev-row local');
  const ico = div('dev-ico');
  ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M4 6h16v10H4z" fill="none" stroke="currentColor" stroke-width="2"/><path d="M8 20h8v-2H8z" fill="currentColor"/><path d="M10 11l5 3-5 3z" fill="currentColor" stroke="none"/></svg>';
  row.appendChild(ico);
  const main = div('dev-main');
  main.appendChild(div('dev-name', 'This device'));
  main.appendChild(div('dev-sub', 'Play here - no TV needed'));
  row.appendChild(main);
  row.addEventListener('click', () => pickLocalDevice(row));
  return row;
}

// --- WebRTC: "Stream to this phone (remote)" (issue #49 milestone 2) ----------
// A remote peer path that reaches the home server from anywhere over WebRTC and
// plays ON the phone (not casting to a TV). The phone is always the initiator:
// it creates an RTCPeerConnection with recvonly video+audio transceivers plus a
// reliable control data channel, gathers ICE to completion (NON-trickle, to
// match the server), POSTs the self-contained offer to /rtc/offer, applies the
// answer, and attaches the server's H.264/Opus tracks to an in-page <video>.
// The whole surface is hidden unless the server reports WebRTC enabled
// (/rtc/config), so the stock build shows nothing new.
//
// NOTE (honest): on the LAN HTTP path the `npub` is a bearer token the operator
// authorizes once from the desktop (/rtc/authorize) - the allow-list is a
// string check there. The cryptographic Nostr-signed identity is the relay
// path (server-side, milestone 1); a signed browser client is future work.

let rtcServerCfg = null;      // cached /rtc/config payload when enabled
let rtcConfigChecked = false; // avoid re-probing when disabled
let rtcPeer = null;
let rtcControl = null;
let rtcGen = 0;
let rtcStartBase = 0;         // server-side start offset (seconds) for seek math
let rtcCtx = null;            // { path, title } of the active remote stream

// rtcConfig fetches /rtc/config once. Returns the payload when WebRTC is
// enabled server-side, else null (the feature stays hidden).
async function rtcConfig() {
  if (rtcServerCfg) return rtcServerCfg;
  if (rtcConfigChecked) return null;
  rtcConfigChecked = true;
  try {
    const headers = authKey ? { Authorization: 'Bearer ' + authKey } : {};
    const r = await fetch(api('/rtc/config'), { headers });
    if (!r.ok) return null; // 404 = disabled (invisible surface)
    const j = await r.json();
    if (j && j.enabled) { rtcServerCfg = j; return j; }
  } catch (e) { /* disabled or unreachable */ }
  return null;
}

// rtcDeviceKey is this device's allow-list identity on the LAN path (see NOTE).
function rtcDeviceKey() {
  let k = localStorage.getItem('upcast.rtc.key');
  if (!k) {
    let hex = '';
    try {
      const b = new Uint8Array(16); crypto.getRandomValues(b);
      hex = Array.from(b).map((x) => x.toString(16).padStart(2, '0')).join('');
    } catch (e) { hex = String(Date.now()) + Math.floor(Math.random() * 1e9); }
    k = 'rtc-' + hex;
    localStorage.setItem('upcast.rtc.key', k);
  }
  return k;
}

// maybeAddRemoteRow inserts the remote-stream picker row when WebRTC is enabled
// and the browser supports RTCPeerConnection. Called from showDevices.
async function maybeAddRemoteRow(list) {
  if (!window.RTCPeerConnection) return;
  const cfg = await rtcConfig();
  if (!cfg) return;
  // Only offer the WebRTC "remote" path when we are NOT on the same network as
  // the server (the server classifies our source IP). On the same LAN / Tailscale
  // direct streaming already works, so the option would just be redundant.
  if (cfg.localClient) return;
  if (list.querySelector('.dev-row.remote')) return; // guard double-insert
  const row = buildRemoteDeviceRow();
  const local = list.querySelector('.dev-row.local');
  if (local && local.nextSibling) list.insertBefore(row, local.nextSibling);
  else if (local) list.appendChild(row);
  else list.insertBefore(row, list.firstChild);
}

function buildRemoteDeviceRow() {
  const row = div('dev-row remote');
  const ico = div('dev-ico');
  ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M17 1H7c-1.1 0-2 .9-2 2v18c0 1.1.9 2 2 2h10c1.1 0 2-.9 2-2V3c0-1.1-.9-2-2-2zm0 18H7V5h10v14z" fill="currentColor"/><path d="M10 9.5l4 2.5-4 2.5z" fill="currentColor"/></svg>';
  row.appendChild(ico);
  const main = div('dev-main');
  main.appendChild(div('dev-name', 'Stream to this phone (remote)'));
  main.appendChild(div('dev-sub', 'Play here over WebRTC - works from anywhere'));
  row.appendChild(main);
  row.addEventListener('click', () => pickRemoteDevice(row));
  return row;
}

async function pickRemoteDevice(row) {
  const p = pendingCast;
  if (!p) { closeSheets(); toast('Pick a video first, then choose “Stream to this phone”.'); return; }
  pendingCast = null;
  if (row) { row.classList.add('disabled'); row.appendChild(div('dev-spin')); }
  closeSheets();
  // One active playback: if a TV is casting, stop it before streaming here.
  if (!localMode && lastStatus && lastStatus.sessionId) {
    try { await doTransport('/stop'); } catch (e) { /* stream here regardless */ }
    currentDevice = '';
    lastStatus = null;
  }
  let start = (p.startTime != null) ? p.startTime : await resumeFor(p.path);
  start = Math.max(0, Math.floor(start));
  openRemoteStream({ path: p.path, title: p.title || stem(p.path) }, start);
}

// openRemoteStream shows the overlay and negotiates the peer.
async function openRemoteStream(p, start) {
  stopStatusPoll(); // no cast session to reflect while streaming P2P
  rtcCtx = { path: p.path, title: p.title };
  rtcShowOverlay(p.title);
  rtcStatus('Connecting…');
  try {
    await rtcNegotiate(p.path, start);
  } catch (e) {
    dlog('rtc: negotiate error', e && e.message);
    rtcStatus('Could not connect: ' + ((e && e.message) || 'error'));
  }
}

// rtcNegotiate runs the phone-side offer/answer with non-trickle ICE.
async function rtcNegotiate(path, start) {
  rtcTeardownPeer();
  const cfg = await rtcConfig();
  const iceServers = ((cfg && cfg.iceServers) || []).map((s) => {
    const o = { urls: s.urls };
    if (s.username) o.username = s.username;
    if (s.credential) o.credential = s.credential;
    return o;
  });
  const pc = new RTCPeerConnection({ iceServers });
  rtcPeer = pc;
  rtcStartBase = start || 0;
  // recvonly transceivers so the answer can carry the server's send tracks.
  pc.addTransceiver('video', { direction: 'recvonly' });
  pc.addTransceiver('audio', { direction: 'recvonly' });
  // The reliable+ordered control channel (label matches the server).
  rtcControl = pc.createDataChannel('upcast-control', { ordered: true });
  const stream = new MediaStream();
  pc.ontrack = (e) => {
    stream.addTrack(e.track);
    const v = $('rtc-video');
    if (v.srcObject !== stream) v.srcObject = stream;
    const pr = v.play(); if (pr && pr.catch) pr.catch(() => { /* gesture needed */ });
  };
  pc.onconnectionstatechange = () => {
    dlog('rtc: conn', pc.connectionState);
    if (pc.connectionState === 'connected') rtcStatus('');
    else if (pc.connectionState === 'failed') rtcStatus('Connection failed - check the network / TURN.');
  };
  const offer = await pc.createOffer();
  await pc.setLocalDescription(offer);
  await rtcAwaitIce(pc); // non-trickle: send one self-contained SDP
  const sdp = pc.localDescription.sdp;
  const gen = (++rtcGen);
  const ans = await rtcPost('/rtc/offer', {
    sdp,
    npub: rtcDeviceKey(),
    deviceId: deviceId,
    gen: gen,
    ufrag: rtcUfrag(sdp),
    mediaId: path,
    startTime: Math.floor(start || 0),
  });
  if (!ans || !ans.sdp) throw new Error('no answer (is this device authorized?)');
  await pc.setRemoteDescription({ type: 'answer', sdp: ans.sdp });
}

// rtcPost posts JSON to a keystone route with the auth header + keystoneId.
async function rtcPost(path, body) {
  const headers = { 'Content-Type': 'application/json' };
  if (authKey) headers['Authorization'] = 'Bearer ' + authKey;
  const r = await fetch(api(path), { method: 'POST', headers, body: JSON.stringify(body) });
  if (!r.ok) throw new Error('HTTP ' + r.status);
  return r.json();
}

// rtcAwaitIce resolves when ICE gathering completes (or a 3s cap), so the
// offer is self-contained (the server does the same - no per-candidate trickle).
function rtcAwaitIce(pc) {
  if (pc.iceGatheringState === 'complete') return Promise.resolve();
  return new Promise((resolve) => {
    let settled = false;
    const done = () => {
      if (settled) return; settled = true;
      pc.removeEventListener('icegatheringstatechange', check);
      resolve();
    };
    const check = () => { if (pc.iceGatheringState === 'complete') done(); };
    pc.addEventListener('icegatheringstatechange', check);
    setTimeout(done, 3000);
  });
}

function rtcUfrag(sdp) { const m = /a=ice-ufrag:(\S+)/.exec(sdp || ''); return m ? m[1] : ''; }

// --- remote-stream overlay ---------------------------------------------------
function rtcShowOverlay(title) {
  $('rtc-title').textContent = title || 'Remote stream';
  $('rtc-overlay').hidden = false;
  document.body.classList.add('no-scroll');
}
function rtcStatus(msg) { const s = $('rtc-status'); s.textContent = msg || ''; s.hidden = !msg; }

// rtcSeek repositions the server-side encode over the control channel: the
// server restarts ffmpeg at the new offset (-ss) and the same track delivers
// the new content. We advance our own base clock and reset the <video> clock.
function rtcSeek(delta) {
  if (!rtcControl || rtcControl.readyState !== 'open') { rtcStatus('Seek unavailable (not connected).'); return; }
  const v = $('rtc-video');
  const pos = Math.max(0, (rtcStartBase + (v.currentTime || 0)) + delta);
  rtcStartBase = pos;
  try { rtcControl.send(JSON.stringify({ type: 'seek', seconds: pos })); } catch (e) { return; }
  rtcStatus('Seeking to ' + fmtClock(pos) + '…');
  setTimeout(() => rtcStatus(''), 1500);
}

function rtcTeardownPeer() {
  if (rtcControl) { try { rtcControl.close(); } catch (e) { /* ignore */ } rtcControl = null; }
  if (rtcPeer) { try { rtcPeer.close(); } catch (e) { /* ignore */ } rtcPeer = null; }
}

function closeRemoteStream() {
  rtcTeardownPeer();
  const v = $('rtc-video');
  try { v.pause(); } catch (e) { /* ignore */ }
  v.srcObject = null;
  $('rtc-overlay').hidden = true;
  document.body.classList.remove('no-scroll');
  rtcCtx = null;
}

// fmtClock renders seconds as m:ss / h:mm:ss (small helper for the seek toast).
function fmtClock(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
  const mm = (h > 0 ? String(m).padStart(2, '0') : String(m));
  return (h > 0 ? h + ':' : '') + mm + ':' + String(s).padStart(2, '0');
}

// Overlay controls (guarded: the elements exist only in the current index.html).
(function wireRtcOverlay() {
  const close = document.getElementById('rtc-close');
  if (close) close.addEventListener('click', closeRemoteStream);
  const back = document.getElementById('rtc-back30');
  if (back) back.addEventListener('click', () => rtcSeek(-30));
  const fwd = document.getElementById('rtc-fwd30');
  if (fwd) fwd.addEventListener('click', () => rtcSeek(30));
})();

async function pickLocalDevice(row) {
  const p = pendingCast;
  connectGen++; // cancel any in-flight warm / sticky connect to a TV
  if (!p) {
    // Select "This device" as the casting output with nothing queued - symmetric
    // with pre-selecting a TV (which warms it). Make it sticky and tear down any
    // TV session so the next thing played stays local. (Previously a dead end
    // that just toasted "pick a video first", leaving an old TV sticky in force.)
    setPreferredTarget(LOCAL_TARGET);
    closeSheets();
    if (!localMode && lastStatus && lastStatus.sessionId) { try { await doTransport('/stop'); } catch (e) { /* ignore */ } }
    currentDevice = ''; lastStatus = null; pauseMsAnchor();
    toast('Playing on this device');
    return;
  }
  pendingCast = null;
  // Already playing here (issue #109): tapping "This device" while this same
  // item is the local session is a no-op - don't restart the <video>.
  if (localMode && playerCtx && playerCtx.path === p.path) { closeSheets(); return; }
  if (row) { row.classList.add('disabled'); row.appendChild(div('dev-spin')); }
  closeSheets();
  // Hand-off from a TV back to this device (issue #109): stop the cast session
  // so the TV releases the video, then resume locally at the captured cast
  // position (p.startTime came from the last /status poll via openTransportDevices).
  if (!localMode && lastStatus && lastStatus.sessionId) {
    // Refresh the resume point from the freshest poll before stopping the TV, so
    // local playback picks up where the cast is now (not the tap-time snapshot).
    if (lastStatus.mediaId === p.path && lastStatus.currentTime != null) {
      p.startTime = Math.max(0, Math.floor(lastStatus.currentTime));
    }
    try { await doTransport('/stop'); } catch (e) { /* resume locally regardless */ }
    pauseMsAnchor();  // no cast session → clear the lock-screen anchor (issue #14)
    currentDevice = '';
    lastStatus = null;
  }
  let start = (p.startTime != null) ? p.startTime : await resumeFor(p.path);
  start = Math.max(0, Math.floor(start));
  setPreferredTarget(LOCAL_TARGET); // "This device" is now the sticky target
  enterLocalPlayer({ path: p.path, title: p.title || stem(p.path), season: p.season }, start);
}

// enterLocalPlayer: leave any cast poll behind and open the local video stage.
function enterLocalPlayer(p, start) {
  stopStatusPoll();           // no cast session to reflect while local
  cancelLocalNext();
  localMode = true;
  relockBoost(); // boost is a fresh, deliberate opt-in each session (never on by default)
  recoveryMode = null; audioRecoverTried = 0; // fresh auto-recovery budget per file
  currentDevice = '';         // not a cast device
  playerCtx = { path: p.path, title: p.title, device: '', local: true, season: p.season };
  playerReturn = { view: seriesKey ? 'series' : 'library', groupKey: seriesKey };
  wireLocalVideo();
  $('view-player').classList.add('localplay');
  $('local-tap').hidden = false;
  $('fs-btn').hidden = false;
  updateCastTargetUI(); // in-player cast button reads "This device" (#109)
  showView('player');
  pushRoute(); // address bar → #/player/<path> (issue #106)
  loadLocalMedia(p.path, p.title, start);
}

// loadLocalMedia points the <video> at the file and (re)initialises the UI.
// Used for the first play and for local auto-advance to the next episode.
// Before the <video> loads, the /client-caps preflight (refs #47) asks the
// server whether this browser can decode the file: when a transcode is
// needed (e.g. HEVC) the honest overlay replaces the black screen; a
// remux-only plan still tries direct playback (the browser may well demux
// the container itself).
let lastLocalPlan = null; // the most recent preflight result for the overlay
let localRecode = false; // set when playback of a stream-copy failed, so we re-request with ?recode=1 (server re-encodes)

function loadLocalMedia(path, title, start) {
  if (!shuffleActive(path)) clearShuffle(); // playing anything outside the shuffle set ends shuffle
  playerCtx.path = path;
  playerCtx.title = title;
  promoteContinue(path); // jump this title to the head of Continue watching (issue #106)
  localPendingStart = Math.max(0, Math.floor(start || 0));
  removeLocalTrack();
  localSubTrack = 'off';  // reset the subtitle selection for the new file (issue #113)
  localAudioTrack = null; // reset to the default audio track for the new file (issue #2)
  $('cc').classList.remove('on');
  $('local-unplayable').hidden = true;
  $('transcode-badge').hidden = true;
  updatePlayerArt(path);            // sets the media-session artwork name too
  setLocalNowText(true);
  lastPos = 0; lastDur = 0; isPlaying = true;
  setPlayIcon(true);
  $('seek-fill').style.width = '0%';
  $('seek-thumb').style.left = '0%';
  $('pos-label').textContent = '0:00';
  $('dur-label').textContent = '0:00';
  hideUpNext();
  lastLocalPlan = null;
  localRecode = false; // a new title: try the efficient delivery first, recode only if playback fails
  preflightLocalPlay(path);
}

// preflightLocalPlay runs the capability handshake, then either blocks with
// the honest overlay or starts the direct <video> playback.
async function preflightLocalPlay(path) {
  const plan = await localPlayPreflight(path);
  if (!localMode) return; // the user left the player while we asked
  lastLocalPlan = plan;
  // Server-side beacon of the preflight outcome, so a "no audio" report is
  // diagnosable: whether the phone got a plan at all (a null plan = the caps POST
  // never answered, which sends it down the direct path) and what it said.
  postClientLog({ ev: 'preflight', file: basename(path), gotPlan: !!plan, success: !!(plan && plan.success), reason: (plan && plan.reason) || '', transcodeNeeded: !!(plan && plan.transcodeNeeded), transcodeAudio: !!(plan && plan.transcodeAudio) });
  // Make the chosen local-playback path visible (issue: better logging): the
  // server's verdict decides direct <video> vs an HLS transcode at the same URL.
  if (plan) dlog('localplay: verdict', basename(path), 'transcodeNeeded=' + plan.transcodeNeeded, 'transcodeAudio=' + plan.transcodeAudio, 'direct=' + plan.direct, 'src=' + (plan.sourceCodec || '?'), '"' + (plan.message || '') + '"');
  else dlog('localplay: verdict', basename(path), '(no plan - server did not answer; direct <video>)');
  if (plan && plan.success && plan.transcodeNeeded) {
    if (plan.transcodeAvailable === false) {
      // The server has no encoder for this source - nothing playable to
      // deliver. Honest overlay, no black screen, cast fallback offered.
      showUnplayable(plan);
      return;
    }
    // refs #104: the server now transcodes unsupported codecs on-demand at the
    // SAME media URL. Surface honest transcode state and fall through to play
    // the URL - the server decides direct vs transcoded from /client-caps.
    paintLocalTranscodeBadge(plan);
  }
  // Direct, remux-only, or server-transcoded: point <video> at the media URL
  // and let the server deliver a playable stream. A decode/load error still
  // falls back to the overlay.
  startDirectPlay(path);
}

// Local transcode-state chip from the /client-caps plan (mirrors the cast
// paintTranscodeBadge, refs #47/#104).
function paintLocalTranscodeBadge(plan) {
  const b = $('transcode-badge');
  if (!plan || !plan.transcodeNeeded) { b.hidden = true; return; }
  b.hidden = false;
  b.textContent = plan.message || 'Transcoding for this device…';
  b.classList.toggle('warn', plan.transcodeAvailable === false);
}

// --- HLS transcode playback (refs #104) --------------------------------------
// When the source codec isn't browser-decodable the server transcodes it to an
// HLS stream at the SAME mediaUrl(path). Safari/iOS play the m3u8 natively via
// <video src>; other browsers need the vendored hls.js (lazy-loaded on demand,
// same-origin so it's CSP-safe).
let hlsInstance = null;
// bufferedAhead is how many seconds of media sit buffered from the playhead on.
function bufferedAhead(v) {
  const t = v.currentTime, b = v.buffered;
  for (let i = 0; i < b.length; i++) if (b.start(i) <= t + 0.25 && b.end(i) > t) return b.end(i) - t;
  return 0;
}
function destroyHls() { if (hlsInstance) { try { hlsInstance.destroy(); } catch (e) { /* ignore */ } hlsInstance = null; } }
function nativeHLS() { return !!localVideo.canPlayType && localVideo.canPlayType('application/vnd.apple.mpegurl') !== ''; }

// playbackModeOverride: the on-screen Playback tester can force a delivery path
// ('hlsjs' | 'native' | 'direct') so a silent-audio report is A/B testable on
// the real device. null = automatic (pickPlaybackMode). Persisted so a reload
// keeps the tester's choice.
let playbackModeOverride = (() => {
  try { return localStorage.getItem('upcast.pwa.playbackMode') || null; } catch (e) { return null; }
})();

// pickPlaybackMode decides how the <video> element is fed. The tester's override
// wins when set; otherwise a transcoding source uses 'hlsjs' (hls.js over MSE,
// with a native-HLS fallback baked into startDirectPlay for MSE-less platforms)
// and a direct source is a plain file. We deliberately do NOT auto-pick native
// HLS from canPlayType: Chrome/Chromium/Edge answer 'maybe' yet drop the audio.
function pickPlaybackMode(transcoding) {
  if (recoveryMode) return recoveryMode; // the audio watchdog forced a path for this file
  if (playbackModeOverride === 'direct' || playbackModeOverride === 'hlsjs' || playbackModeOverride === 'native') {
    return playbackModeOverride;
  }
  return transcoding ? 'hlsjs' : 'direct';
}

// --- audio-health watchdog (self-healing "video plays but no audio") ----------
// The primary fix routes transcoded HLS through hls.js so audio plays; this is
// the backstop that answers "why can't it detect no audio and switch?". A few
// seconds after playback starts it reads the WebKit decode counters: if the
// server is delivering an audio track and the VIDEO byte count is climbing while
// the AUDIO byte count is stuck at 0 (and we are not muted), the sound is being
// silently dropped. It then recovers automatically, bounded so it can never
// loop. recoveryMode is transient (per file) and beats the tester override so
// the recovery actually takes; an EXPLICIT tester choice is respected (reported,
// not overridden). The element's own audioTracks list is not trusted here: Chrome
// ships it disabled, so "there is an audio track" comes from the server plan.
let recoveryMode = null;    // 'hlsjs' auto-recovery path for the current file, or null
let audioRecoverTried = 0;  // bounded auto-recovery attempts for the current file
let audioWatchdog = null;
function clearAudioWatchdog() { if (audioWatchdog) { clearTimeout(audioWatchdog); audioWatchdog = null; } }

// audioSeemsSilent reports the "video decoding, zero audio, not muted" state from
// the WebKit decode counters. Returns false when it cannot tell (no counters, e.g.
// Firefox, which already uses hls.js and has sound) or when the user muted.
// window.__forceSilentOnce is a one-shot test hook.
function audioSeemsSilent() {
  const v = localVideo;
  if (typeof v.webkitVideoDecodedByteCount !== 'number') return false; // no counters: cannot claim silence
  if (v.muted || !(v.volume > 0)) return false;                        // muted is not a fault
  if (window.__forceSilentOnce) { window.__forceSilentOnce = false; return true; }
  return (v.webkitVideoDecodedByteCount > 0) && ((v.webkitAudioDecodedByteCount || 0) === 0);
}

// armAudioWatchdog schedules the check, but only when the server is actually
// delivering an audio track (transcodeAudio / an hls-ao requirement), so silent
// content and audio-less clips never trip it.
function armAudioWatchdog(path, mode) {
  clearAudioWatchdog();
  const plan = lastLocalPlan;
  const audioExpected = !!(plan && (plan.transcodeAudio ||
    (plan.hlsRequiredTypes && plan.hlsRequiredTypes.indexOf('hls-ao') >= 0)));
  // Arm when audio is expected OR when there is NO plan to know from (a failed or
  // absent preflight - e.g. a deep-link boot, or the caps POST that never landed):
  // a silent DIRECT play must still self-heal. A file that is genuinely audio-less
  // just reports audio-ok (video-only) and never recovers, so arming widely is safe.
  // Also arm when the plan is UNTRUSTWORTHY: a null plan (no preflight answer) OR
  // a success:false "cannot-analyze" verdict, whose transcodeAudio:false we must
  // NOT believe. That degenerate verdict (clientcaps decideClientCaps !ok path,
  // never logged) is what left an E-AC-3 file playing direct and silent.
  if (!audioExpected && plan && plan.success !== false) return;
  if (typeof localVideo.webkitVideoDecodedByteCount !== 'number') return; // undetectable on this browser
  audioWatchdog = setTimeout(() => checkAudioHealth(path, mode), 5000);
}

function checkAudioHealth(path, mode) {
  audioWatchdog = null;
  if (!localMode || !playerCtx || playerCtx.path !== path) return; // user moved on
  if (!audioSeemsSilent()) { postClientLog({ ev: 'audio-ok', file: basename(path), mode: mode }); return; }
  postClientLog({ ev: 'audio-silent-detected', file: basename(path), mode: mode, forced: !!playbackModeOverride, tried: audioRecoverTried });
  // Respect an explicit tester choice: report the result, do not override it.
  if (playbackModeOverride) {
    toast('No audio on the "' + mode + '" path. Open the HD menu to pick another.');
    return;
  }
  const pos = Math.max(0, Math.floor(localVideo.currentTime || lastPos || 0));
  if (audioRecoverTried < 2) {
    audioRecoverTried++;
    recoveryMode = 'hlsjs';         // force the reliable path and restart at position
    renderLocalQualityLabel();
    toast(audioRecoverTried === 1 ? 'No audio detected, recovering...' : 'Still no audio, retrying...');
    localPendingStart = pos;
    startDirectPlay(path);
    return;
  }
  // Exhausted: never loop. Say so honestly and leave the tester as the manual path.
  postClientLog({ ev: 'audio-silent-unrecovered', file: basename(path), mode: mode });
  toast('Audio is not playing on this browser. Open the HD menu to try another path.');
}

// postClientLog fire-and-forgets a small JSON diagnostic to the server so the
// host log records what each browser did (the "log everything" ask). Best
// effort: a missing endpoint or offline server is ignored.
function postClientLog(obj) {
  try {
    fetch('/client-log', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(obj),
      keepalive: true,
    }).catch(() => {});
  } catch (e) { /* ignore */ }
}

// reportClientPlay logs, per local play, the path the client chose (mode) plus
// what the browser supports, then samples the decode counters a few seconds in.
// If the video is decoding while zero audio has decoded, that is precisely the
// "video plays, no audio" failure, and it now shows up on the server instead of
// only in the user's browser.
function reportClientPlay(path, mode, transcoding) {
  postClientLog({
    ev: 'localplay', file: basename(path), mode: mode, transcoding: !!transcoding,
    nativeHLS: nativeHLS(), mse: !!window.MediaSource, ua: navigator.userAgent,
    audio: buildCapsDescriptor().codecs.audio,
  });
  const t0 = (typeof performance !== 'undefined' && performance.now) ? performance.now() : Date.now();
  setTimeout(() => {
    if (!localMode) return;
    const v = localVideo;
    const hasCounters = typeof v.webkitVideoDecodedByteCount === 'number';
    const adec = v.webkitAudioDecodedByteCount || 0;
    const vdec = v.webkitVideoDecodedByteCount || 0;
    const now = (typeof performance !== 'undefined' && performance.now) ? performance.now() : Date.now();
    postClientLog({
      ev: 'localplay-health', file: basename(path), mode: mode,
      t: Math.round((now - t0) / 1000), audioDecoded: adec, videoDecoded: vdec,
      muted: v.muted, volume: Math.round((v.volume || 0) * 100),
      silent: hasCounters ? (vdec > 0 && adec === 0) : null,
    });
  }, 6000);
}

let hlsLibPromise = null;
function loadHlsLib() {
  if (window.Hls) return Promise.resolve(window.Hls);
  if (hlsLibPromise) return hlsLibPromise;
  hlsLibPromise = new Promise((resolve, reject) => {
    const s = document.createElement('script');
    // ?v=<shell hash> so hls.min.js caches immutable and busts per build (matches the
    // fingerprinted app.js/app.css); read the version off our own <script src="app.js?v=..">.
    let hv = '';
    try { const sc = document.querySelector('script[src*="app.js?v="]'); const m = sc && /[?&]v=([^&]+)/.exec(sc.src); if (m) hv = m[1]; } catch (e) {}
    s.src = 'hls.min.js' + (hv ? ('?v=' + hv) : ''); // /app/hls.min.js (embedded, same-origin)
    s.onload = () => resolve(window.Hls);
    s.onerror = () => { hlsLibPromise = null; reject(new Error('hls.js failed to load')); };
    document.head.appendChild(s);
  });
  return hlsLibPromise;
}

function startDirectPlay(path) {
  destroyHls();
  localVideo.hidden = false;
  clearLoadWatchdog();
  clearAudioWatchdog();
  // A server-side transcode can take longer to produce the first bytes than a
  // direct file, so give it a longer grace before the honest overlay (refs #104).
  // Use the HLS path whenever the SERVER will deliver HLS, which is any source
  // the browser can't direct-play: a codec transcode (plan.transcodeNeeded) OR
  // a container-only remux the browser can't demux itself (plan.hls - e.g. a
  // .mkv on iOS/Safari). transcodeAvailable stays the guard that an encoder
  // actually exists to produce the stream.
  // A success:false plan (the server could not analyze the file this time) is NOT
  // trustworthy - its transcodeAudio:false must not send us down the raw direct
  // path where the browser drops an undecodable audio track. Treat it as needs-HLS
  // so we transcode from the first frame (the analysis usually succeeds on the
  // ?hls=1 GET even when the preflight raced); the watchdog is the further backstop.
  const untrustedPlan = !!(lastLocalPlan && lastLocalPlan.success === false);
  const needHLS = untrustedPlan || (lastLocalPlan && (lastLocalPlan.transcodeNeeded || (lastLocalPlan.hls && !lastLocalPlan.direct)));
  const transcoding = !!(needHLS && lastLocalPlan.transcodeAvailable !== false);
  loadWatchdog = setTimeout(() => { if (localMode && !(localVideo.readyState >= 1)) showUnplayable(lastLocalPlan); }, transcoding ? 30000 : 9000);
  const url = localMediaUrl(path); // includes the ?audio= override when a track is chosen (#2)
  const mode = pickPlaybackMode(transcoding); // 'direct' | 'hlsjs' (auto, or forced by the on-screen tester)
  localNativePlayback = (mode !== 'hlsjs'); // AirPlay rides the native src path, not MSE (may flip true on a no-MSE fallback)
  reportClientPlay(path, mode, transcoding);  // server-side log of the chosen client path (issue: log everything)
  if (mode === 'hlsjs') {
    // Play the server's HLS (H.264/AAC) via hls.js on EVERY browser that has MSE.
    // Do NOT trust canPlayType('application/vnd.apple.mpegurl'): Chrome, Chromium
    // and Edge all answer 'maybe' yet have no dependable native HLS on the
    // desktop, so the video track plays while the AAC audio track is silently
    // dropped ("video plays, zero audio"). hls.js decodes the AAC reliably over
    // MSE. A platform with native HLS but no MSE (iPhone Safari) is covered by
    // the fallback below.
    localVideo.removeAttribute('src');
    loadHlsLib().then((Hls) => {
      if (!localMode) return; // user left the player while the lib loaded
      if (Hls && Hls.isSupported()) {
        dlog('hls: attach (MSE)', url);
        // Buffer config. backBufferLength: hls.js defaults it to Infinity, so on a VOD it never
        // evicts played media, which fills the MSE SourceBuffer quota and stalls forward appends.
        // Evict behind to keep the quota free. maxBufferLength 120: read ~2 min ahead so a brief
        // network drop does not stall (the local HLS server serves far faster than realtime).
        // hls.js's default maxBufferSize (60MB) caps the forward buffer by BYTES, so a high-bitrate
        // 2-min read-ahead cannot refill the quota. A deep read-ahead does not thrash the server:
        // sequential buffering stays within the encoder frontier; only a SEEK restarts the session.
        // startPosition: begin loading AT the resume point, not 0, so a resumed title does not freeze
        // ~20s while hls.js buffers 0 -> resume to catch up (it also makes the server open the
        // session at that point). loadedmetadata still re-applies currentTime as a belt-and-braces.
        hlsInstance = new Hls({ enableWorker: true, backBufferLength: 30, maxBufferLength: 120, maxMaxBufferLength: 120, startPosition: (localPendingStart > 0 ? localPendingStart : -1) });
        hlsInstance.on(Hls.Events.MANIFEST_PARSED, () => {
          dlog('hls: MANIFEST_PARSED, play');
          const pr = localVideo.play(); if (pr && pr.catch) pr.catch(() => {});
        });
        // fMP4 copy watchdog. The server stream-copies HEVC/AV1 into fMP4 (&vcopy=fmp4)
        // only when this browser's MediaSource said it plays the codec, but a decoder
        // can accept a codec and still never advance. If playback has data buffered
        // ahead yet has not moved 12s after the first fragment landed, fall back to the
        // re-encode exactly as a fatal media error does (once per title).
        const myHls = hlsInstance;
        let fmp4Copy = false, fmp4Timer = null;
        hlsInstance.on(Hls.Events.LEVEL_LOADED, (evt, data) => {
          const f = data && data.details && data.details.fragments && data.details.fragments[0];
          fmp4Copy = /[?&]vcopy=fmp4/.test((f && (f.relurl || f.url)) || '');
          if (fmp4Copy) dlog('hls: delivery = original video stream-copied into fMP4');
        });
        hlsInstance.on(Hls.Events.FRAG_BUFFERED, () => {
          if (!fmp4Copy || fmp4Timer || localRecode) return;
          const t0 = localVideo.currentTime;
          fmp4Timer = setTimeout(() => {
            if (hlsInstance !== myHls || !localMode || localRecode) return;
            const moved = localVideo.currentTime - t0;
            dlog('hls: fMP4 copy check, moved', moved.toFixed(1) + 's', 'ahead', bufferedAhead(localVideo).toFixed(1) + 's', 'paused', localVideo.paused);
            if (!localVideo.paused && moved < 0.5 && bufferedAhead(localVideo) >= 1) {
              localRecode = true;
              dlog('hls: fMP4 copy did not advance in 12s -> recode fallback (server re-encode to H.264)');
              localPendingStart = Math.max(0, Math.floor(localVideo.currentTime || localPendingStart || 0));
              startDirectPlay(path);
            }
          }, 12000);
        });
        hlsInstance.on(Hls.Events.ERROR, (evt, data) => {
          dlog('hls: ERROR', data && data.type, data && data.details, 'fatal', !!(data && data.fatal));
          if (!(data && data.fatal)) return;
          // Client tells the server the output did not play: a fatal MEDIA error means
          // MSE could not decode/append the delivered codec (e.g. an HEVC-in-TS stream-
          // copy). Re-request the SAME title with recode=1 (via localMediaUrl) so the
          // server re-encodes to H.264. Once per title (localRecode guards a loop); a
          // NETWORK error is left to hls.js / the honest overlay as before.
          const mediaErr = !!(Hls.ErrorTypes && data.type === Hls.ErrorTypes.MEDIA_ERROR);
          if (mediaErr && !localRecode) {
            localRecode = true;
            dlog('hls: media-error -> recode fallback (server re-encode to H.264)');
            localPendingStart = Math.max(0, Math.floor(localVideo.currentTime || localPendingStart || 0));
            startDirectPlay(path);
            return;
          }
          showUnplayable(lastLocalPlan);
        });
        hlsInstance.loadSource(url);
        hlsInstance.attachMedia(localVideo);
      } else {
        // No MSE: fall back to the platform's native HLS (iPhone Safari plays the
        // m3u8 + AAC itself). If it truly cannot, the <video> error handler shows
        // the honest overlay.
        dlog('hls: no MSE, native HLS', url);
        localNativePlayback = true; updateAirplayBtn(); // native HLS is AirPlay-able (iPhone Safari)
        localVideo.src = url; localVideo.load();
        const pr = localVideo.play(); if (pr && pr.catch) pr.catch(() => {});
      }
    }).catch(() => { if (localMode) showUnplayable(lastLocalPlan); });
  } else {
    // 'direct': the browser decodes the source file itself. The tester may also
    // force 'native' here to feed the m3u8 straight to the element for A/B.
    localVideo.src = url;
    localVideo.load();
    const pr = localVideo.play();
    if (pr && pr.catch) pr.catch(() => { /* autoplay may need a gesture; controls show */ });
  }
  requestWake();
  showControls();
  updateAirplayBtn(); // reflect AirPlay availability for the chosen path
  renderLocalQualityLabel(); // reflect the delivery path on the HD button
  armAudioWatchdog(path, mode); // self-heal a silent-audio delivery (see checkAudioHealth)
}

let loadWatchdog = null;
function clearLoadWatchdog() { if (loadWatchdog) { clearTimeout(loadWatchdog); loadWatchdog = null; } }

function wireLocalVideo() {
  if (localVideoWired) return;
  localVideoWired = true;
  localVideo.addEventListener('loadedmetadata', () => {
    clearLoadWatchdog();
    lastDur = localVideo.duration || 0;
    $('dur-label').textContent = fmt(lastDur);
    if (localPendingStart > 0 && (!lastDur || localPendingStart < lastDur - 1)) {
      try { localVideo.currentTime = localPendingStart; } catch (e) { /* ignore */ }
    }
    localPendingStart = 0;
    // Audio must actually play on load (#114): honor the volume slider + mute
    // state and enable any audio track hls.js/MSE left disabled. Also reflects
    // the resulting volume onto the slider (applyLocalAudioDefaults → volumechange).
    applyLocalAudioDefaults();
  });
  localVideo.addEventListener('timeupdate', onLocalTimeUpdate);
  localVideo.addEventListener('play', onLocalPlay);
  localVideo.addEventListener('pause', onLocalPause);
  // Re-assert audio defaults once frames are actually flowing - some browsers
  // only expose/settle the audio track after playback starts (#114).
  localVideo.addEventListener('playing', applyLocalAudioDefaults);
  localVideo.addEventListener('volumechange', onLocalVolume);
  localVideo.addEventListener('ended', onLocalEnded);
  localVideo.addEventListener('error', showUnplayable);
  // An audio track arriving late (MSE/hls.js) must be enabled too (#114).
  if (localVideo.audioTracks && localVideo.audioTracks.addEventListener) {
    localVideo.audioTracks.addEventListener('addtrack', applyLocalAudioDefaults);
  }
  // Tap the frame to toggle play/pause (YouTube-style), revealing the transport
  // briefly and flashing a big center play/pause glyph (#2 tap-to-pause).
  $('local-tap').addEventListener('click', onLocalSurfaceTap);
  localVideo.addEventListener('click', onLocalSurfaceTap);

  // AirPlay (Safari only): reveal the button when a target is on the network and
  // reflect the active state. Feature-detected, so a no-op everywhere else.
  if (airplaySupported()) {
    localVideo.addEventListener('webkitplaybacktargetavailabilitychanged', (e) => {
      airplayAvailable = (e.availability === 'available');
      dlog('airplay: target availability', e.availability);
      updateAirplayBtn();
    });
    localVideo.addEventListener('webkitcurrentplaybacktargetiswirelesschanged', () => {
      dlog('airplay: wireless', localVideo.webkitCurrentPlaybackTargetIsWireless);
      updateAirplayBtn();
    });
    $('airplay-btn').addEventListener('click', () => {
      try { localVideo.webkitShowPlaybackTargetPicker(); }
      catch (e) { dlog('airplay: picker failed', e && e.message); }
    });
  }
}

// applyLocalAudioDefaults makes local audio audible on load and keeps it that
// way (issue #114). It is idempotent - safe to call from loadedmetadata, the
// 'playing' event, and audioTracks 'addtrack'. It does three things:
//   • localVideo.muted  = the user's mute toggle (default UNMUTED),
//   • localVideo.volume = the #volume slider value / 100 (only while unmuted, so
//     a mute doesn't zero the underlying volume the slider must later restore),
//   • enables the audio track when NONE is enabled (hls.js/MSE can leave the
//     decoded track disabled → video plays but is silent). The "none enabled"
//     guard means a real multi-track selection is never overridden.
function applyLocalAudioDefaults() {
  if (!localMode) return;
  localVideo.muted = localMuted;
  if (!localMuted) {
    const v = +$('volume').value;
    if (isFinite(v) && v > 0) localVideo.volume = Math.min(1, Math.max(0, v / 100));
  }
  enableLocalAudioTracks();
  // Re-assert any active boost once frames flow (this 'playing' fires after a
  // gesture-driven play, so the AudioContext can resume): builds the graph for a
  // persisted boost, and keeps the context awake so audio keeps passing through.
  if (localBoost > 1) ensureBoostGraph((ok) => { if (ok) applyLocalBoost(); });
  else applyLocalBoost();
}

// --- volume boost, integrated into the main volume slider -------------------
// The slider spans 0-200: 0-100 is normal volume, 100-200 is BOOST (the element
// / receiver is pinned at 100% and a 1.0-2.0 gain layered on top). Local uses a
// Web Audio GainNode (instant); casting uses a server-side ffmpeg gain (a
// transcode restart, so it is debounced). Going above 100% is GATED behind a
// deliberate "100%+" tap (with a warning) that raises the ceiling to 200; the
// boost zone is shown in a warning color. Off by default; re-gated per player.
// Web Audio safety: the element is routed through the graph ONLY once the
// AudioContext is running (created/resumed in a gesture), never a suspended one
// (which would silence playback); a user who never boosts gets no graph at all.
const MAXVOL = 200;
let localBoost = 1; // local Web Audio gain (1..2), derived from the slider
let castBoost = 1;  // cast ffmpeg gain (1..2), server-authoritative (mirrored via /status)
let boostArmed = false;  // has the user opted past 100% for this player session
let boostWarned = false; // show the over-100 warning once per page load
let castBoostPending = false, castBoostTimer = null;
let boostCtx = null, boostSrc = null, boostGain = null, boostReady = false, boostFailed = false;

function ensureBoostGraph(cb) {
  if (boostReady) { if (cb) cb(true); return; }
  if (boostFailed) { if (cb) cb(false); return; }
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) { boostFailed = true; if (cb) cb(false); return; }
  try {
    if (!boostCtx) boostCtx = new AC();
    const connect = () => {
      if (boostReady) { if (cb) cb(true); return; }
      if (boostCtx.state !== 'running') { if (cb) cb(false); return; } // not a gesture yet: stay off, never silence
      try {
        boostSrc = boostCtx.createMediaElementSource(localVideo); // once per element, for its lifetime
        boostGain = boostCtx.createGain();
        boostGain.gain.value = 1;
        boostSrc.connect(boostGain).connect(boostCtx.destination);
        boostReady = true;
        if (cb) cb(true);
      } catch (e) { boostFailed = true; dlog('boost graph connect failed', e); if (cb) cb(false); }
    };
    if (boostCtx.state === 'running') connect();
    else boostCtx.resume().then(connect).catch(() => { if (cb) cb(false); });
  } catch (e) { boostFailed = true; dlog('boost graph failed', e); if (cb) cb(false); }
}

function applyLocalBoost() {
  if (!boostReady || !boostGain || !boostCtx) return;
  const g = Math.max(1, Math.min(2, localBoost));
  try { boostGain.gain.setTargetAtTime(g, boostCtx.currentTime, 0.04); } // ramp, no click
  catch (e) { try { boostGain.gain.value = g; } catch (e2) {} }
  if (boostCtx.state === 'suspended') boostCtx.resume().catch(() => {});
}

// updateVolLabel reflects a slider value (0-200): the number, plus a clear
// over-100 treatment (warning color on the label and the slider fill), and it
// reveals the boost gate chip at the gated ceiling (full volume, not yet armed).
function updateVolLabel(v) {
  const lbl = $('vol-label'), sl = $('volume');
  if (lbl) { lbl.textContent = v > 100 ? v + '%' : String(v); lbl.classList.toggle('over', v > 100); }
  if (sl) sl.classList.toggle('boosting', v > 100);
  const chip = $('vol-boost');
  if (chip) chip.hidden = boostArmed || v < 100; // offer the unlock only at the ceiling
}

// armBoost is the deliberate extra step: raise the slider ceiling to 200 and
// warn once that boost can distort. Building the local Web Audio graph needs a
// user gesture; this tap is it.
function armBoost() {
  boostArmed = true;
  const sl = $('volume'); if (sl) sl.max = MAXVOL;
  const chip = $('vol-boost'); if (chip) chip.hidden = true;
  if (!boostWarned) { boostWarned = true; toast('Boosting above 100% is louder than the source intends and can distort'); }
  if (localMode) ensureBoostGraph(() => {}); // warm the graph now, while this gesture is live
}

// relockBoost re-gates the slider (ceiling back to 100, boost off). Called when a
// player opens so boost is always a fresh, deliberate opt-in (never on by
// default). A cast already boosted server-side is re-reflected by /status.
function relockBoost() {
  boostArmed = false;
  localBoost = 1; castBoost = 1;
  const sl = $('volume');
  if (sl) {
    sl.max = 100;
    if (+sl.value > 100) { sl.value = 100; setVolStyle(100); updateVolLabel(100); }
  }
  const chip = $('vol-boost'); if (chip) chip.hidden = true;
  applyLocalBoost();
}

// scheduleCastBoost debounces the server /audio-boost (each change restarts the
// transcode), so dragging through the boost zone applies ONE restart on release.
function scheduleCastBoost(gain) {
  castBoost = gain; castBoostPending = true;
  if (castBoostTimer) clearTimeout(castBoostTimer);
  castBoostTimer = setTimeout(() => { castBoostTimer = null; sendCastBoost(gain); }, 700);
}

// sendCastBoost applies the cast gain server-side (/audio-boost). On failure (a
// direct or passthrough cast that cannot be filtered) it tells the user; the
// next /status poll re-syncs the button to the real server gain.
async function sendCastBoost(gain) {
  try {
    const j = await jget('/audio-boost?gain=' + gain);
    if ((!j || !j.success) && gain > 1) toast('Boost is not available for this cast');
  } catch (e) { toast('Boost request failed'); }
  castBoostPending = false;
}

// enableLocalAudioTracks turns on the element's audio track(s) only when the
// browser exposes audioTracks AND none is currently enabled - so it fixes the
// "silent transcode" (nothing enabled) without fighting a deliberate track pick.
function enableLocalAudioTracks() {
  const tracks = localVideo.audioTracks;
  if (!tracks || !tracks.length) return;
  for (let i = 0; i < tracks.length; i++) if (tracks[i].enabled) return; // something is on - leave it
  for (let i = 0; i < tracks.length; i++) tracks[i].enabled = true;
}

// A tap on the video surface toggles play/pause (routed through the element's
// play/pause events → onLocalPlay/onLocalPause/setPlayIcon), reveals the
// transport briefly, and flashes the big center glyph (#2).
function onLocalSurfaceTap() {
  if (!localMode) return;
  // Tap-to-reveal, tap-again-to-toggle: a tap while the chrome is HIDDEN only
  // brings the controls up; only a tap while they are VISIBLE toggles play/pause.
  // So a tap never pauses instantly (the reported bug). The play/pause BUTTON and
  // the spacebar/K key still toggle immediately (localPlayPauseToggle).
  if (isControlsHidden()) { showControls(); return; }
  localPlayPauseToggle();
}
function localPlayPauseToggle() {
  if (!localMode) return;
  const resuming = localVideo.paused;
  toggleLocalPlay();
  flashLocalPlayPause(resuming); // ▶ when resuming, ⏸ when pausing
  showControls();
}
function toggleLocalPlay() {
  if (localVideo.paused) { const pr = localVideo.play(); if (pr && pr.catch) pr.catch(() => {}); }
  else localVideo.pause();
}

// flashLocalPlayPause shows a large, centered play/pause affordance that scales
// up and fades out (YouTube-style), then removes itself. Purely visual - it
// never intercepts taps (pointer-events:none) and honors reduced-motion.
function flashLocalPlayPause(playing) {
  const host = $('local-flash');
  if (!host) return;
  host.className = 'local-flash' + (playing ? ' is-play' : ' is-pause');
  // Restart the animation even on a rapid re-tap.
  host.hidden = false;
  // reflow so re-adding the class re-triggers the CSS animation
  void host.offsetWidth;
  host.classList.add('show');
  if (flashLocalPlayPause._t) clearTimeout(flashLocalPlayPause._t);
  flashLocalPlayPause._t = setTimeout(() => { host.classList.remove('show'); host.hidden = true; }, 650);
}

function onLocalTimeUpdate() {
  if (!localMode) return;
  const cur = localVideo.currentTime || 0;
  const dur = localVideo.duration || 0;
  lastPos = cur; lastDur = dur;
  if (!dragging && dur > 0) {
    const pct = Math.min(100, (cur / dur) * 100);
    $('seek-fill').style.width = pct + '%';
    $('seek-thumb').style.left = pct + '%';
    $('pos-label').textContent = fmt(cur);
  }
  if (dur > 0) saveResume(playerCtx.path, cur, dur); // throttled (~1/10s)
  updateMediaSessionLocal();
}

function onLocalPlay() {
  if (!localMode) return;
  isPlaying = true; setPlayIcon(true); setLocalNowText(true);
  requestWake(); scheduleControlsHide(); updateLocalMini(); updateMediaSessionLocal();
}
function onLocalPause() {
  if (!localMode) return;
  isPlaying = false; setPlayIcon(false); setLocalNowText(false);
  releaseWake(); showControls(); updateLocalMini(); updateMediaSessionLocal();
  saveResumeNow();
}
function onLocalVolume() {
  if (!localMode || volDragging) return;
  const base = Math.round((localVideo.muted ? 0 : localVideo.volume) * 100);
  const v = localBoost > 1 ? Math.round(localBoost * 100) : base; // show the combined level when boosted
  $('volume').value = v; setVolStyle(v); updateVolLabel(v);
  setMuteIcon(localVideo.muted || base === 0);
}

// setMuteIcon swaps the volume button glyph (speaker ↔ muted speaker), tints it,
// and keeps the aria state in sync for screen readers (#112).
function setMuteIcon(muted) {
  const on = $('vol-ico-on'), off = $('vol-ico-off'), btn = $('vol-btn');
  setGlyphHidden(on, muted);   // SVG glyphs need toggleAttribute, not .hidden (#118)
  setGlyphHidden(off, !muted);
  if (btn) {
    btn.classList.toggle('muted', muted);
    btn.setAttribute('aria-pressed', muted ? 'true' : 'false');
    btn.setAttribute('aria-label', muted ? 'Unmute' : 'Mute');
    btn.title = muted ? 'Unmute' : 'Mute';
  }
}

// toggleLocalMute is the speaker button's action (#112): flip mute without
// touching the underlying volume, so unmuting restores the prior level. If the
// volume happens to be zero (user dragged the slider to 0), unmuting brings it
// back to a sensible default rather than staying silent.
function toggleLocalMute() {
  if (!localMode) return;
  localMuted = !localMuted;
  if (!localMuted && !(localVideo.volume > 0)) localVideo.volume = 0.4;
  localVideo.muted = localMuted;   // fires volumechange → onLocalVolume reflects slider + icon
  setMuteIcon(localMuted);          // reflect immediately even if the event is async
  showControls();
}

// Auto-advance (#11) locally: when the file ends, arm the next episode in the
// client-side series order (there is no server session to compute nextEpisode).
function onLocalEnded() {
  if (!localMode) return;
  saveResumeNow();
  const next = nextLocalEpisode(playerCtx.path);
  if (next) armLocalNext(next);
  else stopLocalPlayback();
}
// ---- shuffle play (a whole show's episodes in random order) ----------------
// Client-driven, like the receiver: a shuffled queue over ALL episodes; on end the next is
// drawn from the queue, reshuffling at the end of each pass, so it plays endlessly (kids).
// Local mode auto-advances client-side (nextLocalEpisode below); a cast plays the random
// first episode, then the server continues in series order.
let shuffle = { key: '', order: [], members: null, byPath: null };
function shuffleArr(a) { a = a.slice(); for (let i = a.length - 1; i > 0; i--) { const j = Math.floor(Math.random() * (i + 1)); const t = a[i]; a[i] = a[j]; a[j] = t; } return a; }
function shuffleActive(path) { return !!(shuffle.members && shuffle.members.has(path)); }
function clearShuffle() { shuffle = { key: '', order: [], members: null, byPath: null }; }
function startShuffle(g) {
  if (!g || !g.episodes || !g.episodes.length) return;
  const order = shuffleArr(g.episodes.map((e) => e.path));
  shuffle = { key: g.series, order, members: new Set(order), byPath: {} };
  g.episodes.forEach((e) => { shuffle.byPath[e.path] = e; });
  const first = shuffle.byPath[order[0]];
  const title = g.series + ' · ' + epLabel(first, g.episodes.indexOf(first));
  if (localMode) loadLocalMedia(first.path, title, 0);
  else startCast(first.path, title, null, null);
}
function shuffleNext(path) {
  let o = shuffle.order;
  const i = o.indexOf(path);
  let np;
  if (i >= 0 && i + 1 < o.length) np = o[i + 1];
  else { // end of a pass: reshuffle everything, avoid an immediate repeat
    o = shuffleArr(Array.from(shuffle.members));
    if (o.length > 1 && o[0] === path) { const t = o[0]; o[0] = o[1]; o[1] = t; }
    shuffle.order = o; np = o[0];
  }
  const e = shuffle.byPath[np];
  if (!e) return null;
  const g = currentSeriesGroup;
  const idx = g && g.episodes ? g.episodes.indexOf(e) : 0;
  return { path: np, title: (shuffle.key || (g && g.series) || '') + ' · ' + epLabel(e, idx) };
}

function nextLocalEpisode(path) {
  if (shuffleActive(path)) return shuffleNext(path);
  const f = findEpisode(path);
  if (f && f.idx + 1 < f.g.episodes.length) {
    const e = f.g.episodes[f.idx + 1];
    return { path: e.path, title: f.g.series + ' · ' + epLabel(e, f.idx + 1) };
  }
  return null;
}
function armLocalNext(next) {
  pendingLocalNext = next;
  showControls();
  $('upnext').hidden = false;
  $('upnext-title').textContent = next.title || stem(next.path);
  const doc = docForPath(next.path);
  const art = artSrc(doc);
  const artWrap = $('upnext-art-wrap');
  if (art) { $('upnext-art').src = art; artWrap.hidden = false; } else { artWrap.hidden = true; }
  $('upnext-cancel').hidden = false;
  let secs = 6;
  $('upnext-count').textContent = 'Playing in ' + secs + 's';
  clearLocalNextTimer();
  localNextTimer = setInterval(() => {
    secs--;
    if (secs <= 0) { clearLocalNextTimer(); loadLocalNext(); return; }
    $('upnext-count').textContent = 'Playing in ' + secs + 's';
  }, 1000);
}
function loadLocalNext() {
  const next = pendingLocalNext;
  cancelLocalNext();
  if (next) loadLocalMedia(next.path, next.title, 0);
}
function cancelLocalNext() { clearLocalNextTimer(); pendingLocalNext = null; hideUpNext(); }
function clearLocalNextTimer() { if (localNextTimer) { clearInterval(localNextTimer); localNextTimer = null; } }

function setLocalNowText(playing) {
  setNowText(playerCtx.path, playerCtx.title, '', playing);
  $('now-sub').textContent = playing ? 'Playing on this device' : 'Paused';
}

// --- local subtitles (CC) ----------------------------------------------------
// The CC button opens the tracks sheet (audio + subtitles) with the local
// file's subtitle tracks - sidecar files AND embedded text streams the server
// extracts to WebVTT (issue #113: E-AC-3 etc. force the local HLS transcode, so
// the embedded eng/spa subrip tracks are reachable and must be selectable, not
// only sidecars). The chosen track is fetched from /local-subtitle and attached
// as a <track>. Rendering: native TextTrack cues paint inside the <video> box
// (z-index 0), BEHIND the transport chrome's bottom gradient and over the
// letterbox, so they were invisible with the controls up. We keep the fetched
// track in mode='hidden' and paint its activeCues into the #local-subs overlay
// instead - above the chrome (z-index 3), lifted clear of the control bar while
// it's up (see liftLocalSubs), deterministic and screenshot-proof.

// showLocalTracks lists the local file's subtitle AND audio tracks in the shared
// tracks sheet (the same UI as the cast /track-list selector, issues #113/#2).
// Selection is client-side - local playback has no cast session, so there is no
// server-side "selected" state; localSubTrack / localAudioTrack track the
// current choices.
async function showLocalTracks() {
  closeSheets();
  closeResume();
  const sheet = $('view-tracks');
  sheet.hidden = false;
  document.body.classList.add('no-scroll');
  const body = $('tracks-body');
  body.textContent = '';
  body.appendChild(div('sheet-loading', 'Loading tracks…'));
  try {
    const j = await jget('/local-tracks?name=' + encodeURIComponent(basename(playerCtx.path)));
    const subs = (j && j.subtitle) || [];
    const audio = (j && j.audio) || [];
    body.textContent = '';
    // Subtitles: Off + one row per sidecar/embedded track.
    const subIdOf = (t) => (t.source === 'sidecar' ? 'sidecar' : 'track:' + t.track);
    const subRows = [{ identifier: 'off', title: 'Off', selected: localSubTrack === 'off' }]
      .concat(subs.map((t) => ({
        identifier: subIdOf(t), language: t.language, codec: t.codec, title: t.title,
        selected: localSubTrack === subIdOf(t),
      })));
    const subSec = tracksSection('Subtitles', subRows, selectLocalSubtitle);
    // OpenSubtitles remote source (issue #100): offered only when the server
    // says the file has no embedded/sidecar subtitle of its own.
    if (j && j.remote && j.remote.available) {
      appendRemoteSearchRow(subSec, j.remote.provider || 'OpenSubtitles');
    }
    body.appendChild(subSec);
    // Audio: one row per stream; the current choice (or the server default) wins.
    const audRows = audio.map((t) => ({
      identifier: 'audio:' + t.track,
      language: t.language,
      codec: t.codec + (t.channels ? ' · ' + t.channels + 'ch' : ''),
      title: t.title,
      selected: localAudioTrack != null ? localAudioTrack === t.track : !!t.default,
    }));
    body.appendChild(tracksSection('Audio', audRows, selectLocalAudio));
    if (audio.length <= 1) body.appendChild(div('tracks-note', 'This file has a single audio track.'));
    body.appendChild(subSizeSection()); // "Aa" size stepper lives in the CC sheet (#116)
    body.appendChild(subTimingSection()); // subtitle sync offset - local only (issue #30)
  } catch (e) {
    body.textContent = '';
    body.appendChild(div('sheet-loading', 'Tracks unavailable: ' + e.message));
  }
}

// selectLocalAudio switches the active audio track (issue #2). The local HLS
// transcode restarts with the chosen stream mapped (?audio=<idx>) at the current
// position; the subtitle selection is re-applied across the reload.
function selectLocalAudio(identifier) {
  const idx = parseInt(identifier.slice('audio:'.length), 10);
  if (!isFinite(idx) || localAudioTrack === idx) return;
  localAudioTrack = idx;
  const keepSub = localSubTrack;
  localPendingStart = Math.max(0, Math.floor(localVideo.currentTime || 0));
  destroyHls();
  startDirectPlay(playerCtx.path); // rebuilds the media URL via localMediaUrl (adds ?audio=)
  if (keepSub && keepSub !== 'off') setTimeout(() => selectLocalSubtitle(keepSub), 400);
}

// localMediaUrl is mediaUrl(path) plus the selected audio-stream override
// (issue #2). The default track sends no ?audio= (server picks the first).
function localMediaUrl(path) {
  const u = mediaUrl(path);
  const params = [];
  // Self-describe the transcode with ?hls=1 whenever the server will deliver HLS
  // (a codec transcode, or a container-only remux). This frees the media GET from
  // the IP-keyed /client-caps store, whose lookup fails when the preflight POST is
  // raced or arrives on a different key (over Tailscale / a proxy): the server then
  // hands over the raw file and the browser silently DROPS the undecodable audio
  // track - Futurama's H.264 + E-AC-3 played with no sound. ?hls=1 makes the GET
  // deliver the H.264/AAC stream regardless. Direct-playable sources add nothing.
  // recoveryMode==='hlsjs' means the audio watchdog CONFIRMED silent audio, so we
  // must get the AAC transcode regardless of what the (maybe null) plan said.
  if (recoveryMode === 'hlsjs' || (lastLocalPlan && lastLocalPlan.success === false) || (lastLocalPlan && (lastLocalPlan.transcodeNeeded || (lastLocalPlan.hls && !lastLocalPlan.direct)))) params.push('hls=1');
  if (localAudioTrack != null) params.push('audio=' + encodeURIComponent(localAudioTrack));
  // recode=1: playback of the server's stream-copy failed with a fatal MSE codec error
  // (e.g. HEVC-in-TS), so tell the server to re-encode to H.264 instead. Set by the hls.js
  // error handler, reset per title in loadLocalMedia. The "client tells the server the
  // output did not work" fallback (the server also re-encodes HEVC by default).
  if (localRecode) params.push('recode=1');
  return params.length ? (u + '?' + params.join('&')) : u;
}

// selectLocalSubtitle switches the active local subtitle track: 'off' detaches
// it; 'sidecar' fetches the sidecar WebVTT; 'track:<idx>' fetches the embedded
// stream <idx> extracted to WebVTT by the server; 'remote:<id>' downloads an
// OpenSubtitles result and serves it as WebVTT (issue #100).
function selectLocalSubtitle(identifier) {
  localSubTrack = identifier;
  if (identifier === 'off') {
    removeLocalTrack();
    $('cc').classList.remove('on');
    hideLocalSubs();
    return;
  }
  const base = '/local-subtitle?name=' + encodeURIComponent(basename(playerCtx.path));
  let url;
  if (identifier === 'sidecar') url = base;
  else if (identifier.indexOf('remote:') === 0) {
    url = '/opensubtitles/subtitle?id=' + encodeURIComponent(identifier.slice('remote:'.length));
  } else url = base + '&track=' + encodeURIComponent(identifier.slice('track:'.length));
  attachLocalTrackFromURL(url, (ok) => {
    if (ok) { $('cc').classList.add('on'); showLocalSubs(); }
    else { toast('Could not load that subtitle track.'); localSubTrack = 'off'; }
  });
}

// appendRemoteSearchRow adds a "Search online" action row to the Subtitles
// section (issue #100). Clicking it runs an OpenSubtitles search for the loaded
// file and renders the results as selectable rows.
function appendRemoteSearchRow(sec, provider) {
  const list = sec.querySelector('.sheet-list') || sec;
  const row = div('track-row');
  row.style.cursor = 'pointer';
  const main = div('track-main');
  main.appendChild(div('track-name', 'SEARCH ONLINE'));
  main.appendChild(div('track-sub', provider));
  row.appendChild(main);
  row.appendChild(div('track-check', '⌕'));
  row.addEventListener('click', searchOpenSubtitles);
  list.appendChild(row);
}

// searchOpenSubtitles queries the server's OpenSubtitles provider for the loaded
// file and renders the candidates in the tracks sheet. Selecting one downloads
// it as WebVTT through selectLocalSubtitle('remote:<id>'). Failures fall back to
// a message and never disturb playback (offline stance).
async function searchOpenSubtitles() {
  const body = $('tracks-body');
  body.textContent = '';
  body.appendChild(div('sheet-loading', 'Searching OpenSubtitles…'));
  try {
    const lang = (playerCtx && playerCtx.subLang) || 'en';
    const j = await jget('/opensubtitles/search?name=' + encodeURIComponent(basename(playerCtx.path)) + '&lang=' + encodeURIComponent(lang));
    const results = (j && j.results) || [];
    body.textContent = '';
    const rows = [{ identifier: 'off', title: 'Off', selected: localSubTrack === 'off' }]
      .concat(results.map((r) => ({
        identifier: 'remote:' + r.id,
        title: r.title || r.filename,
        language: r.language,
        codec: [r.hashMatch ? 'hash match' : r.matchedBy, r.downloads ? r.downloads + ' downloads' : '']
          .filter(Boolean).join(' · '),
        selected: localSubTrack === 'remote:' + r.id,
      })));
    body.appendChild(tracksSection('Online subtitles · ' + ((j && j.provider) || 'OpenSubtitles'), rows, selectLocalSubtitle));
    if (!results.length) body.appendChild(div('tracks-note', 'No online subtitles found for this file.'));
    const back = div('tracks-note', '← Back to tracks');
    back.style.cursor = 'pointer';
    back.addEventListener('click', showLocalTracks);
    body.appendChild(back);
  } catch (e) {
    body.textContent = '';
    body.appendChild(div('sheet-loading', 'Search failed: ' + e.message));
  }
}

// attachLocalTrackFromURL fetches a WebVTT from url and attaches it as the
// managed <track> (replacing any previous one).
function attachLocalTrackFromURL(url, cb) {
  removeLocalTrack();
  fetch(url)
    .then((r) => (r.ok ? r.text() : Promise.reject(new Error('no subs'))))
    .then((vtt) => {
      if (!localMode) return;
      localTrackURL = URL.createObjectURL(new Blob([vtt], { type: 'text/vtt' }));
      const t = document.createElement('track');
      t.kind = 'subtitles'; t.label = 'Subtitles'; t.srclang = 'en';
      t.src = localTrackURL;
      localVideo.appendChild(t);
      localTrackEl = t;
      localSubApplied = 0; // fresh cues sit at their original times (issue #30)
      // Hidden mode (not 'disabled'): active cues are computed and cuechange
      // fires, but the native layer never renders - no z-order collision, no
      // parse-timing race with mode='showing' (the old 60ms gamble).
      t.track.mode = 'hidden';
      t.track.addEventListener('cuechange', () => {
        if (localTrackEl === t && !$('local-subs').hidden) renderLocalSubs();
      });
      // Apply the persisted sync offset once the cues finish parsing (issue #30).
      t.addEventListener('load', () => { if (localTrackEl === t) syncTrackOffset(); });
      cb(true);
    })
    .catch(() => cb(false));
}
function showLocalSubs() {
  const subs = $('local-subs');
  subs.hidden = false;
  applyLocalSubStyle(); // paint the chosen colour/style before the first cues (issue #30)
  renderLocalSubs();
  if (!isControlsHidden()) liftLocalSubs();
}
function hideLocalSubs() {
  const subs = $('local-subs');
  subs.hidden = true;
  subs.textContent = '';
  subs.style.bottom = '';
}
// Paint the currently active cues (HTML-escaped - sidecar files are
// untrusted) into the #local-subs overlay.
function renderLocalSubs() {
  const subs = $('local-subs');
  const tr = localTrackEl && localTrackEl.track;
  if (!tr || !tr.activeCues || !tr.activeCues.length) { subs.textContent = ''; return; }
  const lines = [];
  for (let i = 0; i < tr.activeCues.length; i++) {
    const cue = tr.activeCues[i];
    if (cue && typeof cue.text === 'string') {
      for (const line of cue.text.split('\n')) lines.push(escSubs(line));
    }
  }
  subs.innerHTML = lines.map((l) => '<span class="local-subs-cue">' + l + '</span>').join('<br>');
}
function escSubs(s) {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}
// Lift the subtitle overlay clear of the transport chrome: park the cue's
// bottom edge 12px above the control bar's top edge (measured in viewport
// coords - the bar is not flush with the frame's bottom, it has padding).
// scheduleControlsHide() clears the inline offset to drop the cues back to
// the default bottom when the chrome auto-hides.
function liftLocalSubs() {
  const subs = $('local-subs');
  if (subs.hidden) return;
  const vp = $('view-player').getBoundingClientRect();
  const c = $('view-player').querySelector('.player-controls');
  const top = c ? c.getBoundingClientRect().top : vp.bottom;
  subs.style.bottom = Math.round(vp.bottom - top) + 12 + 'px';
}
function removeLocalTrack() {
  if (localTrackEl) { localTrackEl.remove(); localTrackEl = null; }
  if (localTrackURL) { URL.revokeObjectURL(localTrackURL); localTrackURL = ''; }
  hideLocalSubs();
}

// --- fullscreen + orientation ------------------------------------------------
function fsElement() { return document.fullscreenElement || document.webkitFullscreenElement || null; }
function isFsActive() { return !!fsElement() || $('view-player').classList.contains('fs-fallback'); }
function toggleFullscreen() {
  if (isFsActive()) { exitFullscreen(); return; }
  const el = $('view-player');
  if (el.requestFullscreen) {
    el.requestFullscreen().then(lockLandscape).catch(() => enterFsFallback());
  } else if (el.webkitRequestFullscreen) {
    el.webkitRequestFullscreen();
  } else if (localVideo.webkitEnterFullscreen) {
    // iOS Safari: only the <video> itself can go fullscreen.
    try { localVideo.webkitEnterFullscreen(); } catch (e) { enterFsFallback(); }
  } else {
    enterFsFallback();
  }
}
function enterFsFallback() { $('view-player').classList.add('fs-fallback'); syncFsIcon(true); lockLandscape(); }
function exitFullscreen() {
  const el = $('view-player');
  if (el.classList.contains('fs-fallback')) { el.classList.remove('fs-fallback'); syncFsIcon(false); unlockOrientation(); return; }
  if (document.exitFullscreen) document.exitFullscreen().catch(() => {});
  else if (document.webkitExitFullscreen) document.webkitExitFullscreen();
}
function syncFsIcon(active) {
  setGlyphHidden($('fs-ico-enter'), active);   // SVG glyphs: toggleAttribute, not .hidden (#118)
  setGlyphHidden($('fs-ico-exit'), !active);
  $('view-player').classList.toggle('fs', active);
}
function onFullscreenChange() {
  const active = !!fsElement();
  syncFsIcon(active || $('view-player').classList.contains('fs-fallback'));
  if (active) lockLandscape(); else unlockOrientation();
}
function lockLandscape() {
  // Only valid in fullscreen; unsupported/typed-as-desktop browsers throw.
  try {
    if (screen.orientation && screen.orientation.lock) screen.orientation.lock('landscape').catch(() => {});
  } catch (e) { /* ignore - layout still adapts via CSS */ }
}
function unlockOrientation() { try { if (screen.orientation && screen.orientation.unlock) screen.orientation.unlock(); } catch (e) { /* ignore */ } }

// --- screen wake lock --------------------------------------------------------
function requestWake() {
  if (!('wakeLock' in navigator) || wakeLock) return;
  navigator.wakeLock.request('screen').then((w) => {
    wakeLock = w;
    wakeLock.addEventListener('release', () => { wakeLock = null; });
  }).catch(() => { /* not granted (e.g. tab hidden) - non-fatal */ });
}
function releaseWake() { if (wakeLock) { try { wakeLock.release(); } catch (e) { /* ignore */ } wakeLock = null; } }

// --- auto-hiding overlay controls -------------------------------------------
function showControls() {
  $('view-player').classList.remove('controls-hidden');
  if (controlsHideTimer) { clearTimeout(controlsHideTimer); controlsHideTimer = null; }
  if (localMode && isPlaying) scheduleControlsHide();
  // While the chrome is up, lift the CC overlay clear of the control bar.
  if (localMode) liftLocalSubs();
}
function scheduleControlsHide() {
  if (controlsHideTimer) clearTimeout(controlsHideTimer);
  controlsHideTimer = setTimeout(() => {
    if (localMode && isPlaying && !dragging && !volDragging && !pendingLocalNext) {
      $('view-player').classList.add('controls-hidden');
      dropLocalSubs();
    }
  }, 5500); // longer than the old 3s; any interaction resets it (onPlayerInteract)
}
// Any pointer move / tap / keypress while the local player is up keeps the
// transport bar alive (and reveals it) so it lingers while the user interacts.
// Throttled so a stream of pointermove events doesn't thrash showControls().
let lastInteractAt = 0;
function onPlayerInteract(e) {
  if (!localMode || $('view-player').hidden) return;
  // On touch, tap-to-toggle owns show/hide - only mouse moves and keypresses
  // bump here, so a stray touch-move can't fight a tap that just hid the bar.
  if (e && e.type === 'pointermove' && e.pointerType && e.pointerType !== 'mouse') return;
  const now = Date.now();
  if (now - lastInteractAt < 200) return;
  lastInteractAt = now;
  showControls(); // reveals if hidden + clears/reschedules the hide timer
}
function isControlsHidden() { return $('view-player').classList.contains('controls-hidden'); }
function dropLocalSubs() {
  // Chrome is gone (auto-hide or tap-to-hide): let the CSS default bottom
  // apply so cues sit closer to the frame while viewing.
  $('local-subs').style.bottom = '';
}

// --- leave / restore / stop (local) -----------------------------------------
function saveResumeNow() {
  if (!localMode || !playerCtx) return;
  const t = localVideo.currentTime || 0;
  const d = localVideo.duration || 0;
  if (!(t > 0)) return;
  lastSaveAt = Date.now();
  localStorage.setItem(LS_RESUME + playerCtx.path, String(t));
  jget('/set-progress?mediaId=' + encodeURIComponent(playerCtx.path) +
    '&seconds=' + Math.floor(t) + '&duration=' + Math.floor(d)).catch(() => {});
  noteProgress(playerCtx.path, t, d); // keep Continue-watching + tile progress live
}

// Minimize: keep the video playing (hidden) and show the now-playing bar.
function minimizeLocal() {
  saveResumeNow();
  if (isFsActive()) exitFullscreen();
  const ret = playerReturn;
  if (ret && ret.view === 'series' && ret.groupKey) {
    const g = showGroups.find((x) => x.series === ret.groupKey);
    if (g) { showSeries(g); syncRoute(); updateLocalMini(); return; }
  }
  showView('library');
  syncRoute(); // address bar drops the #/player entry (issue #106)
  updateLocalMini();
}
function restoreLocalPlayer() {
  $('view-player').classList.add('localplay');
  showView('player');
  pushRoute(); // address bar → #/player/<path> (issue #106)
  showControls();
}
// stopLocalPlayback releases the local <video> (decoder + network via load(),
// plus any hls.js via destroyHls) and clears localMode. Normally it then leaves
// the player screen for the library/series and resumes cast polling. Called with
// handoff=true (issue #109: moving "This device" → a TV) it stops right after
// the teardown, leaving playerCtx + the player screen in place so the caller
// (pickDevice) can transition straight into the cast player with no library
// bounce and no restart from 0.
function stopLocalPlayback(handoff) {
  saveResumeNow();
  cancelLocalNext();
  clearLoadWatchdog();
  clearAudioWatchdog();
  if (isFsActive()) exitFullscreen();
  localVideo.pause();
  destroyHls();               // detach hls.js before releasing the element (refs #104)
  localVideo.removeAttribute('src');
  removeLocalTrack();
  localSubTrack = 'off';      // clear the subtitle selection (issue #113)
  localAudioTrack = null;     // clear the audio selection (issue #2)
  localVideo.load();          // release the decoder/network
  localVideo.hidden = true;
  releaseWake();
  const vp = $('view-player');
  vp.classList.remove('localplay', 'fs', 'fs-fallback', 'controls-hidden');
  $('local-tap').hidden = true;
  $('fs-btn').hidden = true;
  $('local-unplayable').hidden = true;
  hideUpNext();
  localMode = false;
  if (handoff) return;        // issue #109: caller owns the transition to the TV
  const ret = playerReturn;
  playerCtx = null;
  lastStatus = null;
  updateNowPlaying(null);     // hide the mini bar
  armStatusPoll(POLL_GLOBAL); // resume cast polling
  if (ret && ret.view === 'series' && ret.groupKey) {
    const g = showGroups.find((x) => x.series === ret.groupKey);
    if (g) { showSeries(g); syncRoute(); refreshProgress(); pollStatus(); return; }
  }
  showView('library');
  syncRoute(); // address bar drops the #/player entry (issue #106)
  refreshProgress();
  pollStatus();
}

// Graceful degradation: the honest overlay for (a) the /client-caps verdict
// that a transcode is needed but not deliverable locally, and (b) a <video>
// decode/load error (the preflight's or the browser's own). plan may be a
// client-caps response, an Event (the video error handler), or null.
function showUnplayable(plan) {
  if (!localMode) return;
  clearLoadWatchdog();
  releaseWake();
  if (plan && typeof plan === 'object' && !plan.type && plan.transcodeNeeded) {
    if (plan.transcodeAvailable === false) {
      $('local-unplayable-msg').textContent = 'This server can’t transcode this video.';
    } else {
      $('local-unplayable-msg').textContent = 'This video can’t be played in this browser.';
    }
    $('local-unplayable-sub').textContent = plan.message ||
      'Its format isn’t supported for local playback. Cast it to a TV instead.';
  } else {
    $('local-unplayable-msg').textContent = 'This video can’t be played in this browser.';
    $('local-unplayable-sub').textContent = 'Its format isn’t supported for local playback. Cast it to a TV instead.';
  }
  $('local-unplayable').hidden = false;
  showControls();
}

// Local now-playing bar (driven from the <video>, not /status).
function updateLocalMini() {
  const inPlayer = !$('view-player').hidden;
  const show = localMode && playerCtx && !inPlayer;
  $('cast-btn').classList.toggle('active', localMode && !!playerCtx);
  document.body.classList.toggle('has-mini', !!show);
  const mp = $('miniplayer');
  if (!show) { mp.hidden = true; return; }
  mp.hidden = false;
  const path = playerCtx.path;
  const info = findEpisode(path);
  const doc = docForPath(path);
  const seriesTitle = (info ? info.g.series : (doc ? movieDisplayName(doc) : playerCtx.title)) || playerCtx.title;
  $('mini-title').textContent = seriesTitle;
  const ep = seasonEpText(path);
  $('mini-sub').textContent = ep || (isPlaying ? 'Playing on this device' : 'Paused');
  const art = artSrc(doc);
  const wrap = $('mini-art-wrap'), mimg = $('mini-art'), mletter = $('mini-art-letter');
  if (art) { mimg.src = art; mimg.hidden = false; mletter.hidden = true; wrap.style.background = ''; }
  else { mimg.hidden = true; mletter.textContent = firstLetter(seriesTitle); mletter.hidden = false; wrap.style.background = calculateColor(seriesTitle); }
  wrap.hidden = false;
  const dur = localVideo.duration || 0, cur = localVideo.currentTime || 0;
  $('mini-fill').style.width = (dur > 0 ? Math.min(100, (cur / dur) * 100) : 0) + '%';
  setMiniPlayIcon(isPlaying);
}

// Media Session (lock screen) for local playback: metadata + position from the
// <video>, so OS controls track a local session too.
function updateMediaSessionLocal() {
  updateMediaSession({
    mediaId: playerCtx.path,
    mediaTitle: playerCtx.title,
    isPlaying: isPlaying,
    currentTime: localVideo.currentTime || 0,
    duration: localVideo.duration || 0,
  });
}

function armStatusPoll(ms) {
  stopStatusPoll();
  statusTimer = setInterval(pollStatus, ms);
}
function stopStatusPoll() { if (statusTimer) { clearInterval(statusTimer); statusTimer = null; } }

// Single global poller. Runs at POLL_GLOBAL in the background (library/series)
// and POLL_PLAYER while the control screen is open, so playback state is live
// everywhere - the mini-player, header, and player all read one /status.
async function pollStatus() {
  if (localMode) return;    // local playback is <video>-driven, not /status
  if (statusBusy) return;
  statusBusy = true;
  let j = null;
  try { j = await jgetT('/status', STATUS_TIMEOUT); }
  catch (e) {
    statusBusy = false;
    if (++statusFails >= 2) showConnLost(true); // repeated timeout/failure → surface it
    pauseMsAnchor(); // server gone/slow → cast is gone too
    return;
  }
  statusBusy = false;
  if (statusFails) { statusFails = 0; showConnLost(false); } // a good poll clears the banner
  if (!j || !j.success) { lastStatus = null; updateNowPlaying(null); pauseMsAnchor(); updateDiagnosticBanner(null); return; }
  lastStatus = j;
  lastContactAt = Date.now(); // host reachable right now (freshness for connectionStale)
  isPlaying = !!j.isPlaying;
  if (isPlaying) lastActive = Date.now(); // a cast actively playing counts as "using it" (no idle re-ask while a video runs)
  // Fully join a cast started elsewhere: adopt the active receiver so
  // castSessionActive() is true (loading a new title plays straight to the live
  // TV) and the UI can show "Playing on <device>". Harmless when we started it
  // (the names already match); castSessionActive still also requires sessionId.
  if (!localMode && j.castDevice && currentDevice !== j.castDevice) currentDevice = j.castDevice;
  // macOS first-run ~/Downloads TCC denial (issue #7): show a grant nudge
  // in the library view instead of silently not watching Downloads. The
  // server clears downloadsTccDenied once a later boot (after the user
  // grants access) succeeds.
  $('lib-downloads-nudge').hidden = !j.downloadsTccDenied;
  syncMsAnchor(j); // anchor plays only while a live session is playing (issue #14)
  updateNowPlaying(j);
  updateDiagnosticBanner(j);
  if (playerCtx) applyPlayerStatus(j);
  // Library changed server-side: pull the delta in place (incremental, or
  // full when the server answers resync - fresh pair / needsRefresh). The
  // SSE stream usually beats this; the poll is the degraded fallback.
  if (j.hasChanges) syncLibraryDelta();
  if (!$('view-playlists').hidden) syncPlaylistsFromStatus(j);
}

// Update the full control screen from /status (only while in the player).
function applyPlayerStatus(j) {
  if (!j.sessionId) return;
  let dur = j.duration || 0;
  const cur = j.currentTime || 0;
  // Cast fallback: the receiver reports duration 0 for a live HLS transcode.
  // The server now backfills the known length into /status, but if it ever
  // arrives as 0, use the media's known duration (library doc or saved
  // progress) so the final-time + scrub bar still work while casting.
  if (dur <= 0 && !localMode && playerCtx && playerCtx.path) {
    const doc = docForPath(playerCtx.path);
    const known = (doc && doc.duration) || ((progressFor(playerCtx.path) || {}).duration) || 0;
    if (known > 0) dur = known;
  }
  dlog('status: sess', j.sessionId, 'media', j.mediaId, 'pos', cur.toFixed(1) + '/' + dur.toFixed(1), 'playing', !!j.isPlaying);

  // Authoritative current path/title (no title-stem guessing).
  const pathChanged = j.mediaId && j.mediaId !== playerCtx.path;
  if (pathChanged) {
    playerCtx.path = j.mediaId;
    updatePlayerArt(j.mediaId);
  }
  if (j.mediaTitle) playerCtx.title = j.mediaTitle;
  // Learn the device if we joined a cast started elsewhere (playerCtx opened
  // before currentDevice was adopted), so the line reads "Playing on <device>".
  if (!playerCtx.device && currentDevice) { playerCtx.device = currentDevice; updateCastTargetUI(); }
  // Refresh the title / Season-Episode / device lines (also when the server
  // auto-advances to the next episode and mediaId changes).
  setNowText(playerCtx.path, playerCtx.title, playerCtx.device, !!j.isPlaying);

  if (!dragging) {
    // While a seek is in flight, hold the bar at the TARGET (pendingSeek), not
    // the stale polled position: the transcode restarts and reports the old (or
    // 0) position for a moment, and showing that yanks the scrubber back off the
    // spot the user just seeked to. pendingSeek clears once the position catches
    // up (below), and the bar resumes tracking live truth.
    const shown = (pendingSeek != null) ? pendingSeek : cur;
    const pct = dur > 0 ? Math.min(100, (shown / dur) * 100) : 0;
    $('seek-fill').style.width = pct + '%';
    $('seek-thumb').style.left = pct + '%';
    $('pos-label').textContent = fmt(shown);
  }
  $('dur-label').textContent = fmt(dur);

  setPlayIcon(!!j.isPlaying);

  if (j.subtitles != null) $('cc').classList.toggle('on', !!j.subtitles);
  setAspectFromStatus(j.videoScale); // reflect the cast aspect / zoom preset
  // Cast volume + boost are shared/server-authoritative: reflect them as ONE
  // combined slider value (0-100 base, or the boost gain x100 when boosted).
  // Held back while dragging or while a local boost change is still settling.
  if (j.volume != null && !volDragging && !castBoostPending) {
    const base = Math.round(j.volume * 100); // volume 0 is reported and reflected
    const boost = j.audioBoost || 1;
    castBoost = boost;
    if (boost > 1 && !boostArmed) { boostArmed = true; $('volume').max = MAXVOL; } // reflect an already-boosted shared cast
    const v = boost > 1 ? Math.round(boost * 100) : base;
    $('volume').value = v;
    setVolStyle(v);
    updateVolLabel(v);
  }

  paintTranscodeBadge(j);

  if (dur > 0) {
    lastPos = cur;
    lastDur = dur;
    // Re-anchor the between-poll smoothing (issue #106) to the server's
    // authoritative position: tickCastSeek advances the bar from this anchor so
    // it moves each second instead of only when a 2s poll lands.
    castAnchorPos = cur;
    castAnchorAt = Date.now();
    castAnchorPlaying = !!j.isPlaying;
    // Consume a pending skip target once the polled position ARRIVES at it, in
    // EITHER direction. A seek restarts the transcode at the target and reloads
    // the receiver (~10s), so the position stays at the OLD value until the
    // reload lands, then jumps to ~target. A forward-only `>= target` test
    // cleared a BACKWARD seek instantly (the old, higher position already
    // satisfies it), snapping the bar back off the target so the seek looked
    // like it did nothing. Use a small arrival window instead, plus a timeout
    // fallback so the hold can never stick if a poll skips the exact landing.
    if (pendingSeek != null &&
        (Math.abs(lastPos - pendingSeek) <= 2 || Date.now() - pendingSeekAt > 12000)) {
      pendingSeek = null;
    }
    saveResume(playerCtx.path, cur, dur);
  }

  renderUpNext(j);
  renderQuality(j);
  updateMediaSession(j);
}

// setGlyphHidden shows/hides an inline <svg> glyph reliably. The `hidden` IDL
// property is defined on HTMLElement, NOT SVGElement - so `svg.hidden = true`
// only sets a dead expando and never toggles the real attribute, the
// [hidden]{display:none} rule never applies, and paired play/pause (etc.)
// glyphs never swap (issue #118). toggleAttribute reflects to the attribute, so
// the CSS applies. Use this for every SVG glyph pair.
function setGlyphHidden(el, hidden) { if (el) el.toggleAttribute('hidden', !!hidden); }

function setPlayIcon(playing) {
  setGlyphHidden($('ico-play'), playing);
  setGlyphHidden($('ico-pause'), !playing);
  $('playpause').classList.toggle('paused', !playing);
}

// tickCastSeek advances the cast seek bar between /status polls (issue #106) so
// the position looks live (moving each second) instead of jumping only when a
// 2s poll lands. Cosmetic and self-guarding: it does nothing for local playback
// (the <video> drives its own bar), while not casting/playing, while the player
// screen is hidden, while the user drags, or while a seek is in flight - and it
// never advances past the duration. Each poll re-anchors it to server truth.
function tickCastSeek() {
  if (localMode || dragging || pendingSeek != null) return;
  if (!castAnchorPlaying || lastDur <= 0) return;
  if ($('view-player').hidden) return;
  const est = Math.min(lastDur, castAnchorPos + (Date.now() - castAnchorAt) / 1000);
  if (!(est >= 0)) return;
  const pct = Math.min(100, (est / lastDur) * 100);
  $('seek-fill').style.width = pct + '%';
  $('seek-thumb').style.left = pct + '%';
  $('pos-label').textContent = fmt(est);
}
setInterval(tickCastSeek, 1000);

// showCastConnecting paints a contextual cast splash: a blurred backdrop of the
// media being cast, the animated cast glyph and the title, instead of the plain
// boot brand + spinner. Additive: with no media/art it still shows the glyph
// over the branded gradient. `path` may be null (connect with nothing queued).
function showCastConnecting(path, name) {
  const conn = $('connecting');
  $('connecting-label').textContent = 'Connecting to ' + name + '…';
  $('connecting-cancel').hidden = false; // let the user bail out of a slow connect
  const doc = path ? docForPath(path) : null;
  $('connecting-cast-title').textContent = doc
    ? (doc.type === 'show' ? (doc.series || doc.title || stem(doc.path)) : movieDisplayName(doc))
    : '';
  const bg = $('connecting-cast-bg');
  const inline = doc && (doc.backdropBase64 ? b64Art(doc.backdropBase64)
    : (doc.screenshotBase64 ? b64Art(doc.screenshotBase64) : ''));
  bg.style.backgroundImage = inline ? 'url("' + inline + '")' : '';
  if (path) upgradeCastConnectingArt(path); // pull a wide backdrop if the server has one
  conn.classList.add('cast-mode');
  conn.hidden = false;
}
// upgradeCastConnectingArt swaps in the media's wide backdrop (fallback poster)
// behind the connecting splash once it arrives, if we are still connecting.
async function upgradeCastConnectingArt(path) {
  try {
    let r = await jget('/art?path=' + encodeURIComponent(path) + '&role=backdrop');
    let art = (r && r.success && r.art) ? r.art : '';
    if (!art) { r = await jget('/art?path=' + encodeURIComponent(path)); art = (r && r.success && r.art) ? r.art : ''; }
    const conn = $('connecting');
    if (art && !conn.hidden && conn.classList.contains('cast-mode')) {
      $('connecting-cast-bg').style.backgroundImage = 'url("' + b64Art(art) + '")';
    }
  } catch (e) { /* keep whatever inline art we had */ }
}

// paintTranscodeBadge surfaces the server's transcode state (refs #47,
// /status.transcode): "Transcoding - H.265→H.264 (libx264)" while the
// pipeline re-encodes, "Remuxing…" when only the container is re-wrapped,
// nothing for direct play. Warn styling when a transcode is needed but no
// encoder is available on the server.
function paintTranscodeBadge(j) {
  const b = $('transcode-badge');
  const t = j && j.transcode;
  if (t && t.message && !t.direct) {
    b.hidden = false;
    b.textContent = t.message;
    b.classList.toggle('warn', !t.transcodeAvailable);
  } else {
    b.hidden = true;
  }
}

// --- next-episode panel (server-authoritative) --------------------------------
// Rendered purely from /status.nextEpisode + nextEpisodeIn. The server owns the
// countdown and the actual advance; the client only reflects it, and confirms
// or vetoes via /play-next and /cancel-next-episode. A local 1s ticker just
// smooths the displayed number between polls - it NEVER loads anything.

let upnextTicker = null;
let upnextDisplay = 0;

function paintUpNextCount() {
  $('upnext-count').textContent = upnextDisplay > 0 ? 'Playing in ' + upnextDisplay + 's' : 'Playing…';
}
function syncUpNextCountdown(secs) {
  upnextDisplay = secs;
  paintUpNextCount();
  if (!upnextTicker) {
    upnextTicker = setInterval(() => {
      if (upnextDisplay > 0) upnextDisplay--;
      paintUpNextCount();
    }, 1000);
  }
}
function stopUpNextTicker() { if (upnextTicker) { clearInterval(upnextTicker); upnextTicker = null; } }
function hideUpNext() { stopUpNextTicker(); $('upnext').hidden = true; }

function renderUpNext(j) {
  const ne = j.nextEpisode;
  if (!ne) { hideUpNext(); return; }
  const secs = j.nextEpisodeIn || 0;
  $('upnext').hidden = false;
  // Issue #35: never surface the filename stem; fall back to the library
  // doc's series name (or a generic label) for titleless episodes.
  const neDoc = docForPath(ne.path);
  $('upnext-title').textContent = ne.title || (neDoc && neDoc.series) || 'Next episode';
  const artWrap = $('upnext-art-wrap');
  if (ne.art) { $('upnext-art').src = b64Art(ne.art); artWrap.hidden = false; }
  else { artWrap.hidden = true; }
  if (secs > 0) {
    syncUpNextCountdown(secs);
    $('upnext-cancel').hidden = false;
  } else {
    // Cancelled/idle countdown but a next episode is still available → static
    // "Play next" affordance (contract: nextEpisodeIn == 0, nextEpisode set).
    stopUpNextTicker();
    $('upnext-count').textContent = 'Ready to play';
    $('upnext-cancel').hidden = true;
  }
}

$('upnext-play').addEventListener('click', () => {
  if (localMode) { loadLocalNext(); return; }
  stopUpNextTicker();
  $('upnext-count').textContent = 'Loading…';
  doTransport('/play-next');
  setTimeout(pollStatus, 400);
});
$('upnext-cancel').addEventListener('click', () => {
  if (localMode) { cancelLocalNext(); showControls(); return; }
  stopUpNextTicker();
  doTransport('/cancel-next-episode');
  setTimeout(pollStatus, 400);
});

// --- mini-player (now-playing bar) --------------------------------------------

function setMiniPlayIcon(playing) {
  setGlyphHidden($('mini-ico-play'), playing);
  setGlyphHidden($('mini-ico-pause'), !playing);
}

// Reflect /status on the persistent now-playing bar + header cast tint. Shown
// on library/series whenever a session has media loaded and we're not already
// in the full control screen.
function updateNowPlaying(j) {
  if (localMode) { updateLocalMini(); return; } // local bar is <video>-driven
  const active = !!(j && j.sessionId && j.mediaTitle);
  $('cast-btn').classList.toggle('active', active);
  const show = active && !playerCtx;
  document.body.classList.toggle('has-mini', show);
  const mp = $('miniplayer');
  if (!show) { mp.hidden = true; return; }
  mp.hidden = false;

  const info = findEpisode(j.mediaId);
  const doc = docForPath(j.mediaId);
  const seriesTitle = (info ? info.g.series : (doc ? movieDisplayName(doc) : j.mediaTitle)) || j.mediaTitle;
  $('mini-title').textContent = seriesTitle;
  const ep = seasonEpText(j.mediaId);
  $('mini-sub').textContent = ep
    || (currentDevice ? (j.isPlaying ? 'Playing on ' + currentDevice : 'Paused on ' + currentDevice)
                      : (j.isPlaying ? 'Playing' : 'Paused'));

  // Mini tile: hybrid art / color-letter square.
  const art = artSrc(doc);
  const wrap = $('mini-art-wrap'), mimg = $('mini-art'), mletter = $('mini-art-letter');
  if (art) {
    mimg.src = art; mimg.hidden = false; mletter.hidden = true; wrap.style.background = '';
  } else {
    mimg.hidden = true;
    mletter.textContent = firstLetter(seriesTitle);
    mletter.hidden = false;
    wrap.style.background = calculateColor(seriesTitle);
  }
  wrap.hidden = false;

  const dur = j.duration || 0, cur = j.currentTime || 0;
  $('mini-fill').style.width = (dur > 0 ? Math.min(100, (cur / dur) * 100) : 0) + '%';
  setMiniPlayIcon(!!j.isPlaying);
}

$('mini-tap').addEventListener('click', () => (localMode ? restoreLocalPlayer() : restorePlayer()));
$('mini-pp').addEventListener('click', (e) => {
  e.stopPropagation();
  if (localMode) { if (localVideo.paused) localVideo.play(); else localVideo.pause(); return; }
  doTransport(isPlaying ? '/pause' : '/play');
  setTimeout(pollStatus, 300);
});
// Stop from the now-playing bar (issue #117): local = tear down local playback
// and dismiss the bar; cast = end the cast session. Either way the bar hides.
$('mini-stop').addEventListener('click', (e) => {
  e.stopPropagation();
  if (localMode) stopLocalPlayback();
  else disconnectCast();
});

// --- cast-reachability diagnostic banner --------------------------------------
// /status carries castDiagnostic + castDiagnosticUrl when the TV accepted a
// cast LOAD but never fetched the media - almost always an inbound firewall /
// macOS Local Network block (see internal/session/reachability.go). Surface it
// as a dismissible banner so a silent BUFFERING hang gets an explanation. The
// watchdog clears the fields on a healthy load/disarm, so a later poll with
// the field absent auto-hides the banner; the "dismissed" memory only holds
// for the current diagnostic instance (so it cannot re-pop every 2s while one
// stuck load persists, but a NEW blocked load shows again).

let diagDismissed = ''; // message of the diagnostic instance the user dismissed

function updateDiagnosticBanner(j) {
  const msg = (j && j.castDiagnostic) || '';
  const banner = $('diag-banner');
  if (!msg) {
    banner.hidden = true;    // healthy again: clear + forget the dismissal
    diagDismissed = '';
    return;
  }
  if (msg === diagDismissed) { banner.hidden = true; return; } // user dismissed this instance
  $('diag-banner-msg').textContent = msg;
  const link = $('diag-banner-link');
  if (j.castDiagnosticUrl) { link.href = j.castDiagnosticUrl; link.hidden = false; }
  else { link.hidden = true; }
  banner.hidden = false;
}

$('diag-banner-dismiss').addEventListener('click', () => {
  diagDismissed = $('diag-banner-msg').textContent;
  $('diag-banner').hidden = true;
});

// --- Media Session API (lock-screen / notification controls) ------------------
// Wire every control the WEB platform allows so the OS lock screen / media
// notification can drive playback: play, pause, next/previous EPISODE, ±30s
// skip, seekto, stop - plus metadata (title / show / season / artwork) and a
// live position state so the lock-screen scrubber tracks.
//
// NOTE: the Media Session spec defines NO volume action - there is no way to
// put a VOLUME SLIDER on the web lock screen. Volume from the lock screen is a
// NATIVE-app feature (Android's RemoteMediaClient / VolumeProvider). We cannot
// polyfill it here, so it is intentionally omitted; the in-app volume slider
// (and hardware keys, which the OS routes to the receiver) remain available.

const artworkCache = new Map();
function artworkFor(name) {
  // Render a 512×512 color+letter artwork (matching the in-app tile) so the
  // lock screen shows something even when the doc has no screenshot.
  if (artworkCache.has(name)) return artworkCache.get(name);
  let url = '';
  try {
    const c = document.createElement('canvas');
    c.width = c.height = 512;
    const ctx = c.getContext('2d');
    ctx.fillStyle = calculateColor(name);
    ctx.fillRect(0, 0, 512, 512);
    ctx.fillStyle = '#fff';
    ctx.font = '700 260px Roboto, system-ui, sans-serif';
    ctx.textAlign = 'center';
    ctx.textBaseline = 'middle';
    ctx.fillText(firstLetter(name), 256, 286);
    url = c.toDataURL('image/png');
  } catch (e) { url = ''; }
  artworkCache.set(name, url);
  return url;
}

// Next / previous episode paths for the lock-screen track buttons.
function nextEpisodePath() {
  if (lastStatus && lastStatus.nextEpisode && lastStatus.nextEpisode.path) return lastStatus.nextEpisode.path;
  const cur = (playerCtx && playerCtx.path) || (lastStatus && lastStatus.mediaId) || '';
  const f = findEpisode(cur);
  if (f && f.idx + 1 < f.g.episodes.length) return f.g.episodes[f.idx + 1].path;
  return '';
}
function prevEpisodePath() {
  const cur = (playerCtx && playerCtx.path) || (lastStatus && lastStatus.mediaId) || '';
  const f = findEpisode(cur);
  if (f && f.idx > 0) return f.g.episodes[f.idx - 1].path;
  return '';
}

function setupMediaSession() {
  if (!('mediaSession' in navigator)) return;
  const ms = navigator.mediaSession;
  const set = (a, fn) => { try { ms.setActionHandler(a, fn); } catch (e) { /* unsupported action */ } };
  set('play', () => { if (localMode) { localVideo.play(); return; } doTransport('/play'); setTimeout(pollStatus, 300); });
  set('pause', () => { if (localMode) { localVideo.pause(); return; } doTransport('/pause'); setTimeout(pollStatus, 300); });
  set('stop', () => (localMode ? stopLocalPlayback() : stopPlayback()));
  // Next episode: use the server's next-episode contract (/play-next) when one
  // is armed; otherwise jump to the next episode in series order (a manual
  // skip, not client auto-sequencing). Local mode drives the <video> directly.
  set('nexttrack', () => {
    if (localMode) { const n = nextLocalEpisode(playerCtx.path); if (n) loadLocalMedia(n.path, n.title, 0); return; }
    if (lastStatus && lastStatus.nextEpisode) { doTransport('/play-next'); setTimeout(pollStatus, 400); return; }
    const p = nextEpisodePath();
    if (p) { doTransport('/load-media?' + loadMediaParams(p, 0)); setTimeout(pollStatus, 500); }
  });
  set('previoustrack', () => {
    if (localMode) {
      const f = findEpisode(playerCtx.path);
      if (f && f.idx > 0) { const e = f.g.episodes[f.idx - 1]; loadLocalMedia(e.path, f.g.series + ' · ' + epLabel(e, f.idx - 1), 0); }
      else localVideo.currentTime = 0;
      return;
    }
    const p = prevEpisodePath();
    if (p) { doTransport('/load-media?' + loadMediaParams(p, 0)); setTimeout(pollStatus, 500); }
    else seekTo(0); // no previous → restart current
  });
  set('seekbackward', (d) => {
    const off = (d && d.seekOffset) || 30;
    if (localMode) { localVideo.currentTime = Math.max(0, (localVideo.currentTime || 0) - off); return; }
    const base = pendingSeek != null ? pendingSeek : lastPos;
    seekTo(Math.max(0, Math.floor(base - off)));
  });
  set('seekforward', (d) => {
    const off = (d && d.seekOffset) || 30;
    if (localMode) { const dur = localVideo.duration || 0; const t = (localVideo.currentTime || 0) + off; localVideo.currentTime = dur > 0 ? Math.min(dur - 0.3, t) : t; return; }
    const base = pendingSeek != null ? pendingSeek : lastPos;
    seekTo(lastDur > 0 ? Math.min(lastDur, base + off) : base + off);
  });
  set('seekto', (d) => { if (d && d.seekTime != null) { if (localMode) { localVideo.currentTime = d.seekTime; return; } seekTo(d.seekTime); } });
  // (No 'setvolume'/volume action exists in the spec - see the note above.)
}

function updateMediaSession(j) {
  if (!('mediaSession' in navigator)) return;
  try {
    const path = j.mediaId || (playerCtx && playerCtx.path) || '';
    const info = findEpisode(path);
    const doc = docForPath(path);
    // title = episode/movie name; artist = series (or device); album = Season N.
    let title = j.mediaTitle || '';
    let artist = currentDevice ? 'Upcast · ' + currentDevice : 'Upcast';
    let album = '';
    const colorName = mediaColorName(path);
    if (info) {
      // Issue #35: never surface the filename stem as a title; a titleless
      // episode shows its clean "S02E01" label instead.
      title = info.e.title || epLabel(info.e, info.g.episodes.indexOf(info.e));
      artist = info.g.series;
      const s = num(info.e.season, 0);
      album = s ? 'Season ' + s : '';
    } else if (doc) {
      title = movieDisplayName(doc);
    }
    const art = artSrc(doc) || artworkFor(colorName);
    const type = art.indexOf('image/png') > -1 ? 'image/png' : 'image/jpeg';
    if (typeof MediaMetadata === 'function') {
      navigator.mediaSession.metadata = new MediaMetadata({
        title, artist, album,
        artwork: art ? [
          { src: art, sizes: '256x256', type },
          { src: art, sizes: '512x512', type },
        ] : [],
      });
    }
    navigator.mediaSession.playbackState = j.isPlaying ? 'playing' : 'paused';
    const dur = j.duration || 0;
    if (dur > 0 && 'setPositionState' in navigator.mediaSession) {
      navigator.mediaSession.setPositionState({
        duration: dur,
        position: Math.min(Math.max(0, j.currentTime || 0), dur),
        playbackRate: 1,
      });
    }
    syncMsAnchor(j); // mirror cast play state onto the silent anchor (issue #14)
  } catch (e) { /* metadata errors are non-fatal */ }
}

// --- Media Session: silent-audio anchor (issue #14) ------------------------------
// Android Chrome generally only SURFACES the media notification / lock-screen
// controls while an <audio>/<video> element is actually playing in the page.
// Upcast is a REMOTE controller - the phone plays nothing locally - so the
// handlers + position state above may never appear on the lock screen without
// a hook. The anchor is a looping, inaudible silent-WAV <audio id="ms-anchor">
// (see index.html) that mirrors the CAST play state: it plays only while a
// cast session is live, and pauses the moment the session stops, so the
// notification appears and clears with the cast. It never touches device
// volume (silent source, element volume ~0).
//
// VERIFICATION STATUS: this is gated conservatively (never outside an active
// session) and the state mapping is unit-tested, but the decisive check -
// does the notification actually appear on a locked Android phone - needs
// real hardware (TV2 + phone). If it still does not surface, this anchor is
// the web-platform knob to adjust. iOS Safari support is partial and this
// trick is unreliable there; full lock-screen parity is the native-app epic
// #6. Volume from the lock screen is native-only too (see the note above).

let msAnchor = null; // <audio id="ms-anchor">, grabbed at boot()

// Pure state mapping (unit-tested in Go via the embedded file): the anchor
// plays iff a cast session is live AND casting is actually playing. Every
// other snapshot (no session, paused, stopped) must pause the anchor so the
// notification clears.
function anchorTargetState(j) {
  return (j && j.sessionId && j.isPlaying) ? 'playing' : 'paused';
}

// Apply the mapped state to the DOM element. Idempotent via dataset.state -
// called from every /status poll, so it must no-op on repeat snapshots.
function syncMsAnchor(j) {
  if (!msAnchor) return;
  const want = anchorTargetState(j);
  if (msAnchor.dataset.state === want) return;
  msAnchor.dataset.state = want;
  if (want === 'playing') {
    const p = msAnchor.play();
    if (p) p.catch(() => { /* gesture/autoplay refused - handlers still work */ });
  } else {
    msAnchor.pause();
    if (msAnchor.currentTime) msAnchor.currentTime = 0;
  }
}

// Start the anchor inside the cast user gesture (pickDevice). Chrome's
// autoplay policy wants a user gesture for non-muted playback, and the
// gesture that picks a device is the same one that starts casting. Never
// engage while a local <video> is playing ("This device" local playback,
// #33/#45) - only one Media Session anchor may be active at a time.
function startMsAnchor() {
  if (!msAnchor || !('mediaSession' in navigator)) return;
  const localPlaying = Array.from(document.querySelectorAll('video'))
    .some((v) => !v.paused && !v.ended);
  if (localPlaying) return;
  const p = msAnchor.play();
  if (p) p.catch(() => { /* see syncMsAnchor */ });
}

function pauseMsAnchor() {
  if (!msAnchor) return;
  msAnchor.pause();
  if (msAnchor.currentTime) msAnchor.currentTime = 0;
}

// --- transport ----------------------------------------------------------------

async function doTransport(path, quiet) {
  dlog('transport →', path);
  try {
    const j = await jget(path);
    if (!j || !j.success) dlog('transport failed:', path, j && j.reason);
    if (j && !j.success && !quiet) toast('Command failed');
  } catch (e) {
    dlog('transport error:', path, e.message);
    if (!quiet) toast('Command failed: ' + e.message);
  }
}

// seekTo issues an absolute seek and records the target so the ±30 buttons
// accumulate off the last issued target (double-tap coalescing) until the
// polled position catches up (applyPlayerStatus clears pendingSeek).
function seekTo(seconds) {
  pendingSeek = seconds;
  pendingSeekAt = Date.now();
  doTransport('/seek?seconds=' + Math.floor(seconds));
}

$('playpause').addEventListener('click', () => {
  if (localMode) { if (localVideo.paused) localVideo.play(); else localVideo.pause(); showControls(); return; }
  doTransport(isPlaying ? '/pause' : '/play');
  setTimeout(pollStatus, 300);
});

// -30s rewind and +30s forward: seek to an absolute position, clamped to
// [0, duration] (the seeker sends absolute seconds; local drives currentTime).
// Relative to the last issued seek target while one is in flight (pendingSeek)
// so rapid taps accumulate instead of both reading the stale polled position.
$('rewind').addEventListener('click', () => {
  if (localMode) { localVideo.currentTime = Math.max(0, (localVideo.currentTime || 0) - 30); showControls(); return; }
  const base = pendingSeek != null ? pendingSeek : lastPos;
  seekTo(Math.max(0, Math.floor(base - 30)));
});
$('forward').addEventListener('click', () => {
  if (localMode) { const d = localVideo.duration || 0; const t = (localVideo.currentTime || 0) + 30; localVideo.currentTime = d > 0 ? Math.min(d - 0.3, t) : t; showControls(); return; }
  const base = pendingSeek != null ? pendingSeek : lastPos;
  seekTo(lastDur > 0 ? Math.min(lastDur, base + 30) : base + 30);
});

// Custom thick seeker: drag anywhere on the track; release seeks.
$('seek-wrap').addEventListener('pointerdown', (e) => {
  if (lastDur <= 0) return;
  dragging = true;
  $('seek-track').classList.add('dragging');
  updateSeekFromEvent(e);
  $('seek-wrap').setPointerCapture(e.pointerId);
});
$('seek-wrap').addEventListener('pointermove', (e) => {
  if (dragging) updateSeekFromEvent(e);
});
function updateSeekFromEvent(e) {
  const rect = $('seek-track').getBoundingClientRect();
  const frac = Math.min(1, Math.max(0, (e.clientX - rect.left) / rect.width));
  const pos = frac * lastDur;
  $('seek-fill').style.width = (frac * 100) + '%';
  $('seek-thumb').style.left = (frac * 100) + '%';
  $('pos-label').textContent = fmt(pos);
}
function endSeek(e) {
  if (!dragging) return;
  dragging = false;
  $('seek-track').classList.remove('dragging');
  const frac = parseFloat($('seek-fill').style.width || '0') / 100;
  if (localMode) { if (lastDur > 0) localVideo.currentTime = frac * lastDur; showControls(); return; }
  seekTo(frac * lastDur);
}
$('seek-wrap').addEventListener('pointerup', endSeek);
$('seek-wrap').addEventListener('pointercancel', endSeek);

function setVolStyle(v) {
  $('volume').style.setProperty('--vol', v + '%');
}
// The slider is 0-200: <=100 is base volume, >100 is boost (base pinned at 100%
// + a 1.0-2.0 gain). Local applies both live; cast applies base + a debounced
// boost on release (each cast boost change restarts the transcode).
$('volume').addEventListener('input', () => {
  volDragging = true;
  const v = Math.round(+$('volume').value);
  const base = Math.min(100, v), boost = v > 100 ? v / 100 : 1;
  setVolStyle(v);
  updateVolLabel(v);
  if (localMode) {
    localVideo.volume = base / 100; localMuted = base === 0; localVideo.muted = localMuted; setMuteIcon(localMuted);
    localBoost = boost;
    if (boost > 1) ensureBoostGraph((ok) => { if (ok) applyLocalBoost(); }); else applyLocalBoost();
  }
});
$('volume').addEventListener('change', () => {
  volDragging = false;
  const v = Math.round(+$('volume').value);
  const base = Math.min(100, v), boost = v > 100 ? v / 100 : 1;
  if (localMode) {
    localVideo.volume = base / 100; localMuted = base === 0; localVideo.muted = localMuted; setMuteIcon(localMuted);
    localBoost = boost;
    if (boost > 1) ensureBoostGraph((ok) => { if (ok) applyLocalBoost(); }); else applyLocalBoost();
    showControls();
    return;
  }
  doTransport('/volume?level=' + (base / 100));
  scheduleCastBoost(boost);
});
// Speaker icon = mute toggle (#112). Keyboard-accessible via the <button>.
// On touch (no hover) the vertical volume popup can't appear on hover, so the
// first tap reveals it and a subsequent tap toggles mute; desktop taps mute
// directly (the popup is already shown on hover).
let volOpenTimer = null;
function flashVolPopup() {
  const w = document.querySelector('.vol-wrap');
  if (!w) return;
  w.classList.add('vol-open');
  clearTimeout(volOpenTimer);
  volOpenTimer = setTimeout(() => w.classList.remove('vol-open'), 2800);
}
$('vol-btn').addEventListener('click', () => {
  const touch = window.matchMedia && window.matchMedia('(hover: none)').matches;
  const w = document.querySelector('.vol-wrap');
  if (touch && w && !w.classList.contains('vol-open')) { flashVolPopup(); return; }
  toggleLocalMute();
  if (touch) flashVolPopup();
});

// Volume boost gate: the "100%+" chip is the deliberate extra step that unlocks
// the boost zone (raises the slider ceiling to 200) with a one-time warning.
$('vol-boost').addEventListener('click', armBoost);

$('player-back').addEventListener('click', () => (localMode ? minimizeLocal() : minimizePlayer()));
$('stop').addEventListener('click', () => (localMode ? stopLocalPlayback() : stopPlayback()));

// --- tracks menu (audio + subtitles) -------------------------------------------
// The CC button opens the tracks bottom sheet instead of toggling directly:
// it lists every subtitle and audio track of the loaded media from
// /track-list, selecting via /select-subtitle and /select-audio. The button's
// on/off state (applyPlayerStatus) keeps reflecting /status subtitles.

function trackLabel(t) {
  return (t.title || t.language || 'Track ' + (t.index + 1)).toUpperCase();
}

function trackSubLabel(t) {
  const parts = [];
  if (t.language) parts.push(t.language.toUpperCase());
  if (t.codec) parts.push(t.codec);
  if (t.supported === false) parts.push('not switchable');
  return parts.join(' · ');
}

function tracksSection(title, rows, pick) {
  const sec = div('tracks-sec');
  sec.appendChild(div('tracks-head', title));
  const list = div('sheet-list');
  if (!rows.length) list.appendChild(div('sheet-loading', 'None'));
  for (const t of rows) {
    const row = div('track-row' + (t.selected ? ' sel' : '') +
      (t.supported === false ? ' unsupported' : ''));
    const main = div('track-main');
    main.appendChild(div('track-name', trackLabel(t)));
    main.appendChild(div('track-sub', trackSubLabel(t)));
    row.appendChild(main);
    row.appendChild(div('track-check', t.selected ? '✓' : ''));
    row.addEventListener('click', () => {
      if (t.selected) return;
      if (t.supported === false) { toast('Not switchable for this file'); return; }
      pick(t.identifier);
      (localMode ? showLocalTracks : showTracks)(); // re-render the new selection
    });
    list.appendChild(row);
  }
  sec.appendChild(list);
  return sec;
}

async function showTracks() {
  closeSheets();
  closeResume();
  const sheet = $('view-tracks');
  sheet.hidden = false;
  document.body.classList.add('no-scroll');
  const body = $('tracks-body');
  body.textContent = '';
  body.appendChild(div('sheet-loading', 'Loading tracks…'));
  try {
    const j = await jget('/track-list');
    if (!j.success) throw new Error('no media loaded');
    body.textContent = '';
    const subs = j.subtitle || [];
    const audio = j.audio || [];
    // Subtitle rows: Off + one per track (selected when the server says so).
    const subRows = [{ identifier: 'off', title: 'Off', selected: !subs.some(t => t.selected) }]
      .concat(subs.map(t => Object.assign({}, t)));
    body.appendChild(tracksSection('Subtitles', subRows, (id) => {
      doTransport('/select-subtitle?identifier=' + encodeURIComponent(id));
    }));
    body.appendChild(tracksSection('Audio', audio, (id) => {
      doTransport('/select-audio?identifier=' + encodeURIComponent(id));
    }));
    // Audio rows are listed but not switchable on direct (non-transcoding)
    // sources - the server marks them supported:false; the note explains it.
    if (audio.length && !audio.some(t => t.supported)) {
      body.appendChild(div('tracks-note', 'Audio switching needs transcoding - not available for this file.'));
    }
    body.appendChild(subSizeSection()); // "Aa" size stepper lives in the CC sheet (#116)
  } catch (e) {
    body.textContent = '';
    body.appendChild(div('sheet-loading', 'Tracks unavailable: ' + e.message));
  }
}

// Both local and cast playback open the tracks sheet (audio + subtitles) off
// the CC button - local mode lists the file's sidecar + embedded subtitle
// tracks (issue #113), a cast session lists the live media's /track-list.
$('cc').addEventListener('click', () => {
  if (localMode) { showLocalTracks(); showControls(); return; }
  showTracks();
});
$('tracks-close').addEventListener('click', closeSheets);
$('view-tracks').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeSheets();
});

// --- aspect ratio / zoom (cast only) -------------------------------------
// The aspect button (shown only while casting to a TV, see updateCastTargetUI)
// cycles the TV picture Fit -> Zoom -> Wide, sending the preset to the server
// (/video-zoom), which drives the receiver's video-element scale. The active
// preset is reflected from /status (videoScale) so it never drifts from the
// server, which resets it per cast session. Inert for local playback (the
// receiver applies the scale).
const ASPECT_MODES = ['normal', 'zoom', 'stretch'];
const ASPECT_LABELS = { normal: 'Fit', zoom: 'Zoom', stretch: 'Wide' };
let aspectMode = 'normal';

function renderAspectBtn() {
  const lab = $('aspect-label'), btn = $('aspect-btn');
  if (!lab || !btn) return;
  lab.textContent = ASPECT_LABELS[aspectMode] || 'Fit';
  btn.classList.toggle('on', aspectMode !== 'normal');
}

// setAspectFromStatus reflects the server's videoScale (absent = Fit) without
// sending anything - the /status echo path.
function setAspectFromStatus(scale) {
  const next = ASPECT_MODES.indexOf(scale) > -1 ? scale : 'normal';
  if (next === aspectMode) return;
  aspectMode = next;
  renderAspectBtn();
}

// cycleAspect advances to the next preset and pushes it to the server.
function cycleAspect() {
  const i = ASPECT_MODES.indexOf(aspectMode);
  aspectMode = ASPECT_MODES[(i + 1) % ASPECT_MODES.length];
  renderAspectBtn();
  jget('/video-zoom?mode=' + encodeURIComponent(aspectMode))
    .then((j) => { if (!j || !j.success) toast('Could not change the TV aspect'); })
    .catch(() => toast('Could not change the TV aspect'));
}

$('aspect-btn').addEventListener('click', cycleAspect);

// --- subtitle size / style control (issues #30/#85; folded into CC per #116) --
// The A−/A+ size stepper lives INSIDE the Audio & subtitles sheet (opened by the
// single CC button, issue #116) - no separate "Aa" button on the transport bar.
// In LOCAL playback the stepper scales the #local-subs cue container (and the
// native ::cue rule) and persists the choice; in a CAST session it steps the
// shared server size preset the TV renders. "More style options…" opens
// Settings → Subtitles (color/position). See subSizeSection() below.
const SUBSCALE_MIN = 0.7, SUBSCALE_MAX = 2.2, SUBSCALE_STEP = 0.15;
let localSubScale = 1;

function loadSubScale() {
  const v = parseFloat(localStorage.getItem(LS_SUBSCALE));
  localSubScale = (isFinite(v) && v > 0) ? Math.min(SUBSCALE_MAX, Math.max(SUBSCALE_MIN, v)) : 1;
  applyLocalSubScale();
}
function applyLocalSubScale() {
  const px = Math.round(17 * localSubScale); // 17px is the .local-subs base size
  const subs = $('local-subs');
  if (subs) subs.style.fontSize = px + 'px';
  // Keep native ::cue rendering (fallback path) in step via a managed rule.
  let st = document.getElementById('cue-style');
  if (!st) { st = document.createElement('style'); st.id = 'cue-style'; document.head.appendChild(st); }
  st.textContent = '#local-video::cue{font-size:' + px + 'px;}';
  updateSubSizeLabel();
}
// applyLocalSubStyle maps the shared subtitle colour preset (subtitleStyle.color,
// issue #30) onto the local "This device" overlay so colour/style - not just size
// - apply on the local player, matching what the cast device shows. fg is the
// text colour and edge the outline; a dark caption box carries light text and a
// light box carries dark text so all five presets stay legible over any frame.
function applyLocalSubStyle() {
  const sw = SUB_COLOR_SWATCHES[subtitleStyle.color] || SUB_COLOR_SWATCHES['1'];
  const box = isLightColor(sw.fg) ? 'rgba(0,0,0,.62)' : 'rgba(232,232,232,.88)';
  const outline = '-1px -1px 0 ' + sw.edge + ',1px -1px 0 ' + sw.edge +
    ',-1px 1px 0 ' + sw.edge + ',1px 1px 0 ' + sw.edge + ',0 1px 4px rgba(0,0,0,.55)';
  let st = document.getElementById('sub-color-style');
  if (!st) { st = document.createElement('style'); st.id = 'sub-color-style'; document.head.appendChild(st); }
  st.textContent = '.local-subs .local-subs-cue{color:' + sw.fg + ';background:' + box + ';text-shadow:' + outline + ';}';
}
// isLightColor: rough luminance test on a #RRGGBB value (named colours count as
// light) - decides the caption box shade in applyLocalSubStyle.
function isLightColor(hex) {
  const m = /^#([0-9a-f]{6})$/i.exec(hex || '');
  if (!m) return true;
  const n = parseInt(m[1], 16);
  return (0.2126 * ((n >> 16) & 255) + 0.7152 * ((n >> 8) & 255) + 0.0722 * (n & 255)) > 140;
}
function updateSubSizeLabel() {
  const el = $('sub-size-now');
  if (!el) return;
  el.textContent = localMode
    ? Math.round(localSubScale * 100) + '%'
    : (SUB_SIZE_LABELS[subtitleStyle.size] || subtitleStyle.size || '-');
}
function stepSubSize(dir) {
  if (localMode) {
    localSubScale = Math.min(SUBSCALE_MAX, Math.max(SUBSCALE_MIN, localSubScale + dir * SUBSCALE_STEP));
    try { localStorage.setItem(LS_SUBSCALE, String(localSubScale)); } catch (e) { /* private mode */ }
    applyLocalSubScale();
    if (!$('cc').classList.contains('on')) toast('Subtitle size ' + Math.round(localSubScale * 100) + '% - turn on CC to see it');
  } else {
    // Cast: step the shared server size preset (rendered on the TV).
    const i = SUB_SIZES.indexOf(subtitleStyle.size);
    const ni = Math.min(SUB_SIZES.length - 1, Math.max(0, (i < 0 ? 1 : i) + dir));
    setSubtitleStyle('size', SUB_SIZES[ni]);
    updateSubSizeLabel();
  }
  if (localMode) showControls();
}

// --- local subtitle timing / sync offset (issue #30) -------------------------
// A per-device sync offset (seconds, + = captions later) for local "This device"
// playback: local cues are painted from a hidden <track>, so we shift the track's
// cue start/end times to nudge captions into step with the audio. The cast device
// keeps its own A/V-sync offset (desktop setSubtitleOffset), so this leg covers
// the local surface the cast offset can't reach.
const SUBOFF_MIN = -10, SUBOFF_MAX = 10, SUBOFF_STEP = 0.25;
let localSubOffset = 0;   // desired offset, seconds
let localSubApplied = 0;  // offset already baked into the live track's cue times
function loadSubOffset() {
  const v = parseFloat(localStorage.getItem(LS_SUBOFFSET));
  localSubOffset = isFinite(v) ? Math.min(SUBOFF_MAX, Math.max(SUBOFF_MIN, v)) : 0;
}
// syncTrackOffset shifts the live track's cues by exactly the delta not yet
// applied (idempotent via localSubApplied). WebVTT cue start/end are writable;
// assign in an order that never leaves start > end.
function syncTrackOffset() {
  const tr = localTrackEl && localTrackEl.track;
  if (!tr || !tr.cues) return;
  const delta = localSubOffset - localSubApplied;
  localSubApplied = localSubOffset;
  if (!delta) return;
  for (let i = 0; i < tr.cues.length; i++) {
    const c = tr.cues[i];
    const ns = Math.max(0, c.startTime + delta);
    const ne = Math.max(ns, c.endTime + delta);
    if (delta > 0) { c.endTime = ne; c.startTime = ns; }
    else { c.startTime = ns; c.endTime = ne; }
  }
  if (!$('local-subs').hidden) renderLocalSubs();
}
function fmtSubOffset() {
  const r = Math.round(localSubOffset * 100) / 100;
  return (r > 0 ? '+' : '') + r + 's';
}
function updateSubOffsetLabel() {
  const el = $('sub-offset-now');
  if (el) el.textContent = fmtSubOffset();
}
function stepSubOffset(dir) {
  localSubOffset = Math.min(SUBOFF_MAX, Math.max(SUBOFF_MIN,
    Math.round((localSubOffset + dir * SUBOFF_STEP) * 100) / 100));
  try { localStorage.setItem(LS_SUBOFFSET, String(localSubOffset)); } catch (e) { /* private mode */ }
  syncTrackOffset();
  updateSubOffsetLabel();
  if (!$('cc').classList.contains('on')) toast('Subtitle timing ' + fmtSubOffset() + ' - turn on CC to see it');
  showControls();
}
function resetSubOffset() {
  localSubOffset = 0;
  try { localStorage.setItem(LS_SUBOFFSET, '0'); } catch (e) { /* private mode */ }
  syncTrackOffset();
  updateSubOffsetLabel();
  showControls();
}
// subTimingSection builds the "Subtitle timing" block appended inside the Audio &
// subtitles sheet in LOCAL playback: −/+ steppers that nudge the offset and a
// centre readout that doubles as a reset (tap to zero). Rebuilt each open; the
// readout carries id "sub-offset-now" so updateSubOffsetLabel keeps it live.
function subTimingSection() {
  const sec = div('tracks-sec');
  sec.appendChild(div('tracks-head', 'Subtitle timing'));
  const row = div('sub-size-row');
  const mkStep = (label, aria, dir) => {
    const b = document.createElement('button');
    b.className = 'sub-step'; b.type = 'button';
    b.setAttribute('aria-label', aria); b.textContent = label;
    b.addEventListener('click', (e) => { e.stopPropagation(); stepSubOffset(dir); });
    return b;
  };
  const now = document.createElement('button');
  now.className = 'sub-size-now sub-offset-now'; now.id = 'sub-offset-now'; now.type = 'button';
  now.setAttribute('aria-label', 'Reset subtitle timing'); now.title = 'Tap to reset';
  now.textContent = fmtSubOffset();
  now.addEventListener('click', (e) => { e.stopPropagation(); resetSubOffset(); });
  row.appendChild(mkStep('−', 'Subtitles earlier', -1));
  row.appendChild(now);
  row.appendChild(mkStep('+', 'Subtitles later', 1));
  sec.appendChild(row);
  sec.appendChild(div('sub-hint', 'Nudge captions ' + SUBOFF_STEP + 's at a time to match the audio.'));
  return sec;
}
// subSizeSection builds the "Subtitle size" block appended inside the Audio &
// subtitles sheet (issue #116): an A−/A+ stepper, the current size, and a
// shortcut to the full style options. Rebuilt each time the sheet opens; the
// stepper drives stepSubSize (local scale / cast preset) and the label element
// carries id "sub-size-now" so updateSubSizeLabel keeps it live after a step.
function subSizeSection() {
  const sec = div('tracks-sec');
  sec.appendChild(div('tracks-head', 'Subtitle size'));
  const row = div('sub-size-row');
  const mkStep = (label, aria, dir) => {
    const b = document.createElement('button');
    b.className = 'sub-step'; b.type = 'button';
    b.setAttribute('aria-label', aria); b.textContent = label;
    b.addEventListener('click', (e) => { e.stopPropagation(); stepSubSize(dir); });
    return b;
  };
  const now = div('sub-size-now'); now.id = 'sub-size-now';
  now.textContent = localMode
    ? Math.round(localSubScale * 100) + '%'
    : (SUB_SIZE_LABELS[subtitleStyle.size] || subtitleStyle.size || '-');
  row.appendChild(mkStep('A−', 'Smaller subtitles', -1));
  row.appendChild(now);
  row.appendChild(mkStep('A+', 'Larger subtitles', 1));
  sec.appendChild(row);
  const more = document.createElement('button');
  more.className = 'sub-more'; more.type = 'button';
  more.textContent = 'More style options…';
  more.addEventListener('click', (e) => { e.stopPropagation(); closeSheets(); openSettings(); });
  sec.appendChild(more);
  return sec;
}

// Fullscreen (local player): real Fullscreen API with an iOS/webkit + CSS
// fallback. The button only shows in local mode.
$('fs-btn').addEventListener('click', () => { toggleFullscreen(); showControls(); });
document.addEventListener('fullscreenchange', onFullscreenChange);
document.addEventListener('webkitfullscreenchange', onFullscreenChange);
// Non-native codec / decode error → offer casting instead.
$('unplayable-cast').addEventListener('click', () => {
  const p = playerCtx ? { path: playerCtx.path, title: playerCtx.title } : null;
  stopLocalPlayback();
  if (p) { pendingCast = { path: p.path, title: p.title, startTime: null }; showDevices(); }
});
// Re-lay-out cleanly when the device rotates mid-playback.
window.addEventListener('orientationchange', () => { if (localMode) showControls(); });
// Keep the transport bar up while the user is interacting (issue #106): a
// pointer move over the frame or any keypress resets the auto-hide timer.
$('view-player').addEventListener('pointermove', onPlayerInteract);
document.addEventListener('keydown', onPlayerInteract);

// Keyboard shortcuts for the local ("This device") player, aligned with the
// conventions people already know from YouTube and other web players (user:
// "keyboard skip left/right and space should work; align with standards"):
//   Space / K   play-pause          M         mute
//   Left/Right  seek -/+ 5s         F         fullscreen
//   J / L       seek -/+ 10s        Home/End  start / end
//   Up / Down   volume +/- 5%       0-9       jump to that tenth of the file
// Active only in the local player and never while a text field is focused
// (search, rename, etc.). preventDefault stops the page scrolling on Space and
// the arrows, and stops Space from also "clicking" a focused transport button.
function onPlayerKeydown(e) {
  if (!localMode) return;
  const t = e.target;
  if (t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName || ''))) return;
  if (e.altKey || e.ctrlKey || e.metaKey) return;
  const dur = localVideo.duration || 0;
  const seekBy = (d) => {
    const t2 = (localVideo.currentTime || 0) + d;
    localVideo.currentTime = dur > 0 ? Math.min(dur - 0.3, Math.max(0, t2)) : Math.max(0, t2);
    showControls();
  };
  const volBy = (d) => {
    const ceil = boostArmed ? MAXVOL : 100; // keyboard can't cross the gate either
    let v = Math.round((+$('volume').value || 0) + d);
    v = Math.min(ceil, Math.max(0, v));
    const base = Math.min(100, v), boost = v > 100 ? v / 100 : 1;
    localMuted = base === 0; localVideo.muted = localMuted;
    if (!localMuted) localVideo.volume = base / 100;
    localBoost = boost;
    if (boost > 1) ensureBoostGraph((ok) => { if (ok) applyLocalBoost(); }); else applyLocalBoost();
    $('volume').value = v; setVolStyle(v); updateVolLabel(v); setMuteIcon(localMuted);
    flashVolPopup(); showControls();
  };
  let handled = true;
  switch (e.key) {
    case ' ': case 'k': case 'K': localPlayPauseToggle(); break; // keyboard toggles immediately (not reveal-first)
    case 'ArrowLeft': seekBy(-5); break;
    case 'ArrowRight': seekBy(5); break;
    case 'j': case 'J': seekBy(-10); break;
    case 'l': case 'L': seekBy(10); break;
    case 'ArrowUp': volBy(5); break;
    case 'ArrowDown': volBy(-5); break;
    case 'm': case 'M': toggleLocalMute(); break;
    case 'f': case 'F': toggleFullscreen(); showControls(); break;
    case 'Home': if (dur > 0) { localVideo.currentTime = 0; showControls(); } break;
    case 'End': if (dur > 0) { localVideo.currentTime = Math.max(0, dur - 1); showControls(); } break;
    default:
      if (dur > 0 && e.key >= '0' && e.key <= '9') { localVideo.currentTime = dur * (parseInt(e.key, 10) / 10); showControls(); }
      else handled = false;
  }
  if (handled) e.preventDefault();
}
document.addEventListener('keydown', onPlayerKeydown);
// Persist progress + the view descriptor and drop the wake lock when the
// page/tab goes away (F5, tab switch, close) - the descriptor must be complete
// even if the throttled writer never fired.
window.addEventListener('pagehide', () => {
  flushViewState();
  if (localMode) { saveResumeNow(); releaseWake(); }
});
document.addEventListener('visibilitychange', () => {
  if (document.hidden) {
    hiddenSince = Date.now();
    flushViewState();
    if (localMode) { saveResumeNow(); releaseWake(); }
  } else {
    if (hiddenSince && Date.now() - hiddenSince > AWAY_MS) awayLong = true; // away a while → re-ask the host before the next cast
    hiddenSince = 0;
    if (!localMode) pollStatus(); // refresh the connection state on return so the stale check is current
    if (localMode && isPlaying) requestWake();
    maybeRefreshProgress(); // pick up watches from other devices while away
    refreshLibraryFull(false); // pick up newly-added / finished-downloading titles on return
  }
});
// Foreground idle: if the app has not been touched (and no cast was playing) for
// AWAY_MS, treat the NEXT interaction as a return from a long absence and re-ask
// the cast target - the same one-shot awayLong the long-background path sets. The
// gap is captured on the interaction itself (which then resets lastActive), so
// the very tap that starts a cast still counts as "was idle" if it followed a
// 5-min lull. A cast actively playing keeps lastActive fresh (pollStatus), so a
// video running on the TV counts as using it and never triggers the re-ask.
['pointerdown', 'keydown', 'touchstart', 'wheel'].forEach((ev) => {
  window.addEventListener(ev, () => {
    const t = Date.now();
    if (t - lastActive > AWAY_MS) awayLong = true;
    lastActive = t;
  }, { capture: true, passive: true });
});
// Shared watch history: also converge on tab focus and a slow idle poll, so two
// devices open side by side stay in sync without any interaction.
window.addEventListener('focus', maybeRefreshProgress);
window.addEventListener('focus', () => refreshLibraryFull(false));
setInterval(maybeRefreshProgress, 30000);
setInterval(() => refreshLibraryFull(false), 60000); // keep the library/home current without a reload
// Scroll position is part of the descriptor (throttled like the rest).
window.addEventListener('scroll', () => saveViewState(), { passive: true });

// --- playlists (server-owned) ----------------------------------
// The playlists live on the SERVER and are shared by every client (the old
// browser UI over socket RPCs, the native desktop app, this PWA). This panel
// is one client over the /playlists* HTTP surface; the 2s /status poll carries
// the active-playlist snapshot (playlist block) so cross-client changes
// surface here without a websocket. The server is the SOLE owner - after any
// mutation we re-fetch the doc instead of trusting local state.

let plEnabled = false;   // PLAYLIST_ENABLED gate (the server answers the list)
let plList = [];         // [{id, name}] from /playlists
let plOpen = null;       // open playlist details {id, name, items, selectedId, repeatMode}
let plItemSeq = 0;       // local item-id generator (the client owns item ids)
let plSeenActive = 0;    // last /status.playlist.id we rendered

// Gate check: the server hides the surface while PLAYLIST_ENABLED is
// explicitly false; the button appears only once the list is confirmed.
async function initPlaylists() {
  try {
    const j = await jget('/playlists');
    if (j.success) { plEnabled = true; $('playlists-btn').hidden = false; }
  } catch (e) { /* older server - keep the panel hidden */ }
}

async function openPlaylists() {
  closeSheets();
  closeResume();
  $('view-playlists').hidden = false;
  document.body.classList.add('no-scroll');
  showPlaylistList();
  await loadPlaylistList();
}

function showPlaylistList() {
  $('pl-sheet-title').textContent = 'Playlists';
  $('pl-list-view').hidden = false;
  $('pl-open-view').hidden = true;
}

async function loadPlaylistList() {
  try {
    const j = await jget('/playlists');
    if (!j.success) {
      if (j.reason === 'playlists-disabled') {
        plEnabled = false;
        $('playlists-btn').hidden = true;
        toast('Playlists are disabled in the server settings');
      }
      throw new Error(j.reason || 'unavailable');
    }
    plList = j.playlists || [];
    renderPlaylistList();
  } catch (e) { toast('Could not load playlists: ' + e.message); }
}

function renderPlaylistList() {
  const list = $('pl-list');
  list.textContent = '';
  const activeID = (lastStatus && lastStatus.playlist) ? lastStatus.playlist.id : 0;
  if (!plList.length) { list.appendChild(div('muted', 'No playlists yet.')); return; }
  for (const p of plList) {
    const row = div('pl-row' + (p.id === activeID ? ' active' : ''));
    const ico = div('pl-ico');
    ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M14 10H2v2h12v-2zm0-4H2v2h12V6zm4 8v-4h-2v4h-4v2h4v4h2v-4h4v-2h-4z"/></svg>';
    row.appendChild(ico);
    const main = div('pl-main');
    main.appendChild(div('pl-name', p.name));
    if (p.id === activeID) main.appendChild(div('pl-sub', 'Active'));
    row.appendChild(main);
    const rm = document.createElement('button');
    rm.className = 'pl-remove';
    rm.setAttribute('aria-label', 'Delete ' + p.name);
    rm.innerHTML = '<svg viewBox="0 0 24 24"><path d="M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z"/></svg>';
    rm.addEventListener('click', (ev) => { ev.stopPropagation(); deletePlaylist(p); });
    row.appendChild(rm);
    row.addEventListener('click', () => openPlaylist(p.id));
    list.appendChild(row);
  }
}

async function createPlaylist() {
  const name = $('pl-new-name').value.trim();
  if (!name) { toast('Enter a playlist name'); return; }
  try {
    const j = await jget('/playlists/create?name=' + encodeURIComponent(name));
    if (!j.success) throw new Error(j.reason || 'create failed');
    $('pl-new-name').value = '';
    toast('Created "' + name + '"');
    await loadPlaylistList();
    if (j.playlist) await openPlaylist(j.playlist.id);
  } catch (e) { toast('Create failed: ' + e.message); }
}

async function openPlaylist(id) {
  try {
    const j = await jget('/playlists/get?id=' + id);
    if (!j.success) throw new Error(j.reason || 'load failed');
    plOpen = j.playlist;
    $('pl-sheet-title').textContent = plOpen.name || 'Playlist';
    $('pl-open-name').value = plOpen.name || '';
    $('pl-list-view').hidden = true;
    $('pl-open-view').hidden = false;
    renderRepeatMode();
    const nowPlaying = lastStatus && lastStatus.sessionId && lastStatus.mediaId;
    $('pl-add-now').hidden = !nowPlaying;
    renderPlaylistItems();
  } catch (e) { toast('Could not open playlist: ' + e.message); }
}

// One item row: hybrid art tile + title; exists:false rows are greyed out
// (unplayable - the server stamps exists via os.Stat). Tapping the row plays
// it "from here": the item is selected on the server first, so next/prev walk
// the server-owned selection.
function renderPlaylistItems() {
  const box = $('pl-items');
  box.textContent = '';
  const items = (plOpen && plOpen.items) || [];
  $('pl-empty').hidden = items.length > 0;
  const isActive = lastStatus && lastStatus.playlist && lastStatus.playlist.id === plOpen.id;
  const sel = plOpen ? (plOpen.selectedId || '') : '';
  items.forEach((it, i) => {
    const row = div('pl-item' + (it.exists === false ? ' missing' : '') +
      (isActive && sel === it.id ? ' active' : ''));
    const art = div('pl-art');
    const doc = docForPath(it.path);
    fillArt(art, artSrc(doc), it.title || stem(it.path));
    row.appendChild(art);
    const main = div('pl-main');
    main.appendChild(div('pl-title', it.title || stem(it.path)));
    main.appendChild(div('pl-sub', it.exists === false ? 'Missing on server' : (it.path || '')));
    row.appendChild(main);
    const acts = div('pl-acts');
    const actBtn = (d, label) => {
      const b = document.createElement('button');
      b.className = 'pl-act' + (label.indexOf('Remove') === 0 ? ' danger' : '');
      b.setAttribute('aria-label', label);
      b.innerHTML = '<svg viewBox="0 0 24 24"><path d="' + d + '"/></svg>';
      return b;
    };
    const up = actBtn('M4 12l1.41 1.41L11 7.83V20h2V7.83l5.58 5.59L20 12l-8-8-8 8z', 'Move up');
    up.addEventListener('click', (ev) => { ev.stopPropagation(); reorderPlaylistItem(i, -1); });
    const down = actBtn('M20 12l-1.41-1.41L13 16.17V4h-2v12.17l-5.58-5.59L4 12l8 8 8-8z', 'Move down');
    down.addEventListener('click', (ev) => { ev.stopPropagation(); reorderPlaylistItem(i, 1); });
    const rm = actBtn('M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z', 'Remove item');
    rm.addEventListener('click', (ev) => { ev.stopPropagation(); removePlaylistItem(it); });
    acts.appendChild(up);
    acts.appendChild(down);
    acts.appendChild(rm);
    row.appendChild(acts);
    row.addEventListener('click', () => playPlaylistItem(it));
    box.appendChild(row);
  });
}

async function playPlaylistItem(it) {
  if (it.exists === false) { toast('This file is no longer on the server'); return; }
  // Anchor the server-owned selection ("play from here"), then the normal
  // cast flow - next/prev after this walk the playlist on the server.
  try {
    const j = await jget('/playlists/select-item?id=' + encodeURIComponent(it.id));
    if (!j.success) throw new Error(j.reason || 'select failed');
  } catch (e) { toast('Could not select item: ' + e.message); return; }
  closeSheets();
  startCast(it.path, it.title || stem(it.path), null);
}

async function reorderPlaylistItem(idx, dir) {
  const items = (plOpen && plOpen.items) || [];
  const j2 = idx + dir;
  if (j2 < 0 || j2 >= items.length) return;
  const next = items.slice();
  const [it] = next.splice(idx, 1);
  next.splice(j2, 0, it);
  await commitPlaylistItems(next);
}

async function removePlaylistItem(it) {
  const items = (plOpen && plOpen.items) || [];
  await commitPlaylistItems(items.filter((x) => x.id !== it.id));
}

// Reorder = update with the items in the new order (the store commits the
// whole document; the client owns item order).
async function commitPlaylistItems(items) {
  try {
    const j = await jget('/playlists/update?id=' + plOpen.id +
      '&items=' + encodeURIComponent(JSON.stringify(items)));
    if (!j.success) throw new Error(j.reason || 'update failed');
    await openPlaylist(plOpen.id); // re-fetch: the server is the source of truth
  } catch (e) { toast('Update failed: ' + e.message); }
}

async function renamePlaylist() {
  const name = $('pl-open-name').value.trim();
  if (!name || !plOpen || name === plOpen.name) return;
  try {
    const j = await jget('/playlists/update?id=' + plOpen.id + '&name=' + encodeURIComponent(name));
    if (!j.success) throw new Error(j.reason || 'rename failed');
    toast('Renamed to "' + name + '"');
    plOpen.name = name;
    $('pl-sheet-title').textContent = name;
    loadPlaylistList();
  } catch (e) { toast('Rename failed: ' + e.message); }
}

async function deletePlaylist(p) {
  if (!confirm('Delete playlist "' + p.name + '"?')) return;
  try {
    const j = await jget('/playlists/remove?id=' + p.id);
    if (!j.success) throw new Error(j.reason || 'delete failed');
    toast('Deleted "' + p.name + '"');
    if (plOpen && plOpen.id === p.id) { plOpen = null; showPlaylistList(); }
    loadPlaylistList();
  } catch (e) { toast('Delete failed: ' + e.message); }
}

function renderRepeatMode() {
  const mode = (plOpen && plOpen.repeatMode) || 'off';
  document.querySelectorAll('.pl-mode .seg-btn').forEach((b) =>
    b.classList.toggle('active', b.dataset.plMode === mode));
}

// addItemsToPlaylist appends items to a playlist (whole-doc update - read the
// latest, append, commit). The target playlist may be open or the active one.
async function addItemsToPlaylist(p, newItems) {
  try {
    const j = await jget('/playlists/get?id=' + p.id);
    if (!j.success) throw new Error(j.reason || 'load failed');
    const items = (j.playlist.items || []).concat(newItems);
    const u = await jget('/playlists/update?id=' + p.id +
      '&items=' + encodeURIComponent(JSON.stringify(items)));
    if (!u.success) throw new Error(u.reason || 'update failed');
    toast('Added to "' + (j.playlist.name || 'playlist') + '"');
    if (plOpen && plOpen.id === p.id) await openPlaylist(p.id);
  } catch (e) { toast('Add failed: ' + e.message); }
}

// "+" on a library row (movies + episodes): appends that media to the open
// playlist, else to the active one (the server always has one).
async function addToPlaylistFromLibrary(path, title) {
  const target = (plOpen && plOpen.id) ||
    (lastStatus && lastStatus.playlist && lastStatus.playlist.id) || 0;
  if (!target) { toast('No playlist is active'); return; }
  await addItemsToPlaylist({ id: target }, [{ id: 'pwa-' + (++plItemSeq), path, title }]);
}

async function addNowPlaying() {
  if (!plOpen) return;
  const path = lastStatus && lastStatus.mediaId;
  if (!path) return;
  await addItemsToPlaylist(plOpen,
    [{ id: 'pwa-' + (++plItemSeq), path, title: lastStatus.mediaTitle || stem(path) }]);
}

// /status poll integration: cross-client playlist changes surface while the
// sheet is open - a different active playlist reloads the list, a different
// selection re-highlights the open playlist's rows.
function syncPlaylistsFromStatus(j) {
  const sp = j.playlist;
  if (sp && sp.id !== plSeenActive) {
    plSeenActive = sp.id;
    loadPlaylistList();
    if (plOpen && plOpen.id !== sp.id) { plOpen = null; showPlaylistList(); }
  }
  if (plOpen && sp && sp.id === plOpen.id && sp.selectedId !== plOpen.selectedId) {
    plOpen.selectedId = sp.selectedId;
    renderPlaylistItems();
  }
  if (plOpen) $('pl-add-now').hidden = !(j.sessionId && j.mediaId);
}

$('playlists-btn').addEventListener('click', openPlaylists);
$('pl-close').addEventListener('click', closeSheets);
$('view-playlists').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeSheets();
});
$('pl-new-btn').addEventListener('click', createPlaylist);
$('pl-new-name').addEventListener('keydown', (e) => { if (e.key === 'Enter') createPlaylist(); });
$('pl-back').addEventListener('click', () => { plOpen = null; showPlaylistList(); loadPlaylistList(); });
$('pl-rename').addEventListener('click', renamePlaylist);
$('pl-open-name').addEventListener('keydown', (e) => { if (e.key === 'Enter') renamePlaylist(); });
$('pl-delete').addEventListener('click', () => { if (plOpen) deletePlaylist(plOpen); });
$('pl-add-now').addEventListener('click', addNowPlaying);
document.querySelectorAll('.pl-mode .seg-btn').forEach((b) =>
  b.addEventListener('click', async () => {
    if (!plOpen) return;
    const mode = b.dataset.plMode;
    try {
      const j = await jget('/playlists/repeat-mode?mode=' + mode);
      if (!j.success) throw new Error(j.reason || 'repeat mode failed');
      plOpen.repeatMode = mode;
      renderRepeatMode();
      toast(mode === 'off' ? 'Repeat off' : mode === 'on' ? 'Repeat all' : 'Repeat one');
    } catch (e) { toast('Repeat mode failed: ' + e.message); }
  }));


// --- quality picker (server-owned list) --------------------------------------
// The picker renders from /status.qualityPresets - the presets that fit the
// loaded media, marked selected/recommended - and changing quality re-issues
// /load-media at the CURRENT position with ?quality=<id> (the server's loader
// soft-reloads in place and restarts the transcode, so the delivered stream
// actually changes). No hardcoded list: whatever the server advertises is
// what the client can pick.

function qualityMenuKey(j) {
  const presets = j.qualityPresets || [];
  return presets.map(p => p.id).join(',') + '|' + (j.quality || 'Original');
}

function qualityDisplay(id) {
  return (id && id !== 'Original') ? id : 'HD';
}

function renderQuality(j) {
  const presets = j.qualityPresets || [];
  const cur = j.quality || 'Original';
  $('quality-label').textContent = qualityDisplay(cur);
  $('quality').classList.toggle('on', cur !== 'Original' && presets.length > 0);
  const menu = $('quality-menu');
  if (!presets.length) {
    // Nothing loaded → no picker (and keep any stale rows from reopening).
    menu.hidden = true;
    menu.dataset.key = '';
    return;
  }
  if (menu.dataset.key === qualityMenuKey(j)) return; // list unchanged
  menu.dataset.key = qualityMenuKey(j);
  menu.textContent = '';
  for (const p of presets) {
    const row = div('quality-row' + (p.id === cur ? ' selected' : ''), p.id);
    if (p.recommended) row.appendChild(div('quality-rec', 'recommended'));
    row.addEventListener('click', () => {
      menu.hidden = true;
      if (p.id === cur) return;
      const path = (playerCtx && playerCtx.path) || j.mediaId || '';
      if (!path) return;
      const t = Math.max(0, Math.floor(lastPos || 0)); // preserve position
      doTransport('/load-media?mediaId=' + encodeURIComponent(path) +
        '&startTime=' + t + '&quality=' + encodeURIComponent(p.id));
      setTimeout(pollStatus, 400);
    });
    menu.appendChild(row);
  }
}

// --- local playback tester (the on-screen "change/test" control) -------------
// In local ("This device") playback the HD button opens this menu instead of the
// cast quality presets. It forces the delivery path (Auto / hls.js / Native HLS /
// Direct) so a playback problem is A/B testable on the real device, and it shows
// what the browser supports plus whether audio is actually decoding right now.
// Picking a path persists it and restarts the current file at its position.
const PLAYBACK_MODES = [
  { id: '', label: 'Auto', hint: 'recommended' },
  { id: 'hlsjs', label: 'hls.js (MSE)', hint: 'reliable audio' },
  { id: 'native', label: 'Native HLS', hint: 'browser m3u8' },
  { id: 'direct', label: 'Direct file', hint: 'no transcode' },
];

// localPlaybackLabel is the short HD-button caption for local playback: 'HD' on
// Auto (the familiar look), otherwise the forced path so the tester state shows.
function localPlaybackLabel() {
  switch (playbackModeOverride || recoveryMode) {
    case 'hlsjs': return 'HLS';
    case 'native': return 'NAT';
    case 'direct': return 'DIR';
    default: return 'HD';
  }
}

function renderLocalQualityLabel() {
  if (!localMode) return;
  $('quality-label').textContent = localPlaybackLabel();
  $('quality').classList.toggle('on', !!(playbackModeOverride || recoveryMode));
}

// renderLocalPlaybackMenu paints the tester into #quality-menu: the four delivery
// paths (current one marked) plus two live status lines (browser support, and the
// current resolution + whether audio is decoding). It is a snapshot; reopen to
// refresh the numbers.
function renderLocalPlaybackMenu() {
  const menu = $('quality-menu');
  menu.textContent = '';
  menu.dataset.key = 'local-playback';
  menu.appendChild(div('quality-head', 'Playback (test)'));
  const eff = playbackModeOverride || recoveryMode || '';
  for (const m of PLAYBACK_MODES) {
    const sel = eff === m.id;
    const row = div('quality-row' + (sel ? ' selected' : ''), m.label);
    row.appendChild(div('quality-rec', m.hint));
    row.addEventListener('click', () => { menu.hidden = true; applyPlaybackModeOverride(m.id); });
    menu.appendChild(row);
  }
  const v = localVideo;
  const hasCounters = typeof v.webkitVideoDecodedByteCount === 'number';
  const adec = v.webkitAudioDecodedByteCount || 0;
  const vdec = v.webkitVideoDecodedByteCount || 0;
  menu.appendChild(div('quality-info', 'MSE ' + (window.MediaSource ? 'yes' : 'no') +
    ', native HLS ' + (nativeHLS() ? 'yes' : 'no')));
  let audioState;
  if (!hasCounters) audioState = 'audio: unknown';
  else if (vdec > 0 && adec === 0) audioState = 'audio: SILENT';
  else if (adec > 0) audioState = 'audio: OK';
  else audioState = 'audio: waiting';
  const dim = (v.videoWidth && v.videoHeight) ? (v.videoWidth + 'x' + v.videoHeight) : 'no video yet';
  menu.appendChild(div('quality-info', dim + ', ' + audioState));
}

// applyPlaybackModeOverride records the tester's choice and restarts the current
// local file with the new delivery path, preserving position.
function applyPlaybackModeOverride(mode) {
  playbackModeOverride = mode || null;
  recoveryMode = null; audioRecoverTried = 0; // an explicit choice clears auto-recovery
  try {
    if (playbackModeOverride) localStorage.setItem('upcast.pwa.playbackMode', playbackModeOverride);
    else localStorage.removeItem('upcast.pwa.playbackMode');
  } catch (e) { /* localStorage may be unavailable */ }
  renderLocalQualityLabel();
  if (localMode && playerCtx && playerCtx.path) {
    localPendingStart = Math.max(0, Math.floor(localVideo.currentTime || lastPos || 0));
    startDirectPlay(playerCtx.path);
  }
}

$('quality').addEventListener('click', (e) => {
  e.stopPropagation();
  const menu = $('quality-menu');
  if (localMode) {
    // Local playback: the on-screen tester (delivery path + live decode status).
    if (menu.hidden) { renderLocalPlaybackMenu(); menu.hidden = false; }
    else menu.hidden = true;
    return;
  }
  if (!menu.dataset.key) renderQuality(lastStatus || {}); // rows not built yet
  // Never reveal an empty popover (issue #111): renderQuality clears dataset.key
  // when there are no presets (a fresh cast load has none until the first /status
  // lands). Only open when there are rows.
  if (!menu.dataset.key) { menu.hidden = true; return; }
  menu.hidden = !menu.hidden;
});
// Tap anywhere outside the picker closes it.
document.addEventListener('click', (e) => {
  const menu = $('quality-menu');
  if (!menu.hidden && !e.target.closest('.quality-wrap')) menu.hidden = true;
});

// --- settings ------------------------------------------------------------------

let settingsPollTimer = null;
let dirsLoaded = false;

// --- subtitle style (issue #30) ------------------------------------------------
// The shared SUBTITLE_DEFAULT_STYLES setting: size/color/position applied to
// the cast device and mirrored by every client. The server is the single
// source of truth - /status carries it (subtitleStyle), /subtitle-style
// writes it. The tables mirror internal/subtitles/style.go.

const SUB_SIZES = ['tiny', 'small', 'medium', 'large', 'extra-large', 'humongous'];
const SUB_SIZE_LABELS = { tiny: 'Tiny', small: 'Small', medium: 'Medium', large: 'Large', 'extra-large': 'XL', humongous: 'Huge' };
const SUB_COLORS = ['1', '2', '3', '4', '5'];
const SUB_COLOR_SWATCHES = {
  '1': { fg: '#fefefe', edge: '#111111' },
  '2': { fg: '#000000', edge: 'gainsboro' },
  '3': { fg: '#ffffff', edge: '#0b346e' },
  '4': { fg: '#ffffff', edge: '#d0104c' },
  '5': { fg: '#ffff00', edge: '#111111' }
};
const SUB_POSITIONS = ['bottom', 'bottom-overscan', 'top-overscan', 'top'];
const SUB_POS_LABELS = { bottom: 'Bottom', 'bottom-overscan': 'Bottom edge', 'top-overscan': 'Top edge', top: 'Top' };

let subtitleStyle = { size: 'small', position: 'bottom', color: '1' };

// subSeg builds one segmented control; swatches adds the colour chip (fg fill
// with an edge-colour border, mirroring the legacy preview table).
function subSeg(id, values, labels, axis, swatches) {
  const seg = $(id);
  seg.textContent = '';
  for (const v of values) {
    const b = document.createElement('button');
    b.className = 'seg-btn';
    b.type = 'button';
    b.setAttribute('role', 'radio');
    b.dataset.value = v;
    if (swatches) {
      const chip = document.createElement('span');
      chip.className = 'sub-swatch';
      chip.style.background = swatches[v].fg;
      chip.style.borderColor = swatches[v].edge;
      b.appendChild(chip);
    }
    b.appendChild(document.createTextNode(labels[v] || ''));
    b.addEventListener('click', () => setSubtitleStyle(axis, v));
    seg.appendChild(b);
  }
  return seg;
}

// renderSubtitleStyle marks the active buttons; also called by the /status
// poll so a change made on another client shows up here within 2s.
function renderSubtitleStyle(style) {
  if (!style) return;
  subtitleStyle = style;
  const sync = (id, axis) => {
    $(id).querySelectorAll('.seg-btn').forEach((b) =>
      b.classList.toggle('active', b.dataset.value === style[axis]));
  };
  sync('sub-size-seg', 'size');
  sync('sub-color-seg', 'color');
  sync('sub-pos-seg', 'position');
  updateSubSizeLabel(); // keep the player's quick size readout in step (cast)
  applyLocalSubStyle(); // colour/style applies to the local overlay too (issue #30)
}

// setSubtitleStyle writes one axis to the shared setting (the server merges
// the full selection; unchanged axes are no-ops on its side).
function setSubtitleStyle(axis, v) {
  const next = Object.assign({}, subtitleStyle);
  next[axis] = v;
  jget('/subtitle-style?size=' + encodeURIComponent(next.size) +
    '&color=' + encodeURIComponent(next.color) +
    '&position=' + encodeURIComponent(next.position))
    .then((j) => {
      if (j && j.success) renderSubtitleStyle(next);
      else toast('Could not update subtitle style');
    })
    .catch(() => toast('Could not update subtitle style'));
}

// Build the segmented controls once (the sheet is static; only the active
// state changes afterwards).
subSeg('sub-size-seg', SUB_SIZES, SUB_SIZE_LABELS, 'size', null);
subSeg('sub-color-seg', SUB_COLORS, {}, 'color', SUB_COLOR_SWATCHES);
subSeg('sub-pos-seg', SUB_POSITIONS, SUB_POS_LABELS, 'position', null);

function openSettings() {
  closeSheets();
  closeResume();
  $('view-settings').hidden = false;
  document.body.classList.add('no-scroll');
  setDocTitle(); // "Settings · Upcast" while the sheet is up (closeSheets restores)
  saveViewState();
  $('server-addr').textContent = window.location.origin;
  applyTheme(); // sync the segmented control with the current choice
  dirsLoaded = false;
  $('scan-indicator').hidden = true;
  renderRemoteAccess();
  loadDirectories();
  loadHidden();
  loadPairedDevices(); // the revocable registry (live only on the server machine)
  startSettingsPoll();
  // Hydrate the subtitle style, torrents, and the online-subtitles toggle
  // immediately (the poll's first tick is 2s out).
  jget('/status').then((j) => {
    if (!j || !j.success) return;
    if (j.subtitleStyle) renderSubtitleStyle(j.subtitleStyle);
    renderTorrents(j); // issue #42: show/populate the Downloads section
    setOpenSubsToggle(!!j.openSubtitlesEnabled); // issue #113
    setInProgressToggle(!!j.inProgressStreamingEnabled); // issue #43
  }).catch(() => {});
}

// The durable hide list (issue 34) rendered in Settings → Hidden items: one
// row per hidden clip with an Un-hide action. The list is also the local
// hidden-path set that keeps hidden clips out of Continue watching.
async function loadHidden() {
  const list = $('hidden-list');
  list.textContent = '';
  try {
    const j = await jget('/library/hidden');
    if (!j.success) throw new Error('no data');
    const entries = Array.isArray(j.hidden) ? j.hidden : [];
    hiddenPaths = new Set(entries.map((e) => e.path));
    if (!entries.length) {
      list.appendChild(div('muted', 'Nothing hidden yet.'));
      return;
    }
    for (const e of entries) {
      const item = div('dir-item');
      const ico = document.createElement('span');
      ico.className = 'dir-ico';
      ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M12 7c2.76 0 5 2.24 5 5 0 .65-.13 1.26-.36 1.83l2.92 2.92c1.51-1.26 2.7-2.89 3.43-4.75-1.73-4.39-6-7.5-11-7.5-1.4 0-2.74.25-3.98.7l2.16 2.16C10.74 7.13 11.35 7 12 7zM2 4.27l2.28 2.28 2.79 2.79C5.15 10.6 3.66 12.46 2.72 14.5c1.73 4.39 6 7.5 11 7.5 1.52 0 2.98-.29 4.32-.82l2.68 2.68 1.27-1.27L3.27 3 2 4.27zM9.66 11.94l3.4 3.4c-.32.11-.68.16-1.06.16-2.76 0-5-2.24-5-5 0-.38.05-.74.16-1.06z"/></svg>';
      item.appendChild(ico);
      const label = document.createElement('span');
      label.className = 'dir-path';
      label.textContent = e.basename || String(e.path || '').split(/[\/\\]/).pop();
      label.title = e.path || '';
      item.appendChild(label);
      const un = document.createElement('button');
      un.className = 'dir-remove';
      un.setAttribute('aria-label', 'Un-hide ' + (e.basename || e.path));
      un.innerHTML = '<svg viewBox="0 0 24 24"><path d="M13 3a9 9 0 0 0-9 9H1l3.89 3.89.07.14L9 12H6a7 7 0 1 1 7 7v2a9 9 0 0 0 0-18z"/></svg>';
      un.addEventListener('click', () => unhide(e.path));
      item.appendChild(un);
      list.appendChild(item);
    }
  } catch (e) {
    const note = div('muted');
    note.textContent = 'This server build does not expose hidden items.';
    list.appendChild(note);
  }
}

// Un-hide restores a clip: the server clears the hide entry and re-imports
// the file when it still exists and passes the import filter.
async function unhide(path) {
  try {
    const j = await jget('/library/unhide?path=' + encodeURIComponent(path));
    if (!j.success) { toast('Could not un-hide this clip'); return; }
    hiddenPaths.delete(path);
    toast('Un-hidden - it returns on the next scan');
    loadHidden();
  } catch (e) { toast('Un-hide failed: ' + e.message); }
}

// --- torrents (issue #42) ----------------------------------------------------
// The Settings sheet's "Downloads (torrents)" section, shown only when
// /status.torrentsEnabled (the build-tagged, off-by-default engine is compiled
// in AND enabled - a stock/core build never sends the flag, so nothing here
// renders). Paste a magnet or pick a .torrent to POST /torrents/add; the list
// mirrors /status.torrents[] with the same readiness vocabulary as the #43
// display. /torrents/add and /remove are loopback-gated manage ops (the interim
// #41 tier), so they work on the server machine; a remote device sees the list
// but is told to add on the host (a manage key is the planned follow-up).

// jpostForm posts multipart form-data (the /torrents/* routes read r.FormValue
// / multipart, not a JSON body). Bearer is sent when we hold a key so the route
// stays usable once the loopback gate is replaced by the #41 manage tier.
async function jpostForm(path, formData) {
  const headers = {};
  if (authKey) headers['Authorization'] = 'Bearer ' + authKey;
  const r = await fetch(api(path), { method: 'POST', headers, body: formData });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(path + ' → HTTP ' + r.status);
  return j; // logical failures come back as {success:false, reason} with 200
}

// torrentChip maps a torrent's state to the shared .stream-state chip (green
// for playable, orange for working).
function torrentChip(it) {
  if (it.state === 'complete') return { cls: 'ready', label: 'Complete' };
  if (it.state === 'ready' || it.streamable) return { cls: 'ready', label: 'Ready' };
  if (it.state === 'downloading') return { cls: 'buffering', label: 'Downloading' };
  return { cls: 'buffering', label: 'Queued' };
}

// renderTorrents shows/hides the section from /status.torrentsEnabled and
// repaints the list from /status.torrents[]. Called on settings open and on
// every settings poll, so progress/readiness stay live.
function renderTorrents(status) {
  const sec = $('torrents-sec');
  if (!sec) return;
  if (!status || !status.torrentsEnabled) { sec.hidden = true; return; }
  sec.hidden = false;
  // Adding is loopback-gated: on a remote device disable the inputs and say so.
  const local = thisIsLocal();
  $('torrents-gate-note').hidden = local;
  $('torrent-magnet').disabled = !local;
  $('torrent-add-btn').disabled = !local;
  $('torrent-file').disabled = !local;
  $('torrent-file-label').classList.toggle('off', !local);

  const list = $('torrents-list');
  const items = Array.isArray(status.torrents) ? status.torrents : [];
  list.textContent = '';
  if (!items.length) { list.appendChild(div('muted', 'No torrents yet.')); return; }
  for (const it of items) list.appendChild(torrentRow(it));
}

// torrentRow builds one list row: name + state chip + remove, a progress bar,
// and a live meta line (downloaded %, rate, readiness/ETA until playable).
function torrentRow(it) {
  const wrap = div('torrent-item');
  wrap.setAttribute('data-torrent-id', it.id);
  const head = div('torrent-head');
  head.appendChild(div('torrent-name', it.name || (it.error ? 'Unresolved' : 'Resolving…')));
  const chip = torrentChip(it);
  head.appendChild(div('stream-state ' + chip.cls, chip.label));
  const rm = document.createElement('button');
  rm.className = 'dir-remove';
  rm.setAttribute('aria-label', 'Remove ' + (it.name || 'torrent'));
  rm.innerHTML = '<svg viewBox="0 0 24 24"><path d="M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z"/></svg>';
  rm.addEventListener('click', () => removeTorrent(it.id, it.name));
  head.appendChild(rm);
  wrap.appendChild(head);

  const pct = Math.max(0, Math.min(100, num(it.progress, 0)));
  const bar = div('torrent-bar');
  const fill = div('fill', '');
  fill.style.width = pct + '%';
  if (it.state === 'complete') fill.classList.add('done');
  else if (it.streamable || it.state === 'ready') fill.classList.add('ok');
  bar.appendChild(fill);
  wrap.appendChild(bar);

  const bits = [Math.round(pct) + '% downloaded'];
  if (it.state !== 'complete') {
    bits.push(fmtRate(it.rateBps));
    if (!it.streamable && it.readiness > 0) bits.push(Math.round(it.readiness) + '% to playable');
    const eta = it.streamable ? null : (it.etaSeconds > 0 ? fmtEta(it.etaSeconds) : null);
    if (eta) bits.push('playable ' + eta);
  }
  wrap.appendChild(div('torrent-meta', bits.join(' · ')));
  if (it.error) wrap.appendChild(div('torrent-err', it.error));
  return wrap;
}

async function refreshTorrents() {
  try { const j = await jget('/status'); if (j && j.success) renderTorrents(j); }
  catch (e) { /* keep last paint */ }
}

async function addMagnet() {
  const inp = $('torrent-magnet');
  const m = inp.value.trim();
  if (!m) { toast('Paste a magnet link first'); return; }
  if (m.indexOf('magnet:?') !== 0) { toast('That does not look like a magnet link'); return; }
  try {
    const fd = new FormData();
    fd.append('magnet', m);
    const j = await jpostForm('/torrents/add', fd);
    if (!j.success) { toast(j.reason || 'Could not add that magnet'); return; }
    inp.value = '';
    toast('Torrent added - it appears below as it starts');
    refreshTorrents();
  } catch (e) { toast('Add failed: ' + e.message); }
}

async function addTorrentFile(file) {
  if (!file) return;
  try {
    const fd = new FormData();
    fd.append('file', file, file.name || 'upload.torrent');
    const j = await jpostForm('/torrents/add', fd);
    if (!j.success) { toast(j.reason || 'Could not add that file'); return; }
    toast('Torrent added - it appears below as it starts');
    refreshTorrents();
  } catch (e) {
    toast('Add failed: ' + e.message);
  } finally {
    $('torrent-file').value = '';
    $('torrent-file-name').textContent = 'No file chosen';
  }
}

async function removeTorrent(id, name) {
  if (!confirm('Remove this torrent?\n' + (name || id))) return;
  try {
    const fd = new FormData();
    fd.append('id', id);
    const j = await jpostForm('/torrents/remove', fd);
    if (!j.success) { toast(j.reason || 'Could not remove that torrent'); return; }
    toast('Torrent removed');
    refreshTorrents();
  } catch (e) { toast('Remove failed: ' + e.message); }
}

// --- remote access (issue #39) -------------------------------------------------
// The Settings sheet's "Remote access" section: shows whether this device is
// authorized to change folders (localhost always is; a remote device needs a
// key) and lets the user redeem a 6-digit pairing code from the host or
// forget the stored key.

// thisIsLocal: the PWA opened on the server host (or via a file/server
// URL with no hostname) is localhost - full access, no key needed.
function thisIsLocal() {
  const host = window.location.hostname || '';
  return host === '' || host === 'localhost' || host === '127.0.0.1' || host === '::1';
}

function renderRemoteAccess() {
  const local = thisIsLocal();
  const status = $('remote-access-status');
  if (!status) return;
  if (local) {
    status.textContent = 'This device runs on the server host - full access.';
  } else if (authKey) {
    status.textContent = 'Authorized to change folders (key from the host).';
  } else {
    status.textContent = 'Read & control only - enter a pairing code to change folders.';
  }
  $('pair-code-row').hidden = local || !!authKey;
  $('pair-code-note').hidden = local;
  $('clear-key-btn').hidden = local || !authKey;
}

async function redeemPairCode() {
  const inp = $('pair-code-input');
  const code = inp.value.trim();
  if (!/^\d{6}$/.test(code)) { toast('Enter the 6-digit code shown on the host'); return; }
  try {
    const j = await jget('/redeem-code?code=' + encodeURIComponent(code));
    if (!j.success || !j.key) {
      inp.value = '';
      toast('That code was not accepted - check it and try again');
      return;
    }
    authKey = j.key;
    localStorage.setItem(LS_KEY, authKey);
    inp.value = '';
    toast('Authorized - you can now change folders');
    renderRemoteAccess();
    loadDirectories(); // the folder list is now visible again
  } catch (e) {
    toast('Redeem failed: ' + e.message);
  }
}

function forgetAuthKey() {
  authKey = '';
  localStorage.removeItem(LS_KEY);
  renderRemoteAccess();
  toast('Access key forgotten - read & control only');
}

// authDeniedToast: the shared 401/403 handling for folder mutations - the
// gate refused the call, so surface the pairing-code path and keep read/
// control working.
function authDeniedToast(e, action) {
  toast('Not authorized - enter a pairing code from the host\'s settings to ' + action);
  renderRemoteAccess();
}

function startSettingsPoll() {
  stopSettingsPoll();
  settingsPollTimer = setInterval(async () => {
    try {
      const j = await jget('/status');
      if (!j.success) return;
      // Cross-client convergence: a style changed elsewhere shows up here.
      if (j.subtitleStyle) renderSubtitleStyle(j.subtitleStyle);
      // A desktop UI may connect/disconnect while the sheet is open -
      // re-sync the /edit-folders button from the fresh snapshot.
      syncEditFoldersBtn(j.desktopConnected);
      if (j.isScanning) {
        $('scan-indicator').hidden = false;
        const sp = j.scanProgress || {};
        $('scan-label').textContent = 'Scanning… ' + (sp.totalMediaFiles || 0) + ' files';
      } else {
        $('scan-indicator').hidden = true;
        if (dirsLoaded === 'pending-rescan') { dirsLoaded = false; loadDirectories(); }
      }
      lastSettingsStatus = j;
      renderUPnP(j);
      renderTorrents(j); // issue #42: keep the Downloads list + readiness live
      // Cross-client convergence for the online-subtitles opt-in (issue #113):
      // a change made elsewhere (or via env/settings) shows up here.
      setOpenSubsToggle(!!j.openSubtitlesEnabled);
      // Same convergence for the in-progress streaming opt-in (issue #43).
      setInProgressToggle(!!j.inProgressStreamingEnabled);
    } catch (e) { /* keep last state */ }
  }, 2000);
}
function stopSettingsPoll() {
  if (settingsPollTimer) { clearInterval(settingsPollTimer); settingsPollTimer = null; }
}

// --- remote access (UPnP, issue #48) ------------------------------------------
// The Settings row reads the polled /status: the toggle mirrors the persisted
// UPNP_ENABLED setting (applies at server start), the state line surfaces the
// mapped public URL or the cgnat / no-igd reason.
//
// Named renderUPnP (issue #113): it used to be a second top-level
// renderRemoteAccess, which in a classic script shadowed the #39 no-arg
// renderRemoteAccess above - so openSettings()'s renderRemoteAccess() call
// landed here with j undefined and threw, aborting the rest of openSettings
// (directory list, paired devices, the /status settings poll, and the
// subtitle/online-subtitles hydrate). The distinct name resolves the collision.
function renderUPnP(j) {
  const on = !!j.remoteAccessState;
  setUPnPToggle(on);
  const st = $('upnp-state');
  if (!on) { st.textContent = 'Off.'; return; }
  switch (j.remoteAccessState) {
    case 'mapped':
      st.innerHTML = '';
      st.appendChild(div('', 'Public link: '));
      const link = document.createElement('a');
      link.href = j.publicUrl || '#';
      link.target = '_blank';
      link.rel = 'noopener';
      link.className = 'ra-link';
      link.textContent = j.publicUrl || '-';
      link.title = 'Copy public link';
      link.addEventListener('click', (e) => { e.preventDefault(); copyText(j.publicUrl); });
      st.appendChild(link);
      break;
    case 'cgnat':
      st.textContent = 'Mapped, but not publicly reachable - ' + (j.remoteAccessReason || 'the router reports a private external address.');
      break;
    case 'no-igd':
      st.textContent = j.remoteAccessReason || 'No UPnP router found.';
      break;
    case 'error':
      st.textContent = j.remoteAccessReason || 'Port mapping failed.';
      break;
    default:
      st.textContent = 'Contacting the router…';
  }
}

function setUPnPToggle(on) {
  const b = $('upnp-toggle');
  b.classList.toggle('on', on);
  b.setAttribute('aria-checked', String(on));
  b.textContent = on ? 'On' : 'Off';
}

async function setUPnP(on) {
  setUPnPToggle(on);
  try {
    const j = await jget('/set-settings?key=UPNP_ENABLED&value=' + (on ? 'true' : 'false'));
    if (j.success) {
      toast(on ? 'UPnP enabled - restart the server to apply' : 'UPnP disabled - restart the server to apply');
      renderUPnP(lastSettingsStatus || {});
    } else {
      setUPnPToggle(!on);
      toast('Could not save the setting');
    }
  } catch (e) {
    setUPnPToggle(!on);
    toast('Could not reach the server');
  }
}

let lastSettingsStatus = null; // most recent /status seen by the settings poll

function copyText(text) {
  if (!text) return;
  // http:// over the LAN is not a secure context - navigator.clipboard may
  // be unavailable; fall back to a hidden textarea + execCommand.
  const done = () => toast('Public link copied');
  if (navigator.clipboard && window.isSecureContext) {
    navigator.clipboard.writeText(text).then(done).catch(() => fallbackCopy(text, done));
  } else {
    fallbackCopy(text, done);
  }
}
function fallbackCopy(text, done) {
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  ta.select();
  try { document.execCommand('copy'); done(); } catch (e) { /* no clipboard */ }
  document.body.removeChild(ta);
}

$('upnp-toggle').addEventListener('click', () => {
  setUPnP(!$('upnp-toggle').classList.contains('on'));
});

// --- online subtitles (OpenSubtitles, issue #113) -----------------------------
// The Subtitles-section toggle opts in to fetching subtitles from OpenSubtitles
// for files that carry no embedded/sidecar track of their own. It writes
// OPEN_SUBTITLES_ONLINE_ENABLED through /set-settings (TierManage: works from
// the host/loopback; a remote device needs a manage access key) and mirrors the
// live j.openSubtitlesEnabled the /status poll reports. Off by default - the
// server makes no outbound subtitle request until the user turns this on, and
// the change takes effect immediately (no restart).
function setOpenSubsToggle(on) {
  const b = $('opensubs-toggle');
  if (!b) return;
  b.classList.toggle('on', on);
  b.setAttribute('aria-checked', String(on));
  b.textContent = on ? 'On' : 'Off';
  const note = $('opensubs-note');
  if (note) {
    note.textContent = on
      ? 'On - files with no subtitles of their own are looked up on OpenSubtitles.'
      : 'Off - only subtitles embedded in the file or sitting beside it are offered.';
  }
}

async function setOpenSubs(on) {
  setOpenSubsToggle(on);
  try {
    const j = await jget('/set-settings?key=OPEN_SUBTITLES_ONLINE_ENABLED&value=' + (on ? 'true' : 'false'));
    if (j && j.success) {
      toast(on ? 'Online subtitles enabled' : 'Online subtitles disabled');
    } else {
      setOpenSubsToggle(!on);
      toast('Could not save the setting');
    }
  } catch (e) {
    setOpenSubsToggle(!on);
    toast(isAuthDenied(e) ? 'A host access key is needed to change this from here' : 'Could not reach the server');
  }
}

$('opensubs-toggle').addEventListener('click', () => {
  setOpenSubs(!$('opensubs-toggle').classList.contains('on'));
});

// --- in-progress downloads (issue #43) ----------------------------------------
// The Library-section toggle opts in to surfacing sequential in-progress
// downloads as playable before they finish. It writes STREAM_IN_PROGRESS_ENABLED
// through /set-settings (TierManage: works from the host/loopback; a remote
// device needs a manage access key) and mirrors the live
// j.inProgressStreamingEnabled the /status poll reports. Off by default - a
// partial download stays out of the library until it completes. The scanner
// reads the setting per scan, so the change applies on the next (auto or manual)
// rescan.
function setInProgressToggle(on) {
  const b = $('inprogress-toggle');
  if (!b) return;
  b.classList.toggle('on', on);
  b.setAttribute('aria-checked', String(on));
  b.textContent = on ? 'On' : 'Off';
  const note = $('inprogress-note');
  if (note) {
    note.textContent = on
      ? 'On - a sequential download is offered as playable once enough has arrived to play without stalling.'
      : 'Off - a download appears in your library only once it finishes.';
  }
}

async function setInProgress(on) {
  setInProgressToggle(on);
  try {
    const j = await jget('/set-settings?key=STREAM_IN_PROGRESS_ENABLED&value=' + (on ? 'true' : 'false'));
    if (j && j.success) {
      toast(on ? 'In-progress downloads enabled - rescan to apply' : 'In-progress downloads disabled');
    } else {
      setInProgressToggle(!on);
      toast('Could not save the setting');
    }
  } catch (e) {
    setInProgressToggle(!on);
    toast(isAuthDenied(e) ? 'A host access key is needed to change this from here' : 'Could not reach the server');
  }
}

$('inprogress-toggle').addEventListener('click', () => {
  setInProgress(!$('inprogress-toggle').classList.contains('on'));
});

// Seconds → whole minutes for display (0 = no minimum).
function minsFromSec(sec) { return sec > 0 ? Math.round(sec / 60) : 0; }

async function loadDirectories() {
  const list = $('dirs-list');
  list.textContent = '';
  try {
    const j = await jget('/directories');
    if (!j.success) throw new Error('no data');
    // Newer servers return folders:[{path, minDuration}]; fall back to the
    // plain directories:[] string list (no per-folder minimum then).
    const folders = Array.isArray(j.folders) && j.folders.length
      ? j.folders
      : (j.directories || []).map((d) => (typeof d === 'string' ? { path: d, minDuration: -1 } : d));
    $('dir-add-row').hidden = false;
    $('dir-add-hint').hidden = false;
    // Hidden when no desktop UI is attached (see syncEditFoldersBtn);
    // lastStatus is the global poller's freshest /status snapshot.
    syncEditFoldersBtn(lastStatus && lastStatus.desktopConnected);
    if (!folders.length) {
      list.appendChild(div('muted', 'No folders configured yet.'));
      dirsLoaded = true;
      return;
    }
    for (const d of folders) {
      const p = d.path || d.directory || JSON.stringify(d);
      const item = div('dir-item');
      const ico = document.createElement('span');
      ico.className = 'dir-ico';
      ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M10 4H4c-1.1 0-1.99.9-1.99 2L2 18c0 1.1.9 2 2 2h16c1.1 0 2-.9 2-2V8c0-1.1-.9-2-2-2h-8l-2-2z"/></svg>';
      item.appendChild(ico);
      const label = document.createElement('span');
      label.className = 'dir-path';
      label.textContent = p;
      item.appendChild(label);
      // Per-folder minimum length (minutes), editable. minDuration < 0 means
      // the server does not expose it (older build) - skip the editor then.
      if (typeof d.minDuration === 'number' && d.minDuration >= 0) {
        const min = document.createElement('input');
        min.className = 'min-input';
        min.type = 'number';
        min.min = '0';
        min.step = '1';
        min.value = String(minsFromSec(d.minDuration));
        min.setAttribute('aria-label', 'Minimum length in minutes for ' + p);
        min.title = 'Minimum video length in minutes (0 = no minimum)';
        const commit = () => setFolderMinDuration(p, min.value);
        min.addEventListener('change', commit);
        min.addEventListener('keydown', (e) => { if (e.key === 'Enter') { min.blur(); } });
        item.appendChild(min);
        item.appendChild(div('dir-min-unit', 'min'));
      }
      const rm = document.createElement('button');
      rm.className = 'dir-remove';
      rm.setAttribute('aria-label', 'Remove folder');
      rm.innerHTML = '<svg viewBox="0 0 24 24"><path d="M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z"/></svg>';
      rm.addEventListener('click', () => removeDirectory(p));
      item.appendChild(rm);
      list.appendChild(item);
    }
    dirsLoaded = true;
  } catch (e) {
    // The gate refused the folder list (remote without a key) - tell the
    // user how to get one rather than misreading it as an old server.
    if (isAuthDenied(e)) {
      authDeniedToast(e, 'view or change folders');
      const note = div('muted');
      note.textContent = 'Not authorized - enter a pairing code from the host\'s settings to view or change folders.';
      list.appendChild(note);
      dirsLoaded = true;
      return;
    }
    // Older server builds don't have /directories - fall back gracefully.
    $('dir-add-row').hidden = true;
    $('dir-add-hint').hidden = true;
    $('edit-folders-btn').hidden = true;
    const note = div('muted');
    note.textContent = 'This server build does not expose watched folders. Manage them from the server\'s desktop settings.';
    list.appendChild(note);
    dirsLoaded = true;
  }
}

async function addDirectory() {
  const inp = $('dir-add-input');
  const p = inp.value.trim();
  if (!p) { toast('Enter a folder path to add'); return; }
  // Minimum length: minutes → seconds. Blank/≤0 = no minimum (0).
  const mins = parseInt($('dir-add-min').value, 10);
  const minDuration = Number.isFinite(mins) && mins > 0 ? mins * 60 : 0;
  try {
    const j = await jget('/directories/add?path=' + encodeURIComponent(p) + '&minDuration=' + minDuration);
    if (j.success) { inp.value = ''; toast('Folder added - rescan to index it'); loadDirectories(); }
    else toast('Could not add that folder');
  } catch (e) {
    if (isAuthDenied(e)) { authDeniedToast(e, 'add folders'); return; }
    toast('Add failed: ' + e.message);
  }
}
async function removeDirectory(p) {
  if (!confirm('Stop watching this folder?\n' + p)) return;
  try {
    const j = await jget('/directories/remove?path=' + encodeURIComponent(p));
    if (j.success) { toast('Folder removed'); loadDirectories(); }
    else toast('Could not remove that folder');
  } catch (e) {
    if (isAuthDenied(e)) { authDeniedToast(e, 'remove folders'); return; }
    toast('Remove failed: ' + e.message);
  }
}
// Updates a watched folder's minimum length (minutes → seconds) without a
// remove/re-add. Blank/≤0 = no minimum.
async function setFolderMinDuration(p, minutesStr) {
  const mins = parseInt(minutesStr, 10);
  const minDuration = Number.isFinite(mins) && mins > 0 ? mins * 60 : 0;
  try {
    const j = await jget('/directories/set-min-duration?path=' + encodeURIComponent(p) + '&minDuration=' + minDuration);
    if (j.success) { toast(minDuration ? 'Minimum length set to ' + Math.round(minDuration / 60) + ' min' : 'Minimum length cleared'); loadDirectories(); }
    else toast('Could not update the minimum length');
  } catch (e) {
    if (isAuthDenied(e)) { authDeniedToast(e, 'change folder lengths'); return; }
    toast('Update failed: ' + e.message);
  }
}
// Opens the directory editor ON the desktop; queues 10s then fails when no
// computer is online ("no computers" case).
async function editFoldersOnServer() {
  toast('Opening the folder editor on the server…');
  try {
    const j = await jget('/edit-folders');
    if (!j.success) toast('No server is available to edit folders right now.');
  } catch (e) {
    if (isAuthDenied(e)) { authDeniedToast(e, 'edit folders on the host'); return; }
    toast('Could not reach the server.');
  }
}

// The "Edit folders on the server" button pops the folder editor on a
// CONNECTED desktop UI; with no UI attached (the standalone, phone-only
// premise of this PWA) /edit-folders has nothing to open, so the button is
// hidden instead of advertising a desktop dependency. The server publishes
// desktopConnected on /status (polled every 2s while settings is open);
// servers without the field keep the button visible exactly as before.
function syncEditFoldersBtn(connected) {
  $('edit-folders-btn').hidden = connected === false;
}

// --- folder browse (refs #36) --------------------------------------------------
// Server-side folder picker: GET /browse lists the server machine's
// subdirectories (loopback-only T2 route), the modal drills in on tap and
// "Use this folder" feeds the current directory into the existing
// addDirectory() → /directories/add contract (the #18 minDuration seconds
// value rides along from the modal's minutes input).

// browseCtx holds the open picker's state: cwd/parent/home/sep from the last
// /browse response, and the already-watched roots for the "watching" badges.
let browseCtx = null;

// joinBrowsePath appends a (separator-suffixed) entry name to a directory
// using the SERVER's path separator - never a hardcoded "/" - so Windows
// drive paths ("C:\") build correctly.
function joinBrowsePath(dir, name, sep) {
  if (!dir) return name;
  if (dir === '/' || /^[A-Za-z]:[\\/]$/.test(dir)) return dir + name; // fs/drive root
  return dir.replace(/[\\/]$/, '') + sep + name;
}

// openBrowse opens the picker at path ("" = home). On first open it carries
// the add-row minimum-length value over and loads the watched roots for
// badges (best-effort - an unreadable /directories just means no badges).
async function openBrowse(path) {
  $('browse-modal').hidden = false;
  if (!browseCtx) {
    $('browse-min').value = $('dir-add-min').value;
    const watched = new Set();
    try {
      const d = await jget('/directories');
      for (const f of (d.folders || d.directories || [])) watched.add(f.path || f);
    } catch (e) { /* badge cross-ref is optional */ }
    browseCtx = { cwd: '', parent: '', home: '', sep: '/', watched };
  }
  await loadBrowse(path);
}

function closeBrowse() {
  $('browse-modal').hidden = true;
}

// loadBrowse fetches one directory level and paints it. Empty path asks the
// server for the user's home directory.
async function loadBrowse(path) {
  const list = $('browse-list');
  list.textContent = '';
  list.appendChild(div('muted', 'Loading…'));
  try {
    const j = await jget(path ? '/browse?path=' + encodeURIComponent(path) : '/browse');
    renderBrowse(j);
  } catch (e) {
    // HTTP 403 = the loopback-only T2 gate (refs #36): remote clients can't
    // browse - fall back to the manual path box.
    const msg = String(e.message || '').includes('403')
      ? 'Browsing is only available on the server machine - type the path above instead.'
      : 'Could not read that folder: ' + e.message;
    list.textContent = '';
    list.appendChild(div('muted', msg));
  }
}

// renderBrowse paints one /browse response: breadcrumb, drive chips and the
// folder rows (drill-in on tap, already-watched badge, hidden filter).
function renderBrowse(j) {
  browseCtx.cwd = j.path;
  browseCtx.parent = j.parent;
  browseCtx.home = j.home;
  browseCtx.sep = j.sep || '/';
  $('browse-path').textContent = j.path;
  $('browse-path').title = j.path;
  renderBrowseDrives(j.drives);
  const list = $('browse-list');
  list.textContent = '';
  if (j.error) list.appendChild(div('muted', "Can't read this folder."));
  const showHidden = $('browse-hidden-chk').checked;
  let rows = (j.entries || []).filter((e) => e.isDirectory);
  if (!rows.length) list.appendChild(div('muted', 'No subfolders here.'));
  for (const e of rows) {
    if (e.isHidden && !showHidden) continue;
    const child = joinBrowsePath(j.path, e.name, browseCtx.sep);
    const row = div('browse-row' + (e.isHidden ? ' hidden-row' : ''));
    row.setAttribute('role', 'option');
    const ico = document.createElement('span');
    ico.className = 'browse-ico';
    ico.innerHTML = '<svg viewBox="0 0 24 24"><path d="M10 4H4c-1.1 0-1.99.9-1.99 2L2 18c0 1.1.9 2 2 2h16c1.1 0 2-.9 2-2V8c0-1.1-.9-2-2-2h-8l-2-2z"/></svg>';
    row.appendChild(ico);
    row.appendChild(div('browse-name', e.name.replace(/[\\/]$/, '')));
    // Watched roots are stored without a trailing separator; entry names
    // carry one - compare the cleaned form for the badge.
    if (browseCtx.watched.has(child.replace(/[\\/]$/, ''))) row.appendChild(div('browse-badge', 'watching'));
    row.addEventListener('click', () => loadBrowse(child));
    list.appendChild(row);
  }
}

// renderBrowseDrives paints the mounted-drive chips (from lsblk / /Volumes /
// drive letters via fs.GetDriveList) as jump shortcuts.
function renderBrowseDrives(drives) {
  const wrap = $('browse-drives');
  wrap.textContent = '';
  const chips = [];
  for (const d of (drives || [])) {
    for (const m of (d.mountpoints || [])) chips.push({ path: m.path, label: d.label || m.path });
  }
  if (!chips.length) { wrap.hidden = true; return; }
  wrap.hidden = false;
  for (const chip of chips) {
    const b = document.createElement('button');
    b.className = 'browse-chip';
    b.textContent = chip.label;
    b.setAttribute('aria-label', 'Go to ' + chip.path);
    b.addEventListener('click', () => loadBrowse(chip.path));
    wrap.appendChild(b);
  }
}

// confirmBrowse: "Use this folder" - feed the current directory (and the
// modal's minimum length, minutes → handled by addDirectory) into the
// existing add flow.
function confirmBrowse() {
  if (!browseCtx || !browseCtx.cwd) return;
  $('dir-add-input').value = browseCtx.cwd;
  $('dir-add-min').value = $('browse-min').value;
  closeBrowse();
  addDirectory();
}

$('dir-browse-btn').addEventListener('click', () => openBrowse(''));
$('browse-up').addEventListener('click', () => {
  if (browseCtx && browseCtx.parent && browseCtx.parent !== browseCtx.cwd) loadBrowse(browseCtx.parent);
});
$('browse-home').addEventListener('click', () => { if (browseCtx) loadBrowse(browseCtx.home); });
$('browse-downloads').addEventListener('click', () => {
  if (browseCtx && browseCtx.home) loadBrowse(joinBrowsePath(browseCtx.home, 'Downloads', browseCtx.sep));
});
$('browse-hidden-chk').addEventListener('change', () => { if (browseCtx) loadBrowse(browseCtx.cwd); });
$('browse-use').addEventListener('click', confirmBrowse);
$('browse-cancel').addEventListener('click', closeBrowse);
$('browse-modal').addEventListener('click', (e) => {
  if (e.target === $('browse-modal') || e.target.classList.contains('modal-scrim')) closeBrowse();
});

$('dir-add-btn').addEventListener('click', addDirectory);
$('dir-add-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') addDirectory(); });
$('edit-folders-btn').addEventListener('click', editFoldersOnServer);
// Torrents (issue #42): add a magnet / pick a .torrent, mirror /status.torrents[].
$('torrent-add-btn').addEventListener('click', addMagnet);
$('torrent-magnet').addEventListener('keydown', (e) => { if (e.key === 'Enter') addMagnet(); });
$('torrent-file').addEventListener('change', (e) => {
  const f = e.target.files && e.target.files[0];
  $('torrent-file-name').textContent = f ? f.name : 'No file chosen';
  addTorrentFile(f);
});
$('pair-code-btn').addEventListener('click', redeemPairCode);
$('pair-code-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') redeemPairCode(); });
$('clear-key-btn').addEventListener('click', forgetAuthKey);

$('settings-btn').addEventListener('click', openSettings);
$('settings-close').addEventListener('click', closeSheets);
$('view-settings').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeSheets();
});
$('empty-settings').addEventListener('click', openSettings);

// --- QR pairing (scan-to-connect + paired-devices registry) ------------------

// Scan a pairing code: native camera + BarcodeDetector, manual fallback.
$('scan-btn').addEventListener('click', () => {
  if (!window.isSecureContext) {
    // The common case: the PWA is served over plain http://<LAN-IP>, where
    // getUserMedia is blocked - the native camera is the reliable path.
    toast('Camera scanning needs HTTPS or localhost - use your phone\'s camera app to scan');
  }
  openScanSheet();
});
$('scan-close').addEventListener('click', closeScanSheet);
$('scan-sheet').addEventListener('click', (e) => {
  if (e.target.classList.contains('sheet-scrim')) closeScanSheet();
});
$('scan-go').addEventListener('click', handlePairInput);
$('scan-input').addEventListener('keydown', (e) => { if (e.key === 'Enter') handlePairInput(); });

// Paired devices (the server's revocable registry; loopback-gated, so this
// pane is only live when the page is opened on the server machine).
async function loadPairedDevices() {
  const list = $('paired-list');
  list.textContent = '';
  let j;
  try {
    j = await jget('/paired-devices');
  } catch (e) {
    list.appendChild(div('muted', 'Open Settings on the server machine to manage paired devices.'));
    return;
  }
  if (!j.success || !Array.isArray(j.devices)) {
    list.appendChild(div('muted', 'Open Settings on the server machine to manage paired devices.'));
    return;
  }
  if (!j.devices.length) {
    list.appendChild(div('muted', 'No paired devices yet.'));
    return;
  }
  for (const d of j.devices) {
    const row = div('pair-dev-row');
    const main = div('dev-main');
    main.appendChild(div('dev-name', d.name + (d.revoked ? ' (revoked)' : '')));
    const sub = (d.platform || 'device') + ' · ' + (d.pairedAt ? new Date(d.pairedAt).toLocaleDateString() : '');
    main.appendChild(div('dev-sub', sub));
    row.appendChild(main);
    if (!d.revoked) {
      const b = document.createElement('button');
      b.className = 'dir-remove';
      b.setAttribute('aria-label', 'Revoke ' + d.name);
      b.title = 'Revoke';
      b.innerHTML = '<svg viewBox="0 0 24 24"><path d="M6 19c0 1.1.9 2 2 2h8c1.1 0 2-.9 2-2V7H6v12zM19 4h-3.5l-1-1h-5l-1 1H5v2h14V4z"/></svg>';
      b.addEventListener('click', async () => {
        if (!confirm('Revoke ' + d.name + '? It will no longer be able to pair through the server\'s QR codes.')) return;
        try {
          const jj = await jpost('/paired-devices/revoke', { deviceId: d.deviceId });
          if (jj.success) { toast('Device revoked'); loadPairedDevices(); }
          else toast('Revoke failed');
        } catch (e) { toast('Revoke failed: ' + e.message); }
      });
      row.appendChild(b);
    }
    list.appendChild(row);
  }
}
// (loadPairedDevices is invoked from openSettings below.)

// Theme controls: the app-bar button cycles Auto → Light → Dark; the Settings
// segmented control sets a specific mode.
$('theme-btn').addEventListener('click', cycleTheme);
document.querySelectorAll('#theme-seg .seg-btn').forEach((b) =>
  b.addEventListener('click', () => setTheme(b.dataset.themeChoice)));

$('rescan-btn').addEventListener('click', async () => {
  try {
    const j = await jget('/rescan');
    if (j.success) {
      $('scan-indicator').hidden = false;
      $('scan-label').textContent = 'Scanning…';
      dirsLoaded = 'pending-rescan';
    } else {
      toast('Rescan failed');
    }
  } catch (e) {
    toast('Rescan failed: ' + e.message);
  }
});

// Actually unpair on the server before discarding the local id, so the old
// device + its change journal don't leak server-side.
$('unpair-btn').addEventListener('click', async () => {
  if (!confirm('Forget this browser on the server and start over?')) return;
  try { await jget('/unpair'); } catch (e) { /* best effort */ }
  localStorage.removeItem(LS_ID);
  for (let i = localStorage.length - 1; i >= 0; i--) {
    const k = localStorage.key(i);
    if (k && k.indexOf(LS_RESUME) === 0) localStorage.removeItem(k);
  }
  deviceId = (crypto.randomUUID && crypto.randomUUID()) || 'pwa-' + Date.now() + '-' + Math.floor(Math.random() * 1e9);
  localStorage.setItem(LS_ID, deviceId);
  clearViewState(); // a fresh start must not restore the pre-reset view
  closeSheets();
  stopStatusPoll();
  playerCtx = null;
  currentDevice = '';
  updateNowPlaying(null);
  try {
    await ensurePaired();
    await loadLibrary();
    openDeltaStream(); // live deltas after a fresh pair
    armStatusPoll(POLL_GLOBAL);
    pollStatus();
    toast('Reset complete - paired fresh');
  } catch (e) {
    toast('Reset failed: ' + e.message);
  }
});

// --- header cast button ---------------------------------------------------------

$('cast-btn').addEventListener('click', () => {
  pendingCast = null; // just open the picker (join-only if one is tapped)
  showDevices();
});
// In-player cast/device button (issue #109): arm the current item + live
// position, then open the picker so the pick hands off seamlessly (TV or back
// to "This device").
$('player-cast-btn').addEventListener('click', openTransportDevices);
// App-bar back arrow (shown on the series view) returns to the library.
$('nav-back').addEventListener('click', () => {
  seriesKey = null;
  currentSeriesGroup = null;
  showView('library');
  syncRoute(); // address bar drops the #/series entry (issue #106)
});
// Watch All (series): first-unwatched of the whole series, server auto-advances.
$('watch-all').addEventListener('click', () => {
  if (currentSeriesGroup) watchAll(currentSeriesGroup, null);
});
$('shuffle-all').addEventListener('click', () => {
  if (currentSeriesGroup) startShuffle(currentSeriesGroup);
});

// --- view switching -------------------------------------------------------------

function showView(view) {
  $('view-library').hidden = view !== 'library';
  $('view-series').hidden = view !== 'series';
  $('view-player').hidden = view !== 'player';
  const noScroll = document.body.classList.contains('no-scroll');
  document.body.className = 'state-' + view + (noScroll ? ' no-scroll' : '');
  // App-bar title + back arrow: series name (with back) on the series view,
  // "My Library" elsewhere.
  if (view === 'series') {
    $('topbar-title').textContent = seriesKey || '';
    $('nav-back').hidden = false;
  } else {
    stopSeriesSlideshow(); // leaving the series view: stop the hero slideshow
    $('topbar-title').textContent = 'My Library';
    $('nav-back').hidden = true;
  }
  // keep the mini-player visibility consistent with the new view
  updateNowPlaying(lastStatus);
  setDocTitle(); // browser tab title tracks the active screen
  saveViewState();
}

// setDocTitle: keep the browser tab (document.title) reflecting the active
// screen. Derived from the live view state (like currentViewState) so a single
// call from any transition - showView, the sheet openers, setLibTab / search,
// syncRoute and the F5 view-restore - always lands the right title. "Upcast"
// stays the suffix; the "·" middot separator matches setNowText's now-playing
// style (no em/en dash anywhere).
function setDocTitle() {
  const app = 'Upcast';
  let title = 'My Library · ' + app; // library / home (matches the "My Library" topbar)
  if ($('view-settings').hidden === false) {
    title = 'Settings · ' + app;
  } else if ($('view-devices').hidden === false) {
    title = 'Choose a TV · ' + app;
  } else if ($('view-player').hidden === false && playerCtx) {
    // Now playing: the series plus a compact SxxEyy for an episode (the same
    // source setNowText uses), else the plain title / filename stem.
    const path = playerCtx.path;
    const info = findEpisode(path);
    let label = info ? info.g.series : (playerCtx.title || stem(path));
    if (info) {
      const s = num(info.e.season, 0);
      const ep = (info.e.epNums && info.e.epNums.length) ? num(info.e.epNums[0], 0) : 0;
      if (s && ep) label += ' S' + pad2(s) + 'E' + pad2(ep);
    }
    title = label + ' · ' + app;
  } else if ($('view-series').hidden === false && seriesKey) {
    title = seriesKey + ' · ' + app;
  } else if ($('searchbar').hidden === false) {
    const q = searchQuery.trim();
    title = (q ? 'Search: ' + q : 'Search') + ' · ' + app;
  } else if (libView === 'recent') {
    title = 'Recent Downloads · ' + app;
  }
  document.title = title;
}

// --- toast ----------------------------------------------------------------------

let toastTimer = null;
function toast(msg) {
  const el = $('toast');
  el.textContent = msg;
  el.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.hidden = true; }, 4000);
}

// --- Help & feedback: diagnostics report + GitHub issue (issue #108) ---------
// Replaces the dead legacy Videostream "report a bug" mailto flow. The server's
// /diagnostics endpoint (TierRead, redacted - no keys/tokens) returns a single
// self-contained text bundle; here we let the user download it, copy it, or open
// a pre-filled upcast GitHub issue with the environment section populated.

const REPORT_REPO = 'https://github.com/DigitalCyberSoft/upcast';

async function fetchDiagnostics() {
  const headers = {};
  if (authKey) headers['Authorization'] = 'Bearer ' + authKey; // harmless for TierRead
  const r = await fetch('/diagnostics', { headers });
  if (!r.ok) throw new Error('HTTP ' + r.status);
  const server = await r.text();
  // Fold in the PWA-side debug ring (issue #108/#106): the server bundle can't
  // see the client's cast / status-poll / transport / hls trace, so append it
  // here. It rides in the downloaded/copied report only - openIssue trims at
  // "== Recent errors ==", so the URL-embedded environment block is unaffected.
  return server + '\n\n== Client log (PWA, issue #106/#108) ==\n' +
    'debug=' + (DEBUG ? 'on' : 'off') + '  ua=' + navigator.userAgent + '\n' +
    clientLogText() + '\n';
}

function diagFilename() {
  const d = new Date();
  const p = (n) => String(n).padStart(2, '0');
  return 'upcast-diagnostics-' + d.getFullYear() + p(d.getMonth() + 1) + p(d.getDate()) +
    '-' + p(d.getHours()) + p(d.getMinutes()) + p(d.getSeconds()) + '.txt';
}

function diagNote(msg) {
  const note = $('diag-note');
  if (!note) return;
  if (!msg) { note.hidden = true; note.textContent = ''; return; }
  note.hidden = false;
  note.textContent = msg;
}

// Download the report as a file (a served PWA in a real browser - a normal
// <a download> + object URL works here, unlike inside a sandboxed artifact).
async function downloadDiagnostics() {
  diagNote('Building report…');
  try {
    const text = await fetchDiagnostics();
    const blob = new Blob([text], { type: 'text/plain;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = diagFilename();
    document.body.appendChild(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    diagNote('');
    toast('Diagnostics downloaded');
  } catch (e) {
    diagNote('Could not fetch diagnostics: ' + e.message);
    toast('Diagnostics unavailable: ' + e.message);
  }
}

async function copyDiagnostics() {
  diagNote('Building report…');
  try {
    const text = await fetchDiagnostics();
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      diagNote('');
      toast('Diagnostics copied to clipboard');
    } else {
      // No clipboard API (insecure context): fall back to a download.
      diagNote('Clipboard unavailable - downloading the report instead.');
      await downloadDiagnostics();
    }
  } catch (e) {
    diagNote('Could not fetch diagnostics: ' + e.message);
    toast('Diagnostics unavailable: ' + e.message);
  }
}

// Keep the header sections for the URL-embedded environment block; the large log
// tail / recent errors stay in the downloadable attachment only.
function trimEnvForIssue(text) {
  if (!text) return '(diagnostics unavailable - attach the downloaded report instead)';
  let env = text;
  const cut = env.indexOf('\n== Recent errors ==');
  if (cut > 0) env = env.slice(0, cut);
  env = env.trim();
  if (env.length > 3500) env = env.slice(0, 3500) + '\n… (truncated - attach the full report)';
  return env;
}

async function openIssue() {
  let env;
  try {
    env = trimEnvForIssue(await fetchDiagnostics());
  } catch (e) {
    env = '(diagnostics unavailable: ' + e.message + ')';
  }
  const body = [
    '### What happened', '', '<!-- Describe the problem. -->', '',
    '### Steps to reproduce', '', '1. ', '2. ', '',
    '### Environment', '', '```', env, '```', '',
    '<!-- Tip: attach the full report from Settings → Help & feedback → Download diagnostics. It redacts keys and tokens. -->',
  ].join('\n');
  const url = REPORT_REPO + '/issues/new?title=' + encodeURIComponent('[report] ') +
    '&body=' + encodeURIComponent(body);
  window.open(url, '_blank', 'noopener');
}

$('diag-download').addEventListener('click', downloadDiagnostics);
$('diag-copy').addEventListener('click', copyDiagnostics);
$('report-issue').addEventListener('click', openIssue);

// --- service worker (installability) --------------------------------------------

function registerSW() {
  if (!('serviceWorker' in navigator)) return;
  window.addEventListener('load', () => {
    navigator.serviceWorker.register('sw.js').then((reg) => {
      // Prompt on update (issue #103): when a newer shell has been fetched and
      // is installed while an old worker still controls the page, nudge a reload
      // so the new client is picked up (network-first shell loads it next nav).
      reg.addEventListener('updatefound', () => {
        const nw = reg.installing;
        if (!nw) return;
        nw.addEventListener('statechange', () => {
          if (nw.state === 'installed' && navigator.serviceWorker.controller) {
            toast('A new version of Upcast is ready - reload to update.');
          }
        });
      });
    }).catch(() => { /* offline shell is optional */ });
  });
}

// Race a promise against a timeout so a hung connect surfaces as an actionable
// error instead of an infinite spinner (issue #103).
function withTimeout(promise, ms, msg) {
  return Promise.race([
    promise,
    new Promise((_, reject) => setTimeout(() => reject(new Error(msg || 'Timed out')), ms)),
  ]);
}
// Replace the "Connecting…" spinner with a visible reason + a Reload action.
function showConnectError() {
  const spin = $('connecting-spinner');
  if (spin) spin.hidden = true;
  $('connecting-label').textContent = "Couldn't reach the server. Make sure Upcast is running on this network, then reload.";
  $('connecting-retry').hidden = false;
  $('connecting').classList.remove('cast-mode'); // this is the server splash, not a cast splash
  $('connecting').hidden = false;
  $('lib-status').textContent = 'Could not reach the server - open this page on the Upcast server.';
}
$('connecting-retry').addEventListener('click', () => location.reload());
$('connecting-cancel').addEventListener('click', cancelCastConnect);

// --- boot -----------------------------------------------------------------------

// Mirror the pre-paint stamp (html[data-view], set by the <head> script) onto
// the DOM now that the body exists: the right view state + tab show before the
// first await yields, so no frame shows the wrong screen even before restore().
function stampSavedView() {
  let s = null;
  try { s = JSON.parse(sessionStorage.getItem(LS_VIEW) || 'null'); }
  catch (e) { s = null; }
  if (!s || s.v !== VIEW_STATE_VERSION) return;
  document.body.className = 'state-' + (s.view === 'series' || s.view === 'player' ? s.view : 'library');
  if (s.tab === 'recent') {
    $('tab-recent').classList.add('active');
    $('tab-library').classList.remove('active');
  }
}

(async function boot() {
  applyTheme();
  stampSavedView();
  // In Auto mode, follow the OS light/dark preference if it changes live.
  if (window.matchMedia) {
    const mq = window.matchMedia('(prefers-color-scheme: dark)');
    const onChange = () => { if (currentTheme() === 'auto') applyTheme(); };
    if (mq.addEventListener) mq.addEventListener('change', onChange);
    else if (mq.addListener) mq.addListener(onChange);
  }
  setupMediaSession();
  msAnchor = document.getElementById('ms-anchor'); // silent lock-screen hook (issue #14)
  registerSW();
  initPlaylists();
  loadSubScale(); // restore the persisted local subtitle size (issues #30/#85)
  loadSubOffset(); // restore the persisted local subtitle sync offset (issue #30)
  applyLocalSubStyle(); // seed the local overlay colour/style from the default (issue #30)
  const conn = $('connecting');
  $('connecting-spinner').hidden = false;
  $('connecting-retry').hidden = true;
  $('connecting-label').textContent = 'Connecting to server…';
  conn.classList.remove('cast-mode'); // server/boot splash, not a cast splash
  conn.hidden = false;
  try {
    // Connect gate with a timeout (issue #103): a hung pair/library fetch must
    // not leave an infinite spinner - race the connect sequence against ~10s.
    // QR bootstrap (#50): the page may have been opened from a scanned QR whose
    // one-time secret lives in the URL fragment; claim + confirm BEFORE the
    // keyless auto-pair, then clear the fragment so the secret never lingers.
    await withTimeout((async () => {
      const pair = parsePairHash();
      if (pair) await startPairBootstrap(pair);
      else await ensurePaired();
      await loadLibrary();
    })(), 10000, 'Timed out reaching the server');
    conn.hidden = true;
    openDeltaStream(); // live deltas: drops/renames/deletes apply in place
    armStatusPoll(POLL_GLOBAL);
    await pollStatus(); // restore the now-playing bar if a session is already live
    restoreViewState(); // re-apply the persisted view (tab/series/scroll/sheet/player)
    syncRoute();        // reflect the restored screen in the address bar (issue #106)
    conn.hidden = true;
  } catch (e) {
    // The QR's alt hosts may be reachable even though this origin is not.
    const hopped = await tryAltHosts();
    if (!hopped) showConnectError(); // visible reason + Reload, never an endless spinner
  }
})();
