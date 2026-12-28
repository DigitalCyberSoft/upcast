// Upcast PWA service worker. Minimal by design: it exists so the app is
// installable (Chrome requires a fetch handler) and the app shell works
// offline. It caches ONLY the static shell under /app/ - every keystone API
// call (/status, /library, /devices, transport, …) passes straight through to
// the network and is never cached, so control state is always live.

const CACHE = 'upcast-shell-v9'; // bumped: vendored hls.min.js for transcoded (HLS) playback on non-Safari browsers (refs #104)

// Relative to the SW scope (/app/): './' resolves to /app/ (index.html).
const SHELL = [
  './',
  'index.html',
  'app.css',
  'app.js',
  'hls.min.js',
  'manifest.webmanifest',
  'icon-192.png',
  'icon-512.png',
];

// The code shell - served NETWORK-FIRST so a fresh deploy is picked up on the
// next navigation instead of being pinned to the cached copy until the SW fully
// re-activates (refs #103). The cached copy is the offline fallback and is
// refreshed on every successful fetch.
const CODE_SHELL_PATHS = [
  '/app/',
  '/app/index.html',
  '/app/app.css',
  '/app/app.js',
];

// Static assets that rarely change - cache-first (fast, offline-safe).
const STATIC_SHELL_PATHS = [
  '/app/hls.min.js',
  '/app/manifest.webmanifest',
  '/app/icon-192.png',
  '/app/icon-512.png',
  '/app/sw.js',
];

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(CACHE)
      .then((cache) => cache.addAll(SHELL))
      .then(() => self.skipWaiting())
      .catch(() => { /* a missing asset must not block install */ })
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys()
      .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
      .then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;

  let url;
  try { url = new URL(req.url); } catch (e) { return; }
  if (url.origin !== self.location.origin) return;

  // App-shell navigations: network-first (pick up new deploys) with a cached
  // index.html fallback so the app opens offline.
  if (req.mode === 'navigate') {
    event.respondWith(
      fetch(req).catch(() =>
        caches.match('index.html', { ignoreSearch: true })
          .then((r) => r || caches.match('./', { ignoreSearch: true }))
      )
    );
    return;
  }

  // Code shell (index.html / app.js / app.css): NETWORK-FIRST so an updated
  // client loads on the next navigation. On success the cache is refreshed; if
  // the network is unreachable, fall back to the cached copy (offline shell).
  if (CODE_SHELL_PATHS.indexOf(url.pathname) !== -1) {
    event.respondWith(
      fetch(req)
        .then((res) => {
          if (res && res.ok) {
            const copy = res.clone();
            caches.open(CACHE).then((c) => c.put(req, copy)).catch(() => { /* cache write is best-effort */ });
          }
          return res;
        })
        .catch(() =>
          caches.match(req, { ignoreSearch: true })
            .then((cached) => cached || caches.match('index.html', { ignoreSearch: true }))
        )
    );
    return;
  }

  // Static shell assets (manifest, icons, sw.js): cache-first, fall back to net.
  if (STATIC_SHELL_PATHS.indexOf(url.pathname) !== -1) {
    event.respondWith(
      caches.match(req, { ignoreSearch: true }).then((cached) => cached || fetch(req))
    );
    return;
  }

  // Everything else (the keystone API): straight to the network, no caching.
});
