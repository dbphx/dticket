// Service worker of "Vé của tôi" (scope /tickets, served as /tickets-sw.js with Cache-Control: no-cache): the page
// opens with no network at the gate. Install precaches the page shell (/tickets) and its built assets; the list
// and the version are written into this file at build time (vite.config.ts ticketsServiceWorker), so every
// deploy is a new worker with a new cache, and the old cache goes on activate. The page is network-first (a
// fresh shell when online), assets cache-first. API responses are never cached here (sw-policy.ts).
import { cacheName, staleCaches, swRoute, useCachedShell } from './sw-policy.js';

// replaced by the build (vite.config.ts) with {"version": "...", "files": ["/tickets", "/_web/..."]}
declare const __DT_TICKETS_SW__: { version: string; files: string[] };
const MANIFEST = __DT_TICKETS_SW__;
const CACHE = cacheName(MANIFEST.version);

// the few service-worker types this file needs (the DOM lib has none of them; webworker's clashes with DOM)
interface WaitEvent extends Event { waitUntil(p: Promise<unknown>): void }
interface FetchLikeEvent extends WaitEvent { request: Request; respondWith(r: Promise<Response>): void }
interface Scope {
  addEventListener(type: 'install' | 'activate', fn: (e: WaitEvent) => void): void;
  addEventListener(type: 'fetch', fn: (e: FetchLikeEvent) => void): void;
  skipWaiting(): Promise<void>;
  clients: { claim(): Promise<void> };
  location: Location;
}
const sw = self as unknown as Scope;

sw.addEventListener('install', (e) => {
  e.waitUntil((async () => {
    const c = await caches.open(CACHE);
    // cache: 'reload': past the HTTP cache, the files of this very deploy
    await c.addAll(MANIFEST.files.map((f) => new Request(f, { cache: 'reload', credentials: 'same-origin' })));
    await sw.skipWaiting();
  })());
});

sw.addEventListener('activate', (e) => {
  e.waitUntil((async () => {
    for (const n of staleCaches(await caches.keys(), MANIFEST.version)) await caches.delete(n);
    await sw.clients.claim();
  })());
});

sw.addEventListener('fetch', (e) => {
  const req = e.request;
  const route = swRoute(new URL(req.url), req.method, sw.location.origin, req.mode);
  if (route === 'pass') return; // the browser's own fetch: the api, other pages, other origins
  if (route === 'shell') {
    e.respondWith((async () => {
      let res: Response | null = null;
      try {
        res = await fetch(req);
      } catch {
        res = null;
      }
      if (res && !useCachedShell(res.status)) return res;
      // no network, or a 5xx from the edge: the cached shell (it then shows the saved copy of the tickets)
      const hit = await caches.match('/tickets', { cacheName: CACHE, ignoreSearch: true });
      if (hit) return hit;
      if (res) return res;
      throw new TypeError('offline and no cached page');
    })());
    return;
  }
  e.respondWith((async () => (await caches.match(req, { cacheName: CACHE })) ?? fetch(req))());
});
