// The remote build page: start a build on the Mac from a phone, watch it,
// install it, and get a notification when it is done. slipway serves it
// under /c/<key>/ on its tailnet listener, so every URL here is relative.
// The helpers above the page code are pure and exported for
// web/run-tests.mjs.

import { api as rawApi, el, apiPath, relTime, buildTitle, platformName } from './app.js';

const JOB_RE = /^j[a-z2-7]{16}$/;
const KEY_RE = /^[a-z2-7]{26}$/;
const FINAL = new Set(['succeeded', 'failed', 'canceled']);
const MAX_LOG_LINES = 500;
const RECENT_MS = 15000;
const MAX_RECENT = 20;

export function isFinal(state) {
  return FINAL.has(state);
}

// keyGone is whether an answer is slipway's unknown-key 404, an HTML page,
// rather than an API 404, which is JSON: the page's key was replaced.
export function keyGone(status, contentType) {
  return status === 404 && !String(contentType || '').includes('json');
}

// jobParams reads ?job=<id>&build=<key>, dropping values that are not a
// job id or a build key.
export function jobParams(search) {
  const q = new URLSearchParams(search);
  const job = q.get('job') || '';
  const build = q.get('build') || '';
  return { job: JOB_RE.test(job) ? job : '', build: KEY_RE.test(build) ? build : '' };
}

// b64urlBytes decodes unpadded base64url, as a VAPID public key comes.
export function b64urlBytes(s) {
  const b64 = s.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (s.length % 4)) % 4);
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// sameBytes is whether a (an ArrayBuffer or view, or null) holds b's bytes.
export function sameBytes(a, b) {
  if (!a) return false;
  const x = new Uint8Array(a.buffer || a, a.byteOffset || 0, a.byteLength);
  if (x.length !== b.length) return false;
  return x.every((v, i) => v === b[i]);
}

// clock is a duration as "0:42", "12:05" or "1:02:03".
export function clock(seconds) {
  if (!Number.isFinite(seconds) || seconds < 0) return '';
  const s = Math.floor(seconds);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const r = String(s % 60).padStart(2, '0');
  return h ? h + ':' + String(m).padStart(2, '0') + ':' + r : m + ':' + r;
}

// jobElapsed is how long j has run as of now, in seconds.
export function jobElapsed(j, now = Date.now()) {
  const start = Date.parse(j.started);
  if (Number.isNaN(start)) return 0;
  const end = j.ended ? Date.parse(j.ended) : now;
  return Math.max(0, (end - start) / 1000);
}

// stateText is j's state as the job card words it.
export function stateText(j, now = Date.now()) {
  switch (j.state) {
    case 'queued':
      return 'Waiting for another build to finish';
    case 'running':
      return (j.canceling ? 'Canceling… ' : 'Building… ') + clock(jobElapsed(j, now));
    case 'succeeded':
      return 'Ready to install · built in ' + clock(jobElapsed(j, now));
    case 'failed':
      return 'Failed' + (j.error ? ': ' + j.error : '');
    case 'canceled':
      return 'Canceled';
    default:
      return '';
  }
}

// shortState is j's state in a recent-builds row.
export function shortState(j) {
  switch (j.state) {
    case 'queued':
      return 'Queued';
    case 'running':
      return 'Building';
    case 'succeeded':
      return 'Done';
    case 'failed':
      return 'Failed';
    case 'canceled':
      return 'Canceled';
    default:
      return '';
  }
}

// stateClass keeps unknown states neutral.
export function jobStateClass(state) {
  return FINAL.has(state) || state === 'queued' || state === 'running' ? 'state-' + state : 'state-other';
}

// jobTitle is "Flipcash · iOS".
export function jobTitle(j) {
  const p = j.platform || (j.build && j.build.platform);
  return [j.name || 'Build', p ? platformName(p) : ''].filter(Boolean).join(' · ');
}

// jobSource is "feat/x @ a4b7f33", or "Current checkout" for a job that
// built the project's checkout as it is.
export function jobSource(j) {
  const ref = j.ref || 'Current checkout';
  return j.commit ? ref + ' @ ' + j.commit.slice(0, 7) : ref;
}

// refChoices is the branch picker's options: the checkout as it is, then
// local branches, then remote-tracking ones.
export function refChoices(res) {
  const head = res && res.head;
  const out = [{ value: '', label: head ? 'Current checkout (' + head + ')' : 'Current checkout', group: '' }];
  for (const r of (res && res.refs) || []) {
    out.push({ value: r.name, label: r.name, group: r.remote ? 'Remote' : 'Branches' });
  }
  return out;
}

