// What the /tickets service worker (tickets-sw.ts) does with a request: the page shell and the built assets
// come from its precache when the network is gone; everything else — the api above all (the tickets JSON lives
// in localStorage, dt_my_tickets_v1, never in a SW cache), other origins, writes — goes to the network untouched.

export const CACHE_PREFIX = 'dt-tickets-';

export type SwRoute = 'shell' | 'asset' | 'pass';

export function swRoute(url: URL, method: string, origin: string, mode: RequestMode): SwRoute {
  if (method !== 'GET' || url.origin !== origin) return 'pass';
  if (mode === 'navigate' && (url.pathname === '/tickets' || url.pathname === '/tickets/')) return 'shell';
  if (url.pathname.startsWith('/_web/')) return 'asset';
  return 'pass';
}

/**
 * The page shell's network answer (null: the fetch threw, no network) → serve the cached shell instead? Yes when
 * there is no answer or the edge answers 5xx (a gateway down at the venue must not hide the tickets).
 */
export function useCachedShell(status: number | null): boolean {
  return status === null || status >= 500;
}

/** The cache of one build (its version: a hash of the page and its assets). */
export function cacheName(version: string): string {
  return CACHE_PREFIX + version;
}

/** This worker's caches of other builds (removed on activate); caches of anything else are left alone. */
export function staleCaches(names: readonly string[], version: string): string[] {
  return names.filter((n) => n.startsWith(CACHE_PREFIX) && n !== cacheName(version));
}
