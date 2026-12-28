#!/usr/bin/env node
// cast_connect_test.js asserts the PWA's PATIENT cast-connect logic
// (castConnectWithRetry + castAlreadyLive) added so a slow or dropped Google TV
// connect retries, KEEPS the selection, and plays it once the receiver is live
// even when the client's own request timed out. It runs the REAL extracted
// functions against scripted jgetT/jget stubs, with no browser and no
// dependencies (same approach as player_ux_test.js). Invoked by TestCastConnectJS.
//
// Deliberately no 'use strict': the functions are installed via direct eval, and
// in strict mode eval keeps its declarations in its own scope (see
// player_ux_test.js / tile_art_test.js).

const fs = require('fs');
const src = fs.readFileSync(process.argv[2], 'utf8');

// extractFunction returns a function's full source, keeping a leading `async`
// (the naive 'function NAME(' search would drop it and break `await`).
function extractFunction(name) {
  let start = src.indexOf('function ' + name + '(');
  if (start < 0) throw new Error('app.js: function ' + name + ' not found');
  if (src.slice(start - 6, start) === 'async ') start -= 6;
  const brace = src.indexOf('{', start);
  if (brace < 0) throw new Error('app.js: no body for ' + name);
  let depth = 0;
  for (let i = brace; i < src.length; i++) {
    if (src[i] === '{') depth++;
    else if (src[i] === '}') { if (--depth === 0) return src.slice(start, i + 1); }
  }
  throw new Error('app.js: unbalanced body for ' + name);
}

let failures = 0;
function check(cond, msg) {
  if (cond) console.log('ok: ' + msg);
  else { console.error('FAIL: ' + msg); failures++; }
}

// ---- harness globals the extracted functions close over --------------------
var connectGen = 1;
var deviceId = 'test-device';
var currentDevice = null;
var dlog = () => {};
var setConnectingProgress = () => {};
var resumeFor = async () => 0;
var loadMediaParams = (path, start) => 'mediaId=' + encodeURIComponent(path) + '&startTime=' + start;
var loadFailMsg = (reason) => 'LOADFAIL:' + (reason || 'generic');

// Scripted transport, reset per scenario.
var statusObj = {};                 // what jget('/status') returns
var jgetTImpl = async () => { throw new Error('unset'); };
var jgetTCalls = 0;
async function jgetT(path, ms) { jgetTCalls++; return jgetTImpl(path, ms); }
async function jget(path) {
  if (path === '/status') return statusObj;
  throw new Error('unexpected jget ' + path);
}
// Instant sleep so retry loops do not wall-clock the test.
async function sleep() {}

// doTransport stub: count /stop calls so the supersede-cleanup can be asserted.
var stopCalls = 0;
async function doTransport(path) { if (path === '/stop') stopCalls++; }

// Date.now override so the give-up (deadline) path is testable without waiting
// out the real 75s window.
var _now = () => 1000000;
Date.now = () => _now();
function constClock() { _now = () => 1000000; }
// oneIterationClock enters the while-loop exactly once, then jumps past the
// deadline so the give-up path is reached immediately.
function oneIterationClock() {
  let n = 0;
  _now = () => { n++; return (n <= 2) ? 1000000 : 1000000 + 100000; };
}

// ---- install the real functions --------------------------------------------
eval(extractFunction('castAlreadyLive'));
eval(extractFunction('castConnectWithRetry'));