// installPagePath is a build's install page, on this page's origin.
export function installPagePath(buildKey) {
  return KEY_RE.test(buildKey || '') ? '/i/' + buildKey + '/' : '';
}

// pushSupport is how the page can offer notifications: 'yes', 'home-screen'
// when only the home-screen app can subscribe (iOS and iPadOS), or 'no'.
export function pushSupport(env) {
  if (env.ios && !env.standalone) return 'home-screen';
  return env.push ? 'yes' : 'no';
}

// ---- The page. ----

const $ = (id) => document.getElementById(id);

const saved = {
  get(k) {
    try {
      return localStorage.getItem('slipway.' + k) || '';
    } catch {
      return '';
    }
  },
  set(k, v) {
    try {
      localStorage.setItem('slipway.' + k, v);
    } catch {}
  },
};

function post(body) {
  return { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) };
}

let config = { push: false, fetch: false };
let projects = [];
// current is the job on screen: { id, buildKey, info, lines, es, timer }.
let current = null;
let swReg = null;
let recentTimer = 0;
// gone is set once the key is replaced; the page then stops asking, since
// every request with an unknown key counts against this phone's address.
let gone = false;

function setError(msg) {
  if (gone) return;
  $('error').textContent = msg || '';
  $('error').hidden = !msg;
}

// api is app.js's api, stopping the page when the key was replaced.
async function api(path, opts) {
  try {
    return await rawApi(path, opts);
  } catch (e) {
    if (keyGone(e.status, e.contentType)) linkGone();
    throw e;
  }
}

function linkGone() {
  if (gone) return;
  clearInterval(recentTimer);
  if (current) {
    current.es?.close();
    current.es = null;
    clearInterval(current.timer);
  }
  for (const id of ['start', 'job', 'notify', 'recent']) $(id).hidden = true;
  $('error').textContent =
    'This link was replaced on the Mac. Run slipway remote link there for the new one, and add it to your Home Screen again.';
  $('error').hidden = false;
  gone = true;
}

function selectedProject() {
  return projects.find((p) => p.id === $('project').value) || projects[0];
}

function selectedPlatform() {
  const plats = selectedProject()?.platforms || [];
  if (plats.length < 2) return plats[0] || '';
  return document.querySelector('#platform input:checked')?.value || plats[0];
}

function renderProjects() {
  const sel = $('project');
  sel.replaceChildren(...projects.map((p) => el('option', { value: p.id }, p.name)));
  const last = saved.get('project');
  if (projects.some((p) => p.id === last)) sel.value = last;
  sel.disabled = projects.length < 2;
  $('project-row').classList.toggle('static', projects.length < 2);
  renderPlatforms();
}

function renderPlatforms() {
  const plats = selectedProject()?.platforms || [];
  const last = saved.get('platform');
  const pick = plats.includes(last) ? last : plats[0];
  $('platform').replaceChildren(
    ...plats.map((p) =>
      el('label', {},
        el('input', { type: 'radio', name: 'platform', value: p, checked: p === pick, onchange: () => saved.set('platform', p) }),
        platformName(p))),
  );
  $('platform-row').hidden = plats.length < 2;
}

function renderRefs(res) {
  const p = selectedProject();
  const opts = [];
  const groups = new Map();
  for (const c of refChoices(res)) {
    const o = el('option', { value: c.value }, c.label);
    if (!c.group) {
      opts.push(o);
      continue;
    }
    if (!groups.has(c.group)) {
      groups.set(c.group, el('optgroup', { label: c.group }));
      opts.push(groups.get(c.group));
    }
    groups.get(c.group).append(o);
  }
  const sel = $('ref');
  sel.replaceChildren(...opts);
  const last = saved.get('ref:' + p.id);
  if ([...sel.options].some((o) => o.value === last)) sel.value = last;
}

async function loadRefs() {
  const p = selectedProject();
  if (!p) return;
  const sel = $('ref');
  sel.disabled = true;
  try {
    renderRefs(await api(apiPath('projects', p.id, 'refs')));
  } catch (e) {
    setError('Could not list branches: ' + e.message);
  } finally {
    sel.disabled = false;
  }
}

async function fetchRefs() {
  const p = selectedProject();
  const btn = $('fetch');
  btn.disabled = true;
  btn.textContent = 'Fetching…';
  setError('');
  try {
    renderRefs(await api(apiPath('projects', p.id, 'fetch'), post({})));
  } catch (e) {
    setError(e.message);
  } finally {
    btn.disabled = false;
    btn.textContent = 'Fetch Branches';
  }
}

