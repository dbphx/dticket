import { beforeEach, describe, expect, it } from 'vitest';
import { memoryStorage } from '../src/storage.js';
import { tablist } from '../src/tabs.js';

function dom(): HTMLElement {
  document.body.innerHTML = `
    <div role="tablist" id="tabs">
      <button role="tab" id="t-a" data-tab="a" aria-controls="p-a">A</button>
      <button role="tab" id="t-b" data-tab="b" aria-controls="p-b">B</button>
    </div>
    <div role="tabpanel" id="p-a"></div><div role="tabpanel" id="p-b"></div>`;
  return document.getElementById('tabs')!;
}
const tab = (id: string) => document.getElementById(id) as HTMLButtonElement;
const panel = (id: string) => document.getElementById(id)!;
const key = (el: HTMLElement, k: string) => el.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true }));

describe('tab list', () => {
  beforeEach(() => { document.body.innerHTML = ''; });

  it('starts on the fallback: one tab selected, its panel shown, one tab stop', () => {
    const tabs = tablist(dom(), { fallback: 'a' });
    expect(tabs.current()).toBe('a');
    expect(tab('t-a').getAttribute('aria-selected')).toBe('true');
    expect(tab('t-b').getAttribute('aria-selected')).toBe('false');
    expect(tab('t-a').tabIndex).toBe(0);
    expect(tab('t-b').tabIndex).toBe(-1);
    expect(panel('p-a').hidden).toBe(false);
    expect(panel('p-b').hidden).toBe(true);
  });

  it('arrow keys, Home and End move the selection and the focus (wrapping)', () => {
    const tabs = tablist(dom(), { fallback: 'a' });
    key(tab('t-a'), 'ArrowRight');
    expect(tabs.current()).toBe('b');
    expect(document.activeElement).toBe(tab('t-b'));
    expect(panel('p-b').hidden).toBe(false);
    key(tab('t-b'), 'ArrowRight');
    expect(tabs.current()).toBe('a');
    key(tab('t-a'), 'ArrowLeft');
    expect(tabs.current()).toBe('b');
    key(tab('t-b'), 'Home');
    expect(tabs.current()).toBe('a');
    key(tab('t-a'), 'End');
    expect(tabs.current()).toBe('b');
  });

  it('remembers the buyer\'s choice; an explicit initial tab wins for this view only', () => {
    const storage = memoryStorage();
    let tabs = tablist(dom(), { fallback: 'a', storage, key: 'k' });
    tab('t-b').click();
    expect(storage.getItem('k')).toBe('b');
    tabs = tablist(dom(), { fallback: 'a', storage, key: 'k' });
    expect(tabs.current()).toBe('b');
    storage.setItem('k', 'a');
    tabs = tablist(dom(), { fallback: 'a', storage, key: 'k', initial: 'b' });
    expect(tabs.current()).toBe('b');
    expect(storage.getItem('k')).toBe('a'); // not stored
    storage.setItem('k', 'zzz'); // unknown: the fallback
    expect(tablist(dom(), { fallback: 'a', storage, key: 'k' }).current()).toBe('a');
  });

  it('a storage that throws only forgets the choice', () => {
    const broken = { getItem: () => { throw new Error('denied'); }, setItem: () => { throw new Error('denied'); } } as unknown as Storage;
    const tabs = tablist(dom(), { fallback: 'a', storage: broken, key: 'k' });
    tab('t-b').click();
    expect(tabs.current()).toBe('b');
  });
});
