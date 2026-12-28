#!/usr/bin/env node
// PWA tile-art assertion runner - invoked by TestTileArtJS (tile_art_test.go)
// with the path to the embedded app.js. Extracts the self-contained
// TILE_PALETTE / hashString / calculateColor / firstLetter definitions (pure
// JS, no DOM) and asserts the deterministic color+letter contract (issue #16
// close-out): same name → same palette color, palette bounds, and empty /
// non-alphanumeric handling. Exits non-zero on any failure.
//
// Deliberately no 'use strict': the definitions are applied via direct eval,
// and in strict mode eval keeps let/const/function in its own scope.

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

function extractConst(name) {
  const start = src.indexOf('const ' + name + ' = [');
  if (start < 0) throw new Error('app.js: const ' + name + ' not found');
  const end = src.indexOf('];', start);
  if (end < 0) throw new Error('app.js: unterminated ' + name);
  return src.slice(start, end + 2);
}

// `var` instead of `const` so the direct-eval binding escapes to this scope.
eval(extractConst('TILE_PALETTE').replace(/^const /, 'var ') + '\n' +
     extractFunction('hashString') + '\n' +
     extractFunction('calculateColor') + '\n' +
     extractFunction('firstLetter'));

let failures = 0;
function check(cond, msg) {
  if (cond) console.log('ok: ' + msg);
  else { console.error('FAIL: ' + msg); failures++; }
}

// Palette: a curated 16-color set; every entry is a #rrggbb hex color.
check(TILE_PALETTE.length === 16, 'palette has 16 colors');
for (const c of TILE_PALETTE) check(/^#[0-9a-f]{6}$/i.test(c), 'palette entry ' + c + ' is #rrggbb');

// Determinism: the same name always maps to the same hash and color.
for (const name of ['The Matrix', 'Breaking Bad', 'Cowboy Bebop', 'A', '', '《字幕》']) {
  check(hashString(name) === hashString(name), 'hashString(' + JSON.stringify(name) + ') is stable');
  check(calculateColor(name) === calculateColor(name), 'calculateColor(' + JSON.stringify(name) + ') is stable');
}

// Bounds: every result is a member of the palette.
for (const name of ['The Matrix', 'Breaking Bad', 'Cowboy Bebop', 'x', '', '0123456789abcdef', '《字幕》', 'hello world!']) {
  check(TILE_PALETTE.indexOf(calculateColor(name)) >= 0,
    'calculateColor(' + JSON.stringify(name) + ') is a palette member');
}

// Null/undefined coerce to "" without throwing.
check(hashString(null) === hashString(''), 'hashString(null) == hashString("")');
check(TILE_PALETTE.indexOf(calculateColor(null)) >= 0, 'calculateColor(null) is a palette member');
check(firstLetter(null) === '?', 'firstLetter(null) === "?"');

// Empty / whitespace-only names fall back to "?".
check(firstLetter('') === '?', 'firstLetter("") === "?"');
check(firstLetter('   ') === '?', 'firstLetter("   ") === "?"');

// The first alphanumeric char wins, upper-cased; punctuation is skipped.
check(firstLetter('the matrix') === 'T', 'firstLetter("the matrix") === "T"');
check(firstLetter('  42') === '4', 'firstLetter("  42") === "4"');
check(firstLetter('_abc') === 'A', 'firstLetter("_abc") === "A"');

// Non-alphanumeric-only names: first char, upper-cased, still a single char.
const l = firstLetter('《字幕》');
check(typeof l === 'string' && l.length === 1, 'firstLetter("《字幕》") is one char (' + JSON.stringify(l) + ')');

// The functions must still exist in app.js (guard against renames).
check(src.includes('function calculateColor('), 'app.js defines calculateColor');
check(src.includes('function firstLetter('), 'app.js defines firstLetter');
check(src.includes('function hashString('), 'app.js defines hashString');

if (failures) {
  console.error(failures + ' assertion(s) failed');
  process.exit(1);
}
console.log('all tile-art assertions passed');