async function startBuild() {
  const p = selectedProject();
  if (!p) return;
  const btn = $('build');
  btn.disabled = true;
  btn.textContent = 'Starting…';
  setError('');
  try {
    const body = { project: p.id };
    const ref = $('ref').value;
    const platform = selectedPlatform();
    if (ref) body.ref = ref;
    if (platform) body.platform = platform;
    saved.set('project', p.id);
    saved.set('ref:' + p.id, ref);
    const j = await api('api/jobs', post(body));
    history.pushState(null, '', '?job=' + j.id);
    openJob(j.id, '', j);
  } catch (e) {
    setError(e.message);
  } finally {
    btn.disabled = false;
    btn.textContent = 'Build';
  }
}

// ---- The job card. ----

function showStart() {
  closeJob();
  $('start').hidden = false;
}

function closeJob() {
  if (current) {
    current.es?.close();
    clearInterval(current.timer);
  }
  current = null;
  $('job').hidden = true;
}

function openJob(id, buildKey, info) {
  closeJob();
  current = { id, buildKey, info: info || { id, state: '' }, lines: [], es: null, timer: 0 };
  $('start').hidden = true;
  $('job').hidden = false;
  $('job-log').hidden = true;
  $('job-log-toggle').textContent = 'Show Log';
  renderJob();
  window.scrollTo(0, 0);
  loadJob(current);
}

async function loadJob(c) {
  let res;
  try {
    res = await fetch(apiPath('jobs', c.id));
  } catch (e) {
    if (c === current) setError('slipway is not reachable: ' + e.message);
    return;
  }
  if (c !== current) return;
  if (keyGone(res.status, res.headers.get('content-type'))) {
    linkGone();
    return;
  }
  if (res.status === 404) {
    jobGone(c);
    return;
  }
  if (!res.ok) {
    setError('Could not load the build: ' + res.status);
    return;
  }
  const j = await res.json();
  if (c !== current) return;
  c.info = j;
  if (j.logTail && (isFinal(j.state) || !c.lines.length)) c.lines = j.logTail.split('\n');
  if (j.state === 'failed') showLog(true);
  renderJob();
  if (!isFinal(j.state)) stream(c);
}

// jobGone is the card for a job slipway no longer keeps: it restarted, or
// the job aged out. A notification still carries the build's key.
function jobGone(c) {
  c.info = { id: c.id, state: '' };
  renderJob();
  $('job-title').textContent = 'This build is no longer listed';
  $('job-source').textContent = c.buildKey
    ? 'slipway restarted since it ran. Its install page is still there.'
    : 'slipway restarted since it ran. Recent builds are below.';
  const page = installPagePath(c.buildKey);
  $('job-page-row').hidden = !page;
  if (page) $('job-page').href = page;
  $('job-log-row').hidden = true;
}

function stream(c) {
  c.es?.close();
  const es = new EventSource(apiPath('jobs', c.id, 'events'));
  c.es = es;
  // Every connection, a reconnect too, replays the log from the top.
  es.addEventListener('open', () => {
    c.lines = [];
  });
  es.addEventListener('state', (e) => {
    c.info = JSON.parse(e.data);
    renderJob();
  });
  es.addEventListener('log', (e) => addLine(c, e.data));
  es.addEventListener('done', (e) => {
    es.close();
    c.es = null;
    c.info = JSON.parse(e.data);
    if (c.info.state === 'failed') showLog(true);
    renderJob();
    refreshRecent();
  });
  es.addEventListener('error', (e) => {
    if (e.data) {
      // slipway's own error event: the job is gone.
      es.close();
      c.es = null;
      if (c === current) loadJob(c);
      return;
    }
    // A dropped connection reconnects by itself; a refused one does not.
    if (es.readyState === EventSource.CLOSED) {
      c.es = null;
      setTimeout(() => c === current && !c.es && !gone && loadJob(c), 3000);
    }
  });
}

function addLine(c, line) {
  c.lines.push(line);
  if (c.lines.length > MAX_LOG_LINES) c.lines.splice(0, c.lines.length - MAX_LOG_LINES);
  if (c !== current) return;
  if (line.trim()) $('job-line').textContent = line;
  if (!$('job-log').hidden && !c.paint) {
    c.paint = requestAnimationFrame(() => {
      c.paint = 0;
      paintLog();
    });
  }
}

function paintLog() {
  const pre = $('job-log');
  const atEnd = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 8;
  pre.textContent = current ? current.lines.join('\n') : '';
  if (atEnd) pre.scrollTop = pre.scrollHeight;
}

