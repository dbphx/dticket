// Double-submit guard for the backoffice's writes. The button that started a write stays disabled until the API
// answers. The button is taken from the click / submit event itself, not from document.activeElement: Safari does
// not focus a button when it is clicked, so activeElement would be <body> (or another field) there.

let trigger: HTMLButtonElement | null = null;
let installed: Document | null = null;

/** Records which button the current click or form submit came from, for the length of that event's task. */
export function trackTriggers(doc: Document = document): void {
  if (installed === doc) return;
  installed = doc;
  const remember = (b: HTMLButtonElement | null) => {
    trigger = b;
    // only for the handlers of this event: a write started later is not this button's
    setTimeout(() => { if (trigger === b) trigger = null; }, 0);
  };
  doc.addEventListener('click', (e) => {
    const t = e.target;
    remember(t instanceof Element ? t.closest('button') : null);
  }, true);
  doc.addEventListener('submit', (e) => {
    const s = (e as SubmitEvent).submitter;
    const form = e.target instanceof HTMLFormElement ? e.target : null;
    remember(s instanceof HTMLButtonElement ? s : form?.querySelector<HTMLButtonElement>('button[type="submit"], button:not([type])') ?? null);
  }, true);
}

/** The button whose click / submit is being handled right now, if any (and not already disabled). */
export function currentTrigger(): HTMLButtonElement | null {
  return trigger && !trigger.disabled ? trigger : null;
}

/** Runs `fn` with `btn` disabled and aria-busy; puts the button back however `fn` ends. */
export async function withBusy<T>(btn: HTMLButtonElement | null, fn: () => Promise<T>): Promise<T> {
  if (btn) { btn.disabled = true; btn.setAttribute('aria-busy', 'true'); }
  try {
    return await fn();
  } finally {
    if (btn) { btn.disabled = false; btn.removeAttribute('aria-busy'); }
  }
}
