// Tests for the Builds page's pure helpers: node web/run-tests.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import {
  humanBytes, relTime, buildTitle, sourceLine, stateClass, platformName,
  groupBuilds, apiPath, writeInit,
} from './app.js';

test('humanBytes', () => {
  assert.equal(humanBytes(0), '0 B');
  assert.equal(humanBytes(999), '999 B');
  assert.equal(humanBytes(1500), '1.5 KB');
  assert.equal(humanBytes(48_200_000), '48 MB');
  assert.equal(humanBytes(-1), '');
  assert.equal(humanBytes(undefined), '');
});

test('relTime', () => {
  const now = Date.parse('2026-11-22T22:00:00Z');
  assert.equal(relTime('2026-11-22T21:59:30Z', now), 'just now');
  assert.equal(relTime('2026-11-22T21:48:00Z', now), '12 min ago');
  assert.equal(relTime('2026-11-22T19:00:00Z', now), '3 h ago');
  assert.equal(relTime('2026-11-21T20:00:00Z', now), 'yesterday');
  assert.equal(relTime('not a time', now), '');
});

test('buildTitle and sourceLine', () => {
  assert.equal(buildTitle({ id: 'x', version: '1.4', buildNumber: '272.1122.2158' }), '1.4 (272.1122.2158)');
  assert.equal(buildTitle({ id: 'x', buildNumber: '7' }), '7');
  assert.equal(buildTitle({ id: 'x' }), 'x');
  assert.equal(sourceLine({ branch: 'main', commit: '6dc6277b1234', dirty: true }), 'main @ 6dc6277 (dirty)');
  assert.equal(sourceLine({}), '');
});

test('stateClass keeps unknown states neutral', () => {
  assert.equal(stateClass('failed'), 'state-failed');
  assert.equal(stateClass('exploded'), 'state-other');
  assert.equal(stateClass('__proto__'), 'state-other');
});

test('platformName', () => {
  assert.equal(platformName('ios'), 'iOS');
  assert.equal(platformName('android'), 'Android');
});

test('groupBuilds keeps order within a project', () => {
  const g = groupBuilds([
    { id: 'c', project: 'a' }, { id: 'b', project: 'z' }, { id: 'a', project: 'a' },
  ]);
  assert.deepEqual(g.get('a').map((b) => b.id), ['c', 'a']);
  assert.deepEqual(g.get('z').map((b) => b.id), ['b']);
});

test('apiPath is relative and escapes segments', () => {
  assert.equal(apiPath('builds', 'projects'), 'api/builds/projects');
  assert.equal(apiPath('builds', '../x', 'log'), 'api/builds/..%2Fx/log');
  assert.ok(!apiPath('status').startsWith('/'), 'a leading slash would escape the /api/ext/slipway/ prefix');
});

test('writeInit adds the write header to writes only', () => {
  assert.equal(writeInit().headers['X-Slipway-Request'], undefined);
  assert.equal(writeInit({ method: 'HEAD' }).headers['X-Slipway-Request'], undefined);
  assert.equal(writeInit({ method: 'post' }).headers['X-Slipway-Request'], '1');
  assert.equal(writeInit({ method: 'DELETE', headers: { A: 'b' } }).headers.A, 'b');
});

// Build names, versions, branches and status text come from uploads and
// status writers. Under loupe's proxy this page runs on loupe's origin, so it
// must only ever create text nodes and set attributes, never parse HTML.
test('app.js never parses strings as HTML', () => {
  const src = readFileSync(new URL('./app.js', import.meta.url), 'utf8');
  for (const sink of ['innerHTML', 'outerHTML', 'insertAdjacentHTML', 'document.write', 'createContextualFragment', 'DOMParser']) {
    assert.ok(!src.includes(sink), `app.js uses ${sink}`);
  }
});
