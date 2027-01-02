// The remote build page's service worker. It shows the notifications slipway
// pushes and opens the page they point at. It caches nothing: the page is
// only useful while the Mac that serves it is reachable.

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (event) => event.waitUntil(self.clients.claim()));

// inScope is u if it is under this worker's scope (the page's /c/<key>/),
// else the scope itself, so a payload can only open the page.
function inScope(u) {
  const scope = self.registration.scope;
  try {
    const url = new URL(u, scope);
    if (url.href.startsWith(scope)) return url.href;
  } catch {}
  return scope;
}

self.addEventListener('push', (event) => {
  let data = {};
  try {
    data = event.data ? event.data.json() : {};
  } catch {}
  const options = { body: data.body || '', data: { url: inScope(data.url) } };
  if (data.tag) options.tag = String(data.tag);
  // A push must always show a notification: iOS revokes the subscription
  // of a page that receives pushes without showing them.
  event.waitUntil(self.registration.showNotification(data.title || 'Build finished', options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const url = inScope(event.notification.data && event.notification.data.url);
  event.waitUntil((async () => {
    const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
    for (const c of windows) {
      if (!c.url.startsWith(self.registration.scope)) continue;
      // The open page shows the job itself; a page that does not answer
      // still comes to the front on the job it was on.
      c.postMessage({ open: url });
      if ('focus' in c) return c.focus();
    }
    return self.clients.openWindow(url);
  })());
});
