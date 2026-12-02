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
