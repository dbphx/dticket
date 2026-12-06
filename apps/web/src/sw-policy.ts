// What the /tickets service worker (tickets-sw.ts) does with a request: the page shell and the built assets
// come from its precache when the network is gone; everything else — the api above all (the tickets JSON lives
// in localStorage, dt_my_tickets_v1, never in a SW cache), other origins, writes — goes to the network untouched.

export const CACHE_PREFIX = 'dt-tickets-';

const SHELL_PATHS = new Set(['/tickets', '/tickets/', '/me/tickets', '/me/tickets/']);

export type SwRoute = 'shell' | 'asset' | 'pass';

export function swRoute(url: URL, method: string, origin: string, mode: RequestMode): SwRoute {
  if (method !== 'GET' || url.origin !== origin) return 'pass';
  // the page has two addresses (GO-API-144): /tickets and /me/tickets ("Quản lý vé"), one cached shell (/tickets)
  if (mode === 'navigate' && SHELL_PATHS.has(url.pathname)) return 'shell';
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

/**
 * The worker is registered twice (GO-API-144): scope /tickets (the ticket e-mail's link) and /me/tickets ("Quản lý
 * vé"). Each registration updates and activates on its own, so each keeps its own cache: one registration's activate
 * must never delete the cache the other one (maybe still the previous build) serves offline.
 */
export type ScopeTag = 'tickets' | 'me-tickets';

/** The tag of a registration scope ("https://…/me/tickets" → me-tickets; anything else → tickets). */
export function scopeTag(scope: string): ScopeTag {
  let path = scope;
  try { path = new URL(scope).pathname; } catch { /* a bare path */ }
  return path.replace(/\/$/, '') === '/me/tickets' ? 'me-tickets' : 'tickets';
}

/** The cache of one build for one registration (its version: a hash of the page and its assets). */
export function cacheName(version: string, tag: ScopeTag = 'tickets'): string {
  return `${CACHE_PREFIX}${tag}-${version}`;
}

/** Caches named before GO-API-144 (one registration, dt-tickets-<version>): the /tickets worker's own old ones. */
const LEGACY = /^dt-tickets-[0-9a-f]{16}$/;

/**
 * This registration's caches of other builds (removed on activate). The other registration's caches, whatever their
 * build, and caches of anything else are left alone.
 */
export function staleCaches(names: readonly string[], version: string, tag: ScopeTag = 'tickets'): string[] {
  const own = `${CACHE_PREFIX}${tag}-`;
  return names.filter((n) => (n.startsWith(own) && n !== cacheName(version, tag)) || (tag === 'tickets' && LEGACY.test(n)));
}

/** How long a navigation waits for the network before the cached shell answers (venue "lie-fi"). */
export const SHELL_TIMEOUT_MS = 3_000;

/**
 * The page shell, network-first with a timeout: the network's answer when it comes within timeoutMs and is not a
 * 5xx (useCachedShell); else the cached shell; with no cached shell, whatever the network ends up answering (a
 * slow network then still gets the page). The network fetch is not aborted on timeout, only no longer waited for.
 */
export async function shellAnswer(network: () => Promise<Response>, cached: () => Promise<Response | undefined>,
  timeoutMs = SHELL_TIMEOUT_MS): Promise<Response> {
  const net = network().then((r) => r, () => null);
  let timer: ReturnType<typeof setTimeout> | undefined;
  const late = new Promise<'timeout'>((res) => { timer = setTimeout(() => res('timeout'), timeoutMs); });
  const first = await Promise.race([net, late]);
  clearTimeout(timer);
  if (first !== 'timeout' && first && !useCachedShell(first.status)) return first;
  const hit = await cached();
  if (hit) return hit;
  const res = first === 'timeout' ? await net : first;
  if (res) return res;
  throw new TypeError('offline and no cached page');
}
