// The Builds page. Every URL here is relative, so the page works at
// slipway's own address and under loupe's /api/ext/slipway/ prefix alike.
// The helpers above api() are pure and exported for web/run-tests.mjs;
// api() and el() are exported for the remote build page (remote.js).

const POLL_MS = 5000;

// The loopback API refuses writes without this header, which a page on
// another origin cannot send without a CORS preflight slipway never grants.
const WRITE_HEADERS = { 'X-Slipway-Request': '1' };

export function humanBytes(n) {
  if (!Number.isFinite(n) || n < 0) return '';
  const units = ['B', 'KB', 'MB', 'GB'];
  let i = 0;
  while (n >= 1000 && i < units.length - 1) {
    n /= 1000;
    i++;
  }
  return (i === 0 || n >= 10 ? Math.round(n) : n.toFixed(1)) + ' ' + units[i];
}

export function relTime(iso, now = Date.now()) {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return 'just now';
  const m = Math.round(s / 60);
  if (m < 60) return m + ' min ago';
  const h = Math.round(m / 60);
  if (h < 24) return h + ' h ago';
  const d = Math.round(h / 24);
  return d === 1 ? 'yesterday' : d + ' days ago';
}

// buildTitle is "1.4 (272.1122.2158)", or whichever half is known.
export function buildTitle(b) {
  const v = b.version || '';
  const n = b.buildNumber || '';
  if (v && n) return v + ' (' + n + ')';
  return v || n || b.id;
}

// sourceLine is "main @ 6dc6277", with "(dirty)" when the tree had changes.
export function sourceLine(b) {
  const parts = [];
  if (b.branch) parts.push(b.branch);
  if (b.commit) parts.push('@ ' + b.commit.slice(0, 7));
  if (b.dirty) parts.push('(dirty)');
  return parts.join(' ');
}

const KNOWN_STATES = new Set(['queued', 'running', 'waiting', 'passed', 'failed', 'done']);

export function stateClass(state) {
  return KNOWN_STATES.has(state) ? 'state-' + state : 'state-other';
}

export function platformName(p) {
  return p === 'ios' ? 'iOS' : p === 'android' ? 'Android' : p;
}

// groupBuilds files builds under their project, keeping the server's
// newest-first order.
export function groupBuilds(builds) {
  const out = new Map();
  for (const b of builds) {
    if (!out.has(b.project)) out.set(b.project, []);
    out.get(b.project).push(b);
  }
  return out;
}

// apiPath joins path segments into a URL relative to the page, escaping
// each one.
export function apiPath(...segments) {
  return 'api/' + segments.map(encodeURIComponent).join('/');
}

// writeInit is the fetch init for a request: writes carry WRITE_HEADERS.
export function writeInit(opts = {}) {
  const init = { ...opts, headers: { ...(opts.headers || {}) } };
  const method = (init.method || 'GET').toUpperCase();
  if (method !== 'GET' && method !== 'HEAD') Object.assign(init.headers, WRITE_HEADERS);
  return init;
}

export async function api(path, opts = {}) {
  const res = await fetch(path, writeInit(opts));
  if (!res.ok) {
    let msg = res.status + ' ' + res.statusText;
    try {
      const j = await res.json();
      if (j && j.error) msg = j.error;
    } catch {}
    const err = new Error(msg);
    err.status = res.status;
    err.contentType = res.headers.get('content-type') || '';
    throw err;
  }
  const ct = res.headers.get('content-type') || '';
  return ct.includes('json') ? res.json() : res.text();
}

export function el(tag, attrs = {}, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') n.className = v;
    else if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else n.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children) {
    if (c === null || c === undefined || c === false || c === '') continue;
    n.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return n;
}

function button(label, onclick, cls) {
  return el('button', { type: 'button', class: cls, onclick }, label);
}

async function copy(text, btn) {
  try {
    await navigator.clipboard.writeText(text);
    const old = btn.textContent;
    btn.textContent = 'Copied';
    setTimeout(() => (btn.textContent = old), 1500);
  } catch {
    window.prompt('Copy this link', text);
  }
}

function showQR(src, link) {
  const d = document.getElementById('qr');
  d.querySelector('img').src = src;
  d.querySelector('.qr-link').textContent = link;
  d.showModal();
}

async function showLog(b) {
  const d = document.getElementById('log');
  const pre = d.querySelector('pre');
  pre.textContent = 'Loading…';
  d.showModal();
  try {
    pre.textContent = await api(apiPath('builds', b.id, 'log'));
    pre.scrollTop = pre.scrollHeight;
  } catch (e) {
    pre.textContent = 'Could not load the log: ' + e.message;
  }
}

// act runs a write, shows a failure in the error line, and refreshes.
async function act(fn) {
  let failed = '';
  try {
    await fn();
  } catch (e) {
    failed = e.message;
  }
  await refresh(true);
  setError(failed);
}

