import { describe, expect, it } from 'vitest';
import { currentTrigger, trackTriggers, withBusy } from '../src/busy.js';

// The write guard must find the clicked button from the event, not from document.activeElement (Safari leaves
// focus where it was when a button is clicked).
describe('admin double-submit guard', () => {
  trackTriggers(document);

  it('a click: the clicked button is the trigger even when focus is elsewhere, and stays off until the write ends', async () => {
    document.body.innerHTML = '<input id="other"><button id="save" type="button"><span id="inner">Lưu</span></button>';
    const save = document.getElementById('save') as HTMLButtonElement;
    (document.getElementById('other') as HTMLInputElement).focus(); // what Safari leaves as activeElement
    let release!: () => void;
    let seen: HTMLButtonElement | null = null;
    let calls = 0;
    let running: Promise<unknown> | null = null;
    save.addEventListener('click', () => {
      seen = currentTrigger();
      calls++;
      running = withBusy(seen, () => new Promise<void>((r) => { release = r; }));
    });
    document.getElementById('inner')!.click(); // a click on the label inside the button
    expect(document.activeElement?.id).toBe('other');
    expect(seen).toBe(save);
    expect(save.disabled).toBe(true);
    expect(save.getAttribute('aria-busy')).toBe('true');
    save.click(); // a disabled button gets no second click
    expect(calls).toBe(1);
    release();
    await running;
    expect(save.disabled).toBe(false);
    expect(save.hasAttribute('aria-busy')).toBe(false);
  });

  it('a form submit (Enter in a field): the form\'s submit button', () => {
    document.body.innerHTML = '<form id="f"><input id="name"><button id="go">Tạo</button></form>';
    let seen: HTMLButtonElement | null = null;
    const form = document.getElementById('f') as HTMLFormElement;
    form.addEventListener('submit', (e) => { e.preventDefault(); seen = currentTrigger(); });
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    expect(seen).toBe(document.getElementById('go'));
  });

  it('the trigger is only for that event: a write started later finds none', async () => {
    document.body.innerHTML = '<button id="b" type="button">x</button>';
    (document.getElementById('b') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(currentTrigger()).toBeNull();
  });

  it('the button comes back even when the write fails', async () => {
    document.body.innerHTML = '<button id="b" type="button">x</button>';
    const b = document.getElementById('b') as HTMLButtonElement;
    await expect(withBusy(b, async () => { throw new Error('503'); })).rejects.toThrow('503');
    expect(b.disabled).toBe(false);
  });
});
