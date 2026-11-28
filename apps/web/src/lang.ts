// The page language: Vietnamese unless the buyer picked English with the VI / EN switch (no guessing from the
// browser). Kept in localStorage under one key shared by the buyer site and the waiting room (same origin).

export const LANG_KEY = 'dt_lang';
export type Lang = 'vi' | 'en';

/** The chosen language; Vietnamese by default and on any storage failure. */
export function chosenLang(read: (key: string) => string | null = safeRead): Lang {
  return read(LANG_KEY) === 'en' ? 'en' : 'vi';
}

function safeRead(key: string): string | null {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
}

function safeWrite(key: string, v: string): void {
  try {
    localStorage.setItem(key, v);
  } catch {
    // private mode: the switch still works for this page view
  }
}

/** The VI / EN switch: shows the other language; picking it stores the choice and reloads the page. */
export function langSwitch(doc: Document, current: Lang, opts: { write?: (k: string, v: string) => void; reload?: () => void } = {}): HTMLButtonElement {
  const next: Lang = current === 'vi' ? 'en' : 'vi';
  const b = doc.createElement('button');
  b.type = 'button';
  b.id = 'lang-switch';
  b.className = 'lang-switch';
  b.textContent = next.toUpperCase();
  b.lang = next;
  b.setAttribute('aria-label', next === 'en' ? 'Switch to English' : 'Chuyển sang tiếng Việt');
  b.addEventListener('click', () => {
    (opts.write ?? safeWrite)(LANG_KEY, next);
    (opts.reload ?? (() => location.reload()))();
  });
  return b;
}
