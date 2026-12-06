// The page language: Vietnamese unless the buyer picked English with the language flag (no guessing from the
// browser). Kept in localStorage under one key shared by the buyer site and the waiting room (same origin).

import { langMenu } from './lang-menu.js';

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

/**
 * The language control (lang-menu.ts): the current language's flag opens a menu "Tiếng Việt" / "English"; picking
 * the other one stores it and reloads the page.
 */
export function langSwitch(doc: Document, current: Lang, opts: { write?: (k: string, v: string) => void; reload?: () => void } = {}): HTMLElement {
  return langMenu(doc, current, (next) => {
    (opts.write ?? safeWrite)(LANG_KEY, next);
    (opts.reload ?? (() => location.reload()))();
  });
}
