// Tests for the Builds page's pure helpers: node web/run-tests.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import {
  humanBytes, relTime, buildTitle, sourceLine, stateClass, platformName,
  groupBuilds, apiPath, writeInit,
} from './app.js';
import {
  jobParams, b64urlBytes, sameBytes, clock, stateText, shortState, jobStateClass, jobTitle, jobSource,
  refChoices, installPagePath, pushSupport, keyGone,
} from './remote.js';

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

// ---- The remote build page (remote.js). ----

test('jobParams keeps only a job id and a build key', () => {
  assert.deepEqual(jobParams('?job=jaaaabbbbccccdddd&build=abcdefghijklmnopqrstuvwxyz'),
    { job: 'jaaaabbbbccccdddd', build: 'abcdefghijklmnopqrstuvwxyz' });
  assert.deepEqual(jobParams('?job=../x&build=<b>'), { job: '', build: '' });
  assert.deepEqual(jobParams(''), { job: '', build: '' });
});

test('b64urlBytes and sameBytes', () => {
  const b = b64urlBytes('AQID_-8');
  assert.deepEqual([...b], [1, 2, 3, 255, 239]);
  assert.ok(sameBytes(new Uint8Array([1, 2, 3, 255, 239]).buffer, b));
  assert.ok(!sameBytes(new Uint8Array([1, 2]).buffer, b));
  assert.ok(!sameBytes(null, b));
});

test('clock', () => {
  assert.equal(clock(0), '0:00');
  assert.equal(clock(42.9), '0:42');
  assert.equal(clock(725), '12:05');
  assert.equal(clock(3723), '1:02:03');
  assert.equal(clock(-1), '');
});

test('stateText and jobTitle', () => {
  const now = Date.parse('2026-11-30T12:01:30Z');
  const run = { state: 'running', started: '2026-11-30T12:00:00Z', name: 'Flipcash', platform: 'ios' };
  assert.equal(stateText(run, now), 'Building… 1:30');
  assert.equal(stateText({ ...run, canceling: true }, now), 'Canceling… 1:30');
  assert.equal(stateText({ ...run, state: 'succeeded', ended: '2026-11-30T12:02:10Z' }, now), 'Ready to install · built in 2:10');
  assert.equal(stateText({ state: 'failed', error: 'exit status 65' }), 'Failed: exit status 65');
  assert.equal(stateText({ state: 'exploded' }), '');
  assert.equal(jobTitle(run), 'Flipcash · iOS');
  assert.equal(jobTitle({}), 'Build');
  assert.equal(jobStateClass('__proto__'), 'state-other');
  assert.equal(shortState({ state: 'running' }), 'Building');
});

test('jobSource and refChoices', () => {
  assert.equal(jobSource({ ref: 'feat/x', commit: 'a4b7f33deadbeef' }), 'feat/x @ a4b7f33');
  assert.equal(jobSource({}), 'Current checkout');
  const c = refChoices({ head: 'main', refs: [{ name: 'main' }, { name: 'origin/dev', remote: true }] });
  assert.deepEqual(c.map((x) => [x.value, x.group]), [['', ''], ['main', 'Branches'], ['origin/dev', 'Remote']]);
  assert.equal(c[0].label, 'Current checkout (main)');
  assert.equal(refChoices(null).length, 1);
});

test('installPagePath only takes a build key', () => {
  assert.equal(installPagePath('abcdefghijklmnopqrstuvwxyz'), '/i/abcdefghijklmnopqrstuvwxyz/');
  assert.equal(installPagePath('../../api'), '');
  assert.equal(installPagePath(undefined), '');
});

test('keyGone tells a replaced key from a job slipway no longer keeps', () => {
  assert.equal(keyGone(404, 'text/html; charset=utf-8'), true);
  assert.equal(keyGone(404, ''), true);
  assert.equal(keyGone(404, 'application/json'), false);
  assert.equal(keyGone(403, 'text/html'), false);
  assert.equal(keyGone(200, 'text/html'), false);
});

test('pushSupport sends iOS Safari tabs to the home screen', () => {
  assert.equal(pushSupport({ ios: true, standalone: false, push: false }), 'home-screen');
  assert.equal(pushSupport({ ios: true, standalone: false, push: true }), 'home-screen');
  assert.equal(pushSupport({ ios: true, standalone: true, push: true }), 'yes');
  assert.equal(pushSupport({ ios: true, standalone: true, push: false }), 'no');
  assert.equal(pushSupport({ ios: false, standalone: false, push: true }), 'yes');
});

// Job names, branches, errors and log lines reach the page from the build;
// it must only create text nodes and set attributes.
test('remote.js and sw.js never parse strings as HTML', () => {
  for (const f of ['./remote.js', './sw.js']) {
    const src = readFileSync(new URL(f, import.meta.url), 'utf8');
    for (const sink of ['innerHTML', 'outerHTML', 'insertAdjacentHTML', 'document.write', 'createContextualFragment', 'DOMParser', 'eval(']) {
      assert.ok(!src.includes(sink), `${f} uses ${sink}`);
    }
  }
});

test('the manifest stays inside the page', () => {
  const m = JSON.parse(readFileSync(new URL('./manifest.webmanifest', import.meta.url), 'utf8'));
  assert.equal(m.start_url, './');
  assert.equal(m.scope, './');
  assert.equal(m.display, 'standalone');
  for (const i of m.icons) assert.ok(!i.src.includes('/'), i.src);
});