function showLog(on) {
  $('job-log').hidden = !on;
  $('job-log-toggle').textContent = on ? 'Hide Log' : 'Show Log';
  if (on) {
    paintLog();
    const pre = $('job-log');
    pre.scrollTop = pre.scrollHeight;
  }
}

function renderJob() {
  const c = current;
  if (!c) return;
  const j = c.info;
  const b = j.build;
  const running = j.state === 'queued' || j.state === 'running';
  $('job-header').textContent = running ? 'Building' : 'Build';
  $('job-title').textContent = jobTitle(j);
  $('job-source').textContent = b ? buildTitle(b) + ' · ' + jobSource(j) : jobSource(j);
  const st = $('job-state');
  st.className = 'job-state ' + jobStateClass(j.state);
  st.textContent = stateText(j);
  $('job-progress').hidden = !running;
  if (!running) $('job-line').textContent = '';
  else if (!$('job-line').textContent && c.lines.length) $('job-line').textContent = c.lines.at(-1);

  const install = $('job-install');
  install.hidden = !(j.state === 'succeeded' && b);
  if (b) {
    install.href = b.links.install;
    install.textContent = b.platform === 'android' ? 'Download and Install' : 'Install';
  }
  const page = b ? b.links.page : installPagePath(j.buildKey || c.buildKey);
  $('job-page-row').hidden = !(j.state === 'succeeded' && page);
  if (page) $('job-page').href = page;
  $('job-cancel-row').hidden = !running || !!j.canceling;
  $('job-log-row').hidden = !j.state;
  // A home-screen app has no back button, so this is the way to the form.
  $('job-new-row').hidden = false;

  clearInterval(c.timer);
  c.timer = 0;
  if (j.state === 'running') c.timer = setInterval(() => (st.textContent = stateText(c.info)), 1000);
}

async function cancelJob() {
  const c = current;
  if (!c) return;
  const btn = $('job-cancel');
  btn.disabled = true;
  try {
    c.info = await api(apiPath('jobs', c.id), { method: 'DELETE' });
    renderJob();
  } catch (e) {
    setError(e.message);
  } finally {
    btn.disabled = false;
  }
}

// ---- Recent builds. ----

function recentRow(j) {
  const b = j.build;
  const sub = [j.ref || 'Current checkout', b ? buildTitle(b) : '', relTime(j.ended || j.started || j.created)]
    .filter(Boolean)
    .join(' · ');
  const trail =
    j.state === 'succeeded' && b
      ? el('a', { class: 'pill', href: b.links.install }, b.platform === 'android' ? 'Get' : 'Install')
      : el('span', { class: jobStateClass(j.state) }, shortState(j));
  return el('li', { class: 'cell recent-row' },
    el('button', {
      type: 'button',
      class: 'open',
      onclick: () => {
        history.pushState(null, '', '?job=' + j.id);
        openJob(j.id, j.buildKey || '', j);
      },
    },
    el('span', { class: 'title' }, jobTitle(j)),
    el('span', { class: 'secondary' }, sub)),
    el('span', { class: 'trail' }, trail));
}

async function refreshRecent() {
  if (gone) return;
  let res;
  try {
    res = await api('api/jobs');
  } catch {
    return;
  }
  const list = (res.jobs || []).slice(0, MAX_RECENT);
  $('recent').hidden = list.length === 0;
  $('recent-list').replaceChildren(...list.map(recentRow));
}

// ---- Notifications. ----

function environment() {
  const ua = navigator.userAgent || '';
  const ios = /iPad|iPhone|iPod/.test(ua) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  const standalone = window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
  const push = 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  return { ios, standalone, push };
}

function notifyFooter(msg) {
  $('notify-footer').textContent = msg;
}

