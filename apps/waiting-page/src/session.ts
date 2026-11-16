// Per-tab session state (sessionStorage) and the `return` target. Every storage access is guarded
// (ruling 5): private mode or blocked site data must never break the page.

export const ACCESS_KEY = 'dt_access';
export const ADMISSION_KEY = 'dt_wr_admission';
export const DEFAULT_RETURN = '/demo-checkout.html';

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

/** `return` must stay on this origin (no open redirect); anything else falls back to the demo checkout. */
export function safeReturn(raw: string | null, origin: string): string {
  if (!raw) return DEFAULT_RETURN;
  if (raw.startsWith('//') || raw.startsWith('/\\')) return DEFAULT_RETURN;
  try {
    const u = new URL(raw, origin);
    if (u.origin !== origin || (u.protocol !== 'http:' && u.protocol !== 'https:')) return DEFAULT_RETURN;
    return u.pathname + u.search + u.hash;
  } catch {
    return DEFAULT_RETURN;
  }
}
