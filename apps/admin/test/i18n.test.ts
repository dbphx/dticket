// @vitest-environment jsdom
// The backoffice dictionaries (GO-API-137): VI and EN hold the same keys, no value is empty, and switching the
// language changes what the helpers say (texts, errors, dates, money), sets <html lang> and is remembered.
import { afterEach, describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { errorMessage, formatVnTime, formatVnd, statusLabel } from '../src/format.js';
import { EN, LANG_KEY, VI, chosenLang, lang, locale, onLangChange, setLang, t } from '../src/i18n.js';
import { saleAction } from '../src/sale.js';
import { formatMs, formatVnInstant } from '../src/trace.js';
import { liveLines, queueStatus } from '../src/waitingroom.js';

afterEach(() => {
  setLang('vi', { persist: false });
  localStorage.clear();
});

describe('the dictionaries', () => {
  it('VI and EN have exactly the same keys', () => {
    const vi = Object.keys(VI).sort();
    const en = Object.keys(EN).sort();
    expect(en.filter((k) => !vi.includes(k))).toEqual([]);
    expect(vi.filter((k) => !en.includes(k))).toEqual([]);
    expect(en).toEqual(vi);
  });

  it('no value is empty, and a function takes the same arguments in both languages and says something', () => {
    for (const [name, d] of [['VI', VI], ['EN', EN]] as const) {
      for (const [k, v] of Object.entries(d) as [string, unknown][]) {
        const other = (name === 'VI' ? EN : VI) as Record<string, unknown>;
        expect(typeof v, `${name} ${k}`).toBe(typeof other[k]);
        if (typeof v === 'function') {
          expect(v.length, `${name} ${k} arity`).toBe((other[k] as (...a: unknown[]) => string).length);
          const out = (v as (...a: unknown[]) => string)(...Array.from({ length: v.length }, () => 2));
          expect(typeof out, `${name} ${k}`).toBe('string');
          expect(out.trim(), `${name} ${k}`).not.toBe('');
          expect(out, `${name} ${k}`).not.toContain('undefined');
        } else {
          expect(typeof v, `${name} ${k}`).toBe('string');
          expect((v as string).trim(), `${name} ${k}`).not.toBe('');
        }
      }
    }
  });

  it('the English dictionary is English: no Vietnamese diacritics in it', () => {
    const vn = /[ạảãàáâậầấẩẫăắằặẳẵđêềếệểễôồốộổỗơờớợởỡưừứựửữìíịỉĩòóọỏõùúụủũỳýỵỷỹ]/i;
    for (const [k, v] of Object.entries(EN) as [string, unknown][]) {
      const text = typeof v === 'function' ? (v as (...a: unknown[]) => string)(...Array.from({ length: v.length }, () => 1)) : String(v);
      expect(vn.test(text), `EN ${k}: ${text}`).toBe(false);
    }
  });
});

describe('the chosen language', () => {
  it('is Vietnamese by default, and when storage fails', () => {
    expect(lang()).toBe('vi');
    expect(locale()).toBe('vi-VN');
    expect(chosenLang(() => null)).toBe('vi');
    expect(chosenLang(() => 'fr')).toBe('vi');
    expect(chosenLang(() => { throw new Error('denied'); })).toBe('vi');
    expect(chosenLang(() => 'en')).toBe('en');
    expect(t('nav.events')).toBe('Sự kiện');
  });

  it('switching to English remembers it, sets <html lang> and the title, and tells the listeners', () => {
    const seen: string[] = [];
    const off = onLangChange((l) => seen.push(l));
    setLang('en');
    off();
    expect(lang()).toBe('en');
    expect(localStorage.getItem(LANG_KEY)).toBe('en');
    expect(document.documentElement.lang).toBe('en');
    expect(document.title).toBe('DTicket · Event admin');
    expect(seen).toEqual(['en']);
    expect(t('nav.events')).toBe('Events');
    expect(t('events.sold', 3, 10)).toBe('Sold 3 / 10');
    setLang('vi', { persist: false });
    expect(document.documentElement.lang).toBe('vi');
    expect(document.title).toBe('DTicket · Quản trị sự kiện');
  });
});

describe('the helpers in English', () => {
  it('statuses, errors and the stop-sale button', () => {
    setLang('en', { persist: false });
    expect(statusLabel('ON_SALE')).toBe('On sale');
    expect(statusLabel('SOMETHING_NEW')).toBe('SOMETHING_NEW');
    expect(errorMessage(new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 15))).toBe('The system is overloaded, try again in 15 seconds.');
    expect(errorMessage(new ApiError(429, 'HTTP_429'))).toBe('Too many actions, try again in a few minutes.');
    expect(errorMessage(new ApiError(409, 'PUBLISH_PRECONDITION', { missing: ['SCHEDULED_SHOW', 'COVER'] })))
      .toBe('Cannot publish yet, still missing: at least one show, a cover image.');
    expect(errorMessage(new Error('Failed to fetch'))).toBe('Lost connection to the server, try again.');
    expect(saleAction({ status: 'ON_SALE' })?.label).toBe('Stop sale (sold out)');
  });

  it('dates and money follow the language', () => {
    expect(formatVnTime('2026-12-01T12:30:00Z')).toBe('19:30 · 01/12/2026');
    expect(formatVnd(1500000)).toMatch(/1\.500\.000/);
    expect(formatMs(1234)).toBe('1,2 s');
    setLang('en', { persist: false });
    expect(locale()).toBe('en-US');
    expect(formatVnTime('2026-12-01T12:30:00Z')).toBe('Dec 1, 2026, 19:30');
    expect(formatVnd(1500000)).toBe('₫1,500,000');
    expect(formatVnInstant('2026-12-04T03:02:03.123Z')).toBe('10:02:03.123 · Dec 4, 2026');
    expect(formatMs(1234)).toBe('1.2 s');
  });

  it('the waiting room status lines', () => {
    setLang('en', { persist: false });
    expect(queueStatus(undefined, { state: 'ACTIVE', hardPause: false }).text).toBe('Queue: Calling');
    expect(liveLines({ waiting: 4, activeAdmissions: 2, carried: 1, maxActive: 10 }, { maxActive: null, rate: 1 }))
      .toEqual({ waiting: 'Waiting: 4', buying: 'Buying: 3 / 10', split: 'through the queue: 2 · in before it was on: 1' });
  });
});