async function setupNotify() {
  if (!config.push || !config.vapidKey) return;
  $('notify').hidden = false;
  const how = pushSupport(environment());
  if (how !== 'yes') {
    $('notify-row').hidden = true;
    notifyFooter(how === 'home-screen'
      ? 'To get a notification when a build finishes, tap Share, then Add to Home Screen, and open Build from your Home Screen.'
      : 'This browser cannot receive push notifications.');
    return;
  }
  const toggle = $('notify-toggle');
  toggle.disabled = true;
  try {
    swReg = await navigator.serviceWorker.register('sw.js');
    let sub = await swReg.pushManager.getSubscription();
    // A subscription made with another key (a new data directory) can
    // never be sent to; drop it so the switch can make a fresh one.
    if (sub && !sameBytes(sub.options.applicationServerKey, b64urlBytes(config.vapidKey))) {
      await sub.unsubscribe();
      sub = null;
    }
    if (sub) {
      // Keep slipway's copy: rekeying the page or a new data directory
      // drops it, and subscribing again is harmless.
      api('api/push/subscribe', post(sub.toJSON())).catch(() => {});
    }
    toggle.checked = !!sub && Notification.permission === 'granted';
  } catch (e) {
    notifyFooter('Notifications are unavailable: ' + e.message);
    return;
  } finally {
    toggle.disabled = Notification.permission === 'denied';
  }
  $('notify-test-row').hidden = !toggle.checked;
  if (Notification.permission === 'denied') notifyFooter('Notifications are turned off for Build in Settings.');
}

async function onNotifyToggle() {
  const toggle = $('notify-toggle');
  const on = toggle.checked;
  toggle.disabled = true;
  setError('');
  notifyFooter('');
  try {
    if (on) {
      // subscribe() asks for permission, so it runs straight from the tap.
      const sub = await swReg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64urlBytes(config.vapidKey) });
      await api('api/push/subscribe', post(sub.toJSON()));
      notifyFooter('You will get a notification when a build finishes.');
    } else {
      const sub = await swReg.pushManager.getSubscription();
      if (sub) {
        await api('api/push/unsubscribe', post({ endpoint: sub.endpoint })).catch(() => {});
        await sub.unsubscribe();
      }
    }
  } catch (e) {
    toggle.checked = !on;
    if (Notification.permission === 'denied') notifyFooter('Notifications are turned off for Build in Settings.');
    else setError('Notifications: ' + e.message);
  } finally {
    toggle.disabled = Notification.permission === 'denied';
    $('notify-test-row').hidden = !toggle.checked;
  }
}

async function sendTest() {
  const btn = $('notify-test');
  btn.disabled = true;
  notifyFooter('');
  try {
    const sub = await swReg.pushManager.getSubscription();
    if (!sub) throw new Error('not subscribed');
    await api('api/push/test', post({ endpoint: sub.endpoint }));
    notifyFooter('Sent. It should arrive in a few seconds.');
  } catch (e) {
    setError('Test notification: ' + e.message);
  } finally {
    btn.disabled = false;
  }
}

// ---- Start. ----

function route() {
  const { job, build } = jobParams(location.search);
  if (job) openJob(job, build);
  else showStart();
}

async function start() {
  $('project').addEventListener('change', () => {
    saved.set('project', $('project').value);
    renderPlatforms();
    loadRefs();
  });
  $('ref').addEventListener('change', () => saved.set('ref:' + selectedProject().id, $('ref').value));
  $('fetch').addEventListener('click', fetchRefs);
  $('build').addEventListener('click', startBuild);
  $('job-cancel').addEventListener('click', cancelJob);
  $('job-log-toggle').addEventListener('click', () => showLog($('job-log').hidden));
  $('job-new').addEventListener('click', () => {
    history.pushState(null, '', './');
    showStart();
  });
  $('notify-toggle').addEventListener('change', onNotifyToggle);
  $('notify-test').addEventListener('click', sendTest);
  window.addEventListener('popstate', route);
  // iOS drops the stream while the app is in the background.
  document.addEventListener('visibilitychange', () => {
    if (document.hidden || gone) return;
    refreshRecent();
    if (current && !isFinal(current.info.state)) loadJob(current);
  });
  // A tapped notification when the page is already open.
  navigator.serviceWorker?.addEventListener('message', (e) => {
    const u = typeof e.data?.open === 'string' ? new URL(e.data.open, location.href) : null;
    if (!u || u.origin !== location.origin || u.pathname !== location.pathname) return;
    history.pushState(null, '', u.search || './');
    route();
  });

  try {
    const [cfg, res] = await Promise.all([api('api/config'), api('api/projects')]);
    config = cfg;
    projects = res.projects || [];
  } catch (e) {
    setError('slipway is not reachable: ' + e.message);
    return;
  }
  $('start').hidden = false;
  $('fetch-row').hidden = !config.fetch;
  $('ref-footer').textContent = 'A branch builds in a worktree of its own; the checkout on the Mac is left as it is.';
  renderProjects();
  loadRefs();
  route();
  refreshRecent();
  recentTimer = setInterval(() => !document.hidden && refreshRecent(), RECENT_MS);
  setupNotify();
}

if (typeof document !== 'undefined' && document.getElementById('remote')) start();
