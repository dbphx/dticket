// What every page shares: strings, the api client on this tab's storage, the top bar.
import { clearBuyerState } from './admission.js';
import { Api } from './api.js';
import { pickStrings, type Strings } from './i18n.js';
import { loginUrl, signupUrl } from './nav.js';
import { tabStorage } from './storage.js';

export interface Shell { t: Strings; api: Api; storage: Storage; signedIn: Promise<boolean> }

export function $(id: string): HTMLElement {
  const el = document.getElementById(id);
  if (!el) throw new Error(`#${id} missing`);
  return el;
}

export function el<K extends keyof HTMLElementTagNameMap>(tag: K, props: Partial<Record<string, string>> = {}, ...kids: Array<Node | string>): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v === undefined) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else e.setAttribute(k, v);
  }
  e.append(...kids);
  return e;
}

export function shell(page: 'login' | 'events' | 'event' | 'checkout' | 'payment-result', title: string): Shell {
  const t = pickStrings(navigator.language);
  const storage = tabStorage();
  const api = new Api({ storage });
  document.documentElement.lang = t.lang;
  document.title = `${title} — DTicket`;

  const nav = $('nav');
  const renderNav = () => {
    nav.replaceChildren();
    const events = el('a', { href: '/events', text: t.nav.events });
    if (page === 'events') events.setAttribute('aria-current', 'page');
    nav.append(events);
    if (page === 'login') return;
    if (api.token()) {
      const out = el('button', { type: 'button', id: 'logout', text: t.nav.logout });
      out.addEventListener('click', async () => {
        out.setAttribute('disabled', '');
        await api.logout();
        clearBuyerState(storage);
        location.assign('/events');
      });
      nav.append(out);
    } else {
      const here = location.pathname + location.search;
      nav.append(
        el('a', { href: loginUrl(here), id: 'login-link', text: t.nav.login }),
        el('a', { href: signupUrl(here), id: 'signup-link', text: t.nav.signup }),
      );
    }
  };
  renderNav();
  // signed in through the refresh cookie only (new tab): show it once the silent refresh succeeds
  // signedIn: settles once the session is known (a token in this tab, or the cookie refresh answered)
  const signedIn: Promise<boolean> = api.token() || page === 'login'
    ? Promise.resolve(!!api.token())
    : api.refresh().then((ok) => { if (ok) renderNav(); return ok; }, () => false);
  return { t, api, storage, signedIn };
}
