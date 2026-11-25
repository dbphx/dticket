// Guarded Web Storage (same rule as the waiting page, ruling 5): private mode or blocked site data must
// never break a page.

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

/** This tab's sessionStorage, or an in-memory stand-in when it is not available. */
export function tabStorage(): Storage {
  try {
    const s = window.sessionStorage;
    s.getItem('');
    return s;
  } catch {
    return memoryStorage();
  }
}

/** This browser's localStorage, or an in-memory stand-in when it is not available. */
export function localStore(): Storage {
  try {
    const s = window.localStorage;
    s.getItem('');
    return s;
  } catch {
    return memoryStorage();
  }
}
