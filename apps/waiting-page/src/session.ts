// Per-tab session state (sessionStorage) and the `return` target. Every storage access is guarded
// (ruling 5): private mode or blocked site data must never break the page.

export const ACCESS_KEY = 'dt_access';
export const ADMISSION_KEY = 'dt_wr_admission';
/** No `return`: the buyer web's events list (apps/web; it replaced the demo checkout). */
export const DEFAULT_RETURN = '/events';

/**
 * The `#token=` hand-off (dev / e2e only). `allow` is the build flag VITE_DEV_TOKEN_FRAGMENT=1: a production
 * build never takes a token from the URL (a crafted link would sign the victim into someone else's account),
 * but it still strips the fragment so the token does not linger in the address bar or history.
 */
export function handoffToken(hash: string, allow: boolean): { token: string | null; strip: boolean } {
  const h = hash.startsWith('#') ? hash.slice(1) : hash;
  const t = h ? new URLSearchParams(h).get('token') : null;
  if (!t) return { token: null, strip: false };
  return { token: allow ? t : null, strip: true };
}

/**
 * The web login page (`/login?next=`), coming back to this waiting page URL (path + query, same origin).
 * null when this page is itself being served at the login path (/login, /signup: a gateway that falls back to
 * the waiting page for unknown paths): sending the buyer there again would nest `next` forever.
 */
export function loginTarget(loginUrl: string, pathname: string, search: string): string | null {
  const loginPath = (loginUrl.split('?')[0] ?? '').replace(/\/$/, '');
  const here = pathname.replace(/\/$/, '');
  if (here === loginPath || here === '/login' || here === '/signup') return null;
  return `${loginUrl}?next=${encodeURIComponent(pathname + search)}`;
}

export function sget(s: Storage, k: string): string | null {
  try {
    return s.getItem(k);
  } catch {
    return null;
  }
}

export function sset(s: Storage, k: string, v: string): void {
  try {
    s.setItem(k, v);
  } catch {
    // not persisted; the page still works for this view
  }
}

export function sdel(s: Storage, k: string): void {
  try {
    s.removeItem(k);
  } catch {
    // ignore
  }
}

export function memoryStorage(): Storage {
  const m = new Map<string, string>();
  return {
    get length() { return m.size; },
    clear: () => m.clear(),
    getItem: (k) => m.get(k) ?? null,
    key: (i) => [...m.keys()][i] ?? null,
    removeItem: (k) => { m.delete(k); },
    setItem: (k, v) => { m.set(k, String(v)); },
  };
}

/**
 * `return` as an absolute URL on this origin (no open redirect). The input is resolved and normalised by
 * URL first, so dot segments, backslashes and encoded dots ("/.//evil.com", "/..\\evil.com",
 * "/%2e//evil.com") are judged by what they become; a path that ends up starting with "//" is refused
 * too, and the absolute form is returned so the browser can never read it as protocol-relative.
 */
export function safeReturn(raw: string | null, origin: string): string {
  const fallback = new URL(DEFAULT_RETURN, origin).href;
  if (!raw) return fallback;
  let u: URL;
  try {
    u = new URL(raw, origin);
  } catch {
    return fallback;
  }
  if (u.origin !== origin || (u.protocol !== 'http:' && u.protocol !== 'https:')) return fallback;
  if (u.pathname.startsWith('//') || u.pathname.includes('\\')) return fallback;
  return u.origin + u.pathname + u.search + u.hash;
}

/** The event page of a checkout `return` (absolute, from safeReturn): `/checkout/{slug}` → `/events/{slug}`; else null. */
export function eventPageOf(ret: string): string | null {
  let u: URL;
  try {
    u = new URL(ret);
  } catch {
    return null;
  }
  const m = /^\/checkout\/([a-z0-9]+(?:-[a-z0-9]+)*)\/?$/.exec(u.pathname);
  return m ? `${u.origin}/events/${m[1]}` : null;
}

/** `sub` of a JWT (the access token), without verification: only used to key client-side state. */
export function tokenSubject(jwt: string | null | undefined): string | null {
  if (!jwt) return null;
  try {
    const b64 = jwt.split('.')[1]!.replace(/-/g, '+').replace(/_/g, '/');
    const p = JSON.parse(atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4))) as { sub?: unknown };
    return typeof p.sub === 'string' && p.sub ? p.sub : null;
  } catch {
    return null;
  }
}

export interface StoredAdmission { admission: string; expiresAt: string }

/** The admission this tab was handed, if still live; an expired, unreadable or undated one is cleared. */
export function readAdmission(s: Storage, nowMs: number): StoredAdmission | null {
  const raw = sget(s, ADMISSION_KEY);
  if (raw === null) return null;
  try {
    const v = JSON.parse(raw) as Partial<StoredAdmission> | null;
    const exp = typeof v?.expiresAt === 'string' ? Date.parse(v.expiresAt) : Number.NaN;
    if (v && typeof v.admission === 'string' && Number.isFinite(exp) && exp > nowMs) {
      return { admission: v.admission, expiresAt: v.expiresAt! };
    }
  } catch {
    // unreadable: drop it
  }
  sdel(s, ADMISSION_KEY);
  return null;
}

/** Read and clear: an admission is handed to checkout once. */
export function takeAdmission(s: Storage, nowMs: number): StoredAdmission | null {
  const a = readAdmission(s, nowMs);
  sdel(s, ADMISSION_KEY);
  return a;
}

export function purgeExpiredAdmission(s: Storage, nowMs: number): void {
  readAdmission(s, nowMs);
}