function buildRow(b) {
  const links = b.links || {};
  return el('li', { class: 'build' },
    el('div', { class: 'row' },
      el('span', { class: 'badge ' + b.platform }, platformName(b.platform)),
      el('strong', {}, buildTitle(b)),
      b.pinned && el('span', { class: 'pinned' }, 'Pinned'),
    ),
    el('div', { class: 'muted' },
      [sourceLine(b), relTime(b.created), humanBytes(b.size), b.configuration].filter(Boolean).join(' · '),
    ),
    el('div', { class: 'row actions' },
      links.page && el('a', { class: 'button', href: links.page, target: '_blank', rel: 'noreferrer' }, 'Open'),
      links.page && button('Copy link', (e) => copy(links.page, e.currentTarget)),
      links.page && button('QR', () => showQR(apiPath('builds', b.id, 'qr.png'), links.page)),
      b.hasLog && button('Log', () => showLog(b)),
      button(b.pinned ? 'Unpin' : 'Pin', () =>
        act(() => api(apiPath('builds', b.id, 'pin'), { method: b.pinned ? 'DELETE' : 'POST' }))),
      button('Delete', () => {
        if (!confirm('Delete ' + buildTitle(b) + '? Its install link stops working.')) return;
        act(() => api(apiPath('builds', b.id), { method: 'DELETE' }));
      }, 'danger'),
    ),
  );
}

function projectCard(p, builds) {
  const title = p.label || p.name;
  return el('article', { class: 'project' },
    el('header', {},
      el('h2', {}, title),
      title !== p.name && el('span', { class: 'muted' }, p.name),
      el('span', { class: 'muted' }, (p.platforms || []).map(platformName).join(', ')),
    ),
    p.link && el('div', { class: 'row actions' },
      el('a', { class: 'button', href: p.link, target: '_blank', rel: 'noreferrer' }, 'Latest builds'),
      button('Copy link', (e) => copy(p.link, e.currentTarget)),
      button('QR', () => showQR(apiPath('builds', 'projects', p.name, 'qr.png'), p.link)),
      button('New link', () => {
        if (!confirm('Make a new link for ' + title + '? The old project link stops working; build links do not change.')) return;
        act(() => api(apiPath('builds', 'projects', p.name, 'rekey'), { method: 'POST' }));
      }),
    ),
    el('ul', { class: 'builds' }, ...builds.map(buildRow)),
  );
}

function statusRow(source, it) {
  return el('li', {},
    el('div', { class: 'row' },
      it.state && el('strong', { class: stateClass(it.state) }, it.state),
      it.kind && el('span', { class: 'badge' }, it.kind),
      it.url ? el('a', { href: it.url, target: '_blank', rel: 'noreferrer' }, it.title) : el('span', {}, it.title),
    ),
    el('div', { class: 'muted' }, [it.detail, it.project, source, it.updated && relTime(it.updated)].filter(Boolean).join(' · ')),
  );
}

function setError(msg) {
  const p = document.getElementById('error');
  p.textContent = msg;
  p.hidden = !msg;
}

let lastView = '';

function render(projects, builds, status) {
  const byProject = groupBuilds(builds);
  document.getElementById('projects').replaceChildren(
    ...projects.map((p) => projectCard(p, byProject.get(p.name) || [])));
  document.getElementById('empty').hidden = projects.length > 0;

  const items = [];
  for (const f of status.sources || []) {
    for (const it of f.items || []) items.push(statusRow(f.source, it));
  }
  for (const e of status.errors || []) {
    items.push(el('li', {}, el('span', { class: 'state-failed' }, e.source + ': ' + e.error)));
  }
  document.getElementById('status-items').replaceChildren(...items);
  document.getElementById('status').hidden = items.length === 0;
}

async function refresh(force = false) {
  try {
    const [projects, builds, status] = await Promise.all([
      api(apiPath('builds', 'projects')),
      api(apiPath('builds')),
      api(apiPath('status')).catch(() => ({})),
    ]);
    const view = JSON.stringify([projects, builds, status]);
    if (force || view !== lastView) {
      lastView = view;
      for (const [id, message] of [
        ['config-error', projects.configError],
        ['public-status', !projects.configError && projects.publicStatus?.reason],
        ['server-url', projects.serverURL && 'Set SLIPWAY_SERVER=' + projects.serverURL + ' in your shell.'],
      ]) {
        const line = document.getElementById(id);
        line.hidden = !message;
        line.textContent = message || '';
      }
      render((projects && projects.projects) || [], builds || [], status || {});
    }
    document.getElementById('updated').textContent = 'Updated ' + new Date().toLocaleTimeString();
    setError('');
  } catch (e) {
    setError('Could not reach slipway: ' + e.message);
  }
}

function start() {
  refresh(true);
  setInterval(() => {
    if (document.visibilityState === 'visible') refresh();
  }, POLL_MS);
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') refresh();
  });
}

if (typeof document !== 'undefined' && document.getElementById('projects')) start();