(async () => {
  // (A) Happy path: join then load both succeed.
  constClock();
  currentDevice = null; jgetTCalls = 0;
  jgetTImpl = async (path) => {
    if (path.indexOf('/join-session') === 0) return { success: true };
    if (path.indexOf('/load-media') === 0) return { success: true };
    throw new Error('unexpected ' + path);
  };
  let r = await castConnectWithRetry('TV', { path: '/m.mkv' }, connectGen);
  check(r && r.ok === true, 'A: happy path returns ok');
  check(currentDevice === 'TV', 'A: sets currentDevice after join');
  check(jgetTCalls === 2, 'A: calls join then load exactly once each');

  // (B) The headline case: every client request times out, but the server
  //     session is live and playing our selection - recover and keep it.
  constClock();
  currentDevice = null; jgetTCalls = 0;
  statusObj = { success: true, sessionId: 'S1', castDevice: 'TV', mediaId: '/m.mkv' };
  jgetTImpl = async () => { throw new Error('simulated client timeout'); };
  const selB = { path: '/m.mkv', title: 'Movie' };
  r = await castConnectWithRetry('TV', selB, connectGen);
  check(r && r.ok === true, 'B: recovers via /status when every request times out');
  check(jgetTCalls === 1, 'B: recovers on the first failure (no long retry loop)');
  check(selB.path === '/m.mkv', 'B: keeps the selection intact');
  check(currentDevice === 'TV', 'B: adopts the device on recovery');

  // (B2) Same timeout, but the live session is a DIFFERENT title: must NOT
  //      falsely adopt it. (Bounded by oneIterationClock so it gives up fast.)
  oneIterationClock();
  currentDevice = null; jgetTCalls = 0;
  statusObj = { success: true, sessionId: 'S2', castDevice: 'TV', mediaId: '/other.mkv' };
  jgetTImpl = async () => { throw new Error('timeout'); };
  r = await castConnectWithRetry('TV', { path: '/m.mkv' }, connectGen);
  check(r && r.ok === false, 'B2: does not adopt a live session playing a different title');

  // (C) A definite server rejection (still-downloading) stops at once - no
  //     endless retry - and surfaces the mapped reason.
  constClock();
  jgetTCalls = 0;
  statusObj = { success: false };
  jgetTImpl = async (path) => {
    if (path.indexOf('/join-session') === 0) return { success: true };
    if (path.indexOf('/load-media') === 0) return { success: false, reason: 'still-downloading' };
    throw new Error('unexpected ' + path);
  };
  r = await castConnectWithRetry('TV', { path: '/m.mkv' }, connectGen);
  check(r && r.ok === false, 'C: definite rejection returns not-ok');
  check(r && r.reason === 'LOADFAIL:still-downloading', 'C: surfaces the mapped reason');
  check(jgetTCalls === 2, 'C: does not retry a definite server rejection');

  // (D) Nothing comes up and every request fails: give up with a user-facing
  //     reason, and leave the selection for the caller to decide.
  oneIterationClock();
  jgetTCalls = 0;
  statusObj = { success: false };
  jgetTImpl = async () => { throw new Error('timeout'); };
  const selD = { path: '/m.mkv' };
  r = await castConnectWithRetry('TV', selD, connectGen);
  check(r && r.ok === false, 'D: gives up when nothing comes up');
  check(r && typeof r.reason === 'string' && r.reason.indexOf('Could not connect') === 0,
    'D: returns a user-facing give-up reason');
  check(selD.path === '/m.mkv', 'D: keeps the selection (caller decides what to do)');

  // (E) castAlreadyLive predicate table.
  statusObj = { success: true, sessionId: 'S', castDevice: 'TV', mediaId: '/m.mkv' };
  check((await castAlreadyLive('TV', { path: '/m.mkv' })) === true, 'E: match device+media -> live');
  check((await castAlreadyLive('TV', { path: '/x.mkv' })) === false, 'E: wrong media -> not live');
  check((await castAlreadyLive('Other', { path: '/m.mkv' })) === false, 'E: wrong device -> not live');
  check((await castAlreadyLive('TV', null)) === true, 'E: connect-only + live session -> connected');
  statusObj = { success: true, sessionId: '' };
  check((await castAlreadyLive('TV', { path: '/m.mkv' })) === false, 'E: no sessionId -> not live');

  // (F) A named TV that is not discoverable is retried a few times (a Google TV
  //     may need to power on the TV first), then reported unavailable.
  constClock();
  jgetTCalls = 0;
  statusObj = { success: false };
  jgetTImpl = async (path) => {
    if (path.indexOf('/join-session') === 0) return { success: false, reason: 'device-not-found' };
    throw new Error('unexpected ' + path);
  };
  r = await castConnectWithRetry('TV', { path: '/m.mkv' }, connectGen);
  check(r && r.ok === false && r.unavailable === true, 'F: device-not-found -> unavailable after wake retries');
  check(jgetTCalls === 3, 'F: retries a not-found (waking) device a few times before giving up');

  // (G) Cancelled mid-connect: connectGen is bumped while the join is in flight
  //     (as the Cancel button does). The loop backs out and stops the session it
  //     may have brought up so the TV does not keep playing.
  constClock();
  jgetTCalls = 0; stopCalls = 0;
  jgetTImpl = async (path) => {
    if (path.indexOf('/join-session') === 0) { connectGen++; return { success: true }; }
    throw new Error('unexpected ' + path);
  };
  r = await castConnectWithRetry('TV', { path: '/m.mkv' }, connectGen);
  check(r && r.superseded === true, 'G: a superseded/cancelled connect returns superseded');
  check(stopCalls === 1, 'G: stops the session it brought up before the cancel');

  if (failures) { console.error(failures + ' assertion(s) failed'); process.exit(1); }
  console.log('all cast-connect assertions passed');
})().catch((e) => { console.error('runner error:', e && e.stack || e); process.exit(2); });
