// Service worker of the check-in PWA (scope /checkin/, served as /checkin/sw.js with Cache-Control: no-cache):
// the app opens with no network at the gate. Install precaches the shell and every built file; the list and the
// version are written into this file at build time (vite.config.ts), so each deploy is a new worker and a new
// cache, and the old cache goes on activate. The shell is network-first (a fresh page when online), assets
// cache-first. API answers are never cached here: the tickets live in IndexedDB.
import { cacheName, staleCaches, swRoute, useCachedShell } from './sw-policy.js';

// replaced by the build with {"version": "...", "files": ["/checkin/", "/checkin/assets/..."]}
declare const __DT_CHECKIN_SW__: { version: string; files: string[] };
const MANIFEST = __DT_CHECKIN_SW__;
const CACHE = cacheName(MANIFEST.version);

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
  if (route === 'pass') return;
  if (route === 'shell') {
    e.respondWith((async () => {
      let res: Response | null = null;
      try {
        res = await fetch(req);
      } catch {
        res = null;
      }
      if (res && !useCachedShell(res.status)) return res;
      const hit = await caches.match('/checkin/', { cacheName: CACHE, ignoreSearch: true });
      if (hit) return hit;
      if (res) return res;
      throw new TypeError('offline and no cached page');
    })());
    return;
  }
  e.respondWith((async () => {
    const hit = await caches.match(req, { cacheName: CACHE });
    if (hit) return hit;
    const res = await fetch(req);
    if (res.ok) (await caches.open(CACHE)).put(req, res.clone()).catch(() => undefined);
    return res;
  })());
});
