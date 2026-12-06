// Service worker of "Vé của tôi" (scope /tickets, served as /tickets-sw.js with Cache-Control: no-cache): the page
// opens with no network at the gate. Install precaches the page shell (/tickets) and its built assets; the list
// and the version are written into this file at build time (vite.config.ts ticketsServiceWorker), so every
// deploy is a new worker with a new cache, and the old cache goes on activate. The same file is registered for
// /tickets and /me/tickets; each registration has its own cache (sw-policy.ts scopeTag). The page is network-first (a
// fresh shell when online, the cached one after 3 s), assets cache-first. API responses are never cached here (sw-policy.ts).
import { cacheName, scopeTag, shellAnswer, staleCaches, swRoute } from './sw-policy.js';

// replaced by the build (vite.config.ts) with {"version": "...", "files": ["/tickets", "/_web/..."]}
declare const __DT_TICKETS_SW__: { version: string; files: string[] };
const MANIFEST = __DT_TICKETS_SW__;

// the few service-worker types this file needs (the DOM lib has none of them; webworker's clashes with DOM)
interface WaitEvent extends Event { waitUntil(p: Promise<unknown>): void }
interface FetchLikeEvent extends WaitEvent { request: Request; respondWith(r: Promise<Response>): void }
interface Scope {
  addEventListener(type: 'install' | 'activate', fn: (e: WaitEvent) => void): void;
  addEventListener(type: 'fetch', fn: (e: FetchLikeEvent) => void): void;
  skipWaiting(): Promise<void>;
  clients: { claim(): Promise<void> };
  location: Location;
  registration: { scope: string };
}
const sw = self as unknown as Scope;
// one cache per registration (scope /tickets or /me/tickets) and build: the other registration's cache is never ours
const TAG = scopeTag(sw.registration.scope);
const CACHE = cacheName(MANIFEST.version, TAG);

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
    for (const n of staleCaches(await caches.keys(), MANIFEST.version, TAG)) await caches.delete(n);
    await sw.clients.claim();
  })());
});

sw.addEventListener('fetch', (e) => {
  const req = e.request;
  const route = swRoute(new URL(req.url), req.method, sw.location.origin, req.mode);
  if (route === 'pass') return; // the browser's own fetch: the api, other pages, other origins
  if (route === 'shell') {
    // network-first within SHELL_TIMEOUT_MS; no network, a 5xx or a slow network: the cached shell
    e.respondWith(shellAnswer(() => fetch(req), () => caches.match('/tickets', { cacheName: CACHE, ignoreSearch: true })));
    return;
  }
  e.respondWith((async () => (await caches.match(req, { cacheName: CACHE })) ?? fetch(req))());
});
