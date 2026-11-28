import { describe, expect, it, vi } from 'vitest';
import { LANG_KEY, chosenLang, langSwitch } from '../src/lang.js';

describe('VI / EN switch (Vietnamese by default)', () => {
  it('Vietnamese unless English was picked', () => {
    expect(chosenLang(() => null)).toBe('vi');
    expect(chosenLang(() => 'en')).toBe('en');
    expect(chosenLang(() => 'fr')).toBe('vi');
  });
  it('the switch offers the other language, stores it and reloads', () => {
    const write = vi.fn();
    const reload = vi.fn();
    const b = langSwitch(document, 'vi', { write, reload });
    expect(b.textContent).toBe('EN');
    expect(b.getAttribute('aria-label')).toBe('Switch to English');
    b.click();
    expect(write).toHaveBeenCalledWith(LANG_KEY, 'en');
    expect(reload).toHaveBeenCalledOnce();
    expect(langSwitch(document, 'en', { write, reload }).textContent).toBe('VI');
  });
});
