// What every page shares: strings, the api client on this tab's storage, the top bar.
import { clearBuyerState } from './admission.js';
import { Api } from './api.js';
import { catchUnexpected, watchErrors } from './error-visible.js';
import { pickStrings, unexpectedMessage, type Strings } from './i18n.js';
import { chosenLang, langSwitch } from './lang.js';
import { loginUrl, MANAGE_TICKETS_URL, signupUrl } from './nav.js';
import { forgetMine } from './my-tickets-store.js';
import { localStore, tabStorage } from './storage.js';
import { type Me } from './account.js';
import { accountMenu } from './account-menu.js';
import { setupUrl } from './setup.js';
import { clampAll } from './clamp.js';

export interface Shell { t: Strings; api: Api; storage: Storage; signedIn: Promise<boolean>; me: () => Promise<Me | null> }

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

export type Page = 'login' | 'events' | 'event' | 'checkout' | 'payment-result' | 'account' | 'tickets';

export function shell(page: Page, title: string): Shell {
  const lang = chosenLang();
  const t = pickStrings(lang);
  const storage = tabStorage();
  const api = new Api({ storage });
  document.documentElement.lang = t.lang;
  document.title = `${title} — DTicket`;
  // every page: an error is seen also when its place is scrolled away or covered, and a failure nobody caught
  // still tells the buyer (error-visible.ts)
  const errors = watchErrors(document, { closeLabel: t.closeError });
  if (errors) catchUnexpected(window, errors, (e) => unexpectedMessage(t, e));

  const nav = $('nav');
  // who is signed in (GET /v1/me), read once for the page's life
  let me: Promise<Me | null> | null = null;
  const loadMe = () => (me ??= api.call<Me>('GET', '/v1/me', { auth: true }).then((r) => r.data, () => null));
  /** 'unknown' until a cookie-only session is known (no flash of "Đăng nhập" for a signed-in buyer). */
  const renderNav = (state: 'in' | 'out' | 'unknown') => {
    nav.replaceChildren();
    const events = el('a', { href: '/events', text: t.nav.events });
    if (page === 'events') events.setAttribute('aria-current', 'page');
    nav.append(events);
    nav.append(langSwitch(document, lang)); // the language flag, every page
    if (page === 'login' || state === 'unknown') return;
    if (state === 'in') {
      const out = el('button', { type: 'button', id: 'logout', text: t.nav.logout });
      out.addEventListener('click', async () => {
        out.setAttribute('disabled', '');
        await api.logout();
        clearBuyerState(storage);
        forgetMine(localStore()); // the QR codes stay with their owner, not on a shared browser
        location.assign('/events');
      });
      // "Quản lý vé": the tickets with their QR (also offline) and the orders (tickets-page.ts, /me/tickets)
      const mine = el('a', { href: MANAGE_TICKETS_URL, id: 'tickets-link', text: t.nav.manageTickets });
      if (page === 'tickets') mine.setAttribute('aria-current', 'page');
      // "Tài khoản": the account page (profile, password)
      const acct = el('a', { href: '/account', id: 'account-link', text: t.nav.account });
      if (page === 'account') acct.setAttribute('aria-current', 'page');
      // an account still without username / password: a quiet reminder (the setup page is never forced on a
      // buyer who is paying, setup.ts)
      const finish = el('span', { class: 'finish-slot' });
      // the avatar and name open the menu: Quản lý vé, Tài khoản, Đăng xuất (account-menu.ts)
      const menu = accountMenu(document, [mine, acct, out], { fallback: t.nav.account, menuLabel: t.nav.accountMenu });
      nav.append(finish, menu.root);
      void loadMe().then((m) => {
        if (menu.root.isConnected) menu.setMe(m);
        if (finish.isConnected && m?.profileComplete === false && page !== 'account') {
          finish.replaceChildren(el('a', { href: setupUrl(location.pathname + location.search), id: 'finish-account', class: 'nav-cta', text: t.nav.finishAccount }));
        }
      });
    } else {
      const here = location.pathname + location.search;
      nav.append(
        el('a', { href: loginUrl(here), id: 'login-link', text: t.nav.login }),
        el('a', { href: signupUrl(here), id: 'signup-link', class: 'nav-cta', text: t.nav.signup }),
      );
    }
  };
  clampAll(document); // long hints / leads in the markup: "…" with the whole text on hover, tap or focus
  const known = !!api.token() || page === 'login';
  renderNav(api.token() ? 'in' : known ? 'out' : 'unknown');
  // signedIn: settles once the session is known (a token in this tab, or the cookie refresh answered); the bar
  // shows the signed-in or signed-out links only then
  const signedIn: Promise<boolean> = known
    ? Promise.resolve(!!api.token())
    : api.refresh().then((ok) => { renderNav(ok ? 'in' : 'out'); return ok; }, () => { renderNav('out'); return false; });
  return { t, api, storage, signedIn, me: loadMe };
}
