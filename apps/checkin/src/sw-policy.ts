// What the check-in service worker (sw.ts, scope /checkin/) does with a request: the app shell and the built
// assets come from its precache when the gate has no network; the api and everything else go to the network.
export const CACHE_PREFIX = 'dt-checkin-';
export const SCOPE = '/checkin/';

export type SwRoute = 'shell' | 'asset' | 'pass';

export function swRoute(url: URL, method: string, origin: string, mode: RequestMode): SwRoute {
  if (method !== 'GET' || url.origin !== origin) return 'pass';
  const p = url.pathname;
  if (mode === 'navigate' && (p === SCOPE || p === '/checkin' || p === `${SCOPE}index.html`)) return 'shell';
  if (p.startsWith(`${SCOPE}assets/`) || p === `${SCOPE}manifest.webmanifest` || p === `${SCOPE}icon.svg`) return 'asset';
  return 'pass';
}

/** The shell's network answer (null: no network) → serve the cached shell? Also when the edge answers 5xx. */
export function useCachedShell(status: number | null): boolean {
  return status === null || status >= 500;
}

export function cacheName(version: string): string { return CACHE_PREFIX + version; }

export function staleCaches(names: readonly string[], version: string): string[] {
  return names.filter((n) => n.startsWith(CACHE_PREFIX) && n !== cacheName(version));
}
