// The backoffice top bar (GO-API-137): the DTicket mark and the main sections as tabs on the left; the VI / EN switch
// and the signed-in staff (avatar with initials, name or id, role, and a menu with "Đổi người dùng" / "Đăng xuất") on
// the right. At 640 px and below the tabs fold into a menu button.
//
// Who is signed in comes from a StaffSource. Today it is the dev mock (the X-Dev-Staff id kept in sessionStorage, no
// name, role "Nhân viên (dev)"); a real staff login only has to provide another source (e.g. one that reads GET
// /v1/admin/me) and the bar stays the same.
import { type AdminApi } from './api.js';
import { h } from './dom.js';
import { type Lang, lang, t } from './i18n.js';

/** The signed-in staff as the bar shows it. `role` is a role code; `roleLabel` turns it into words. */
export interface StaffUser { id: string; name: string | null; role: string }

/** Where the bar reads the signed-in staff from (the dev mock today, a real login later). */
export interface StaffSource { current(): StaffUser | null }

/** The dev mock: the X-Dev-Staff id only (spec 04 staff login is not built, there is no staff/me endpoint). */
export function devStaffSource(api: Pick<AdminApi, 'staff'>): StaffSource {
  return { current: () => { const id = api.staff(); return id ? { id, name: null, role: 'DEV' } : null; } };
}

export function roleLabel(role: string): string {
  return role === 'DEV' ? t('user.roleDev') : role;
}

/** What the bar calls the staff: the name, else the id shortened ("…0000a1"). */
export function displayName(u: StaffUser): string {
  return u.name?.trim() || `…${u.id.slice(-6)}`;
}

/** Two letters for the avatar: the initials of the name ("Nguyễn Văn An" → "NA"), else the id's last two characters. */
export function initials(u: StaffUser): string {
  const words = (u.name ?? '').trim().split(/\s+/).filter(Boolean);
  if (words.length >= 2) return (words[0]![0]! + words[words.length - 1]![0]!).toUpperCase();
  if (words.length === 1) return words[0]!.slice(0, 2).toUpperCase();
  return u.id.replace(/[^0-9a-z]/gi, '').slice(-2).toUpperCase() || '?';
}

/** The main sections (the router's top-level views). */
export const SECTIONS = [
  { key: 'events', href: '#/events', label: 'nav.events' },
  { key: 'venues', href: '#/venues', label: 'nav.venues' },
  { key: 'risk', href: '#/risk', label: 'nav.risk' },
  { key: 'sales', href: '#/sales', label: 'nav.sales' },
  { key: 'emails', href: '#/emails', label: 'nav.emails' },
  { key: 'trace', href: '#/trace', label: 'nav.trace' },
] as const;

export type SectionKey = (typeof SECTIONS)[number]['key'];

/** The section a hash belongs to ("#/events/…?tab=…" → events); null for none (the login page). */
export function sectionOf(hash: string): SectionKey | null {
  const path = hash.replace(/^#/, '').split('?')[0] || '/events';
  const first = path.split('/')[1] ?? '';
  return SECTIONS.find((s) => s.key === first)?.key ?? null;
}

export interface TopBarOptions {
  /** location.hash: picks the active tab. */
  here: string;
  /** null: the bar shows no tabs and no user (the sign-in page). */
  user: StaffUser | null;
  onLang: (l: Lang) => void;
  onSwitchUser: () => void;
  onLogout: () => void;
}

let seq = 0;
/** What the last bar left on `document` (the user menu's outside-click listener): undone when a new bar replaces it. */
let teardown: (() => void)[] = [];

/** Removes what the current bar registered outside itself; topBar() calls it before building the next one. */
export function teardownTopBar(): void {
  const fs = teardown;
  teardown = [];
  for (const f of fs) f();
}

/** After a VI / EN switch has re-rendered the page: focus back on the language button that was pressed. */
export function focusLang(l: Lang, root: ParentNode = document): void {
  root.querySelector<HTMLButtonElement>(`.lang-opt[data-lang="${l}"]`)?.focus();
}

export function topBar(o: TopBarOptions): HTMLElement {
  teardownTopBar();
  const id = ++seq;
  const active = sectionOf(o.here);
  const bar = h('header', { class: 'topbar', 'data-topbar': '' });
  const brand = h('a', { href: '#/events', class: 'brand topbar-brand', 'aria-label': t('app.home') },
    h('img', { src: `${import.meta.env.BASE_URL}mark.svg`, alt: '', width: 32, height: 32, class: 'brand-mark' }),
    h('span', { class: 'brand-text' }, 'DTicket', h('span', {}, t('app.tagline'))));
  bar.append(brand);

  if (o.user) {
    const navId = `topnav-${id}`;
    const nav = h('nav', { class: 'topnav', id: navId, 'aria-label': t('nav.label') },
      ...SECTIONS.map((s) => h('a', { href: s.href, class: s.key === active ? 'active' : '', 'aria-current': s.key === active ? 'page' : null,
        'data-section': s.key }, t(s.label))));
    const toggle = h('button', { type: 'button', class: 'topnav-toggle secondary', 'aria-expanded': 'false', 'aria-controls': navId,
      'aria-label': t('nav.menu') }, h('span', { class: 'burger', 'aria-hidden': 'true' }));
    const setOpen = (open: boolean) => { nav.classList.toggle('open', open); toggle.setAttribute('aria-expanded', String(open)); };
    toggle.addEventListener('click', () => setOpen(!nav.classList.contains('open')));
    toggle.addEventListener('keydown', (e) => { if (e.key === 'Escape' && nav.classList.contains('open')) { e.preventDefault(); setOpen(false); } });
    nav.addEventListener('click', (e) => { if ((e.target as Element).closest('a')) setOpen(false); });
    nav.addEventListener('keydown', (e) => { if (e.key === 'Escape' && nav.classList.contains('open')) { setOpen(false); toggle.focus(); } });
    bar.append(toggle, nav);
  }

  const right = h('div', { class: 'topbar-right' }, langSwitch(o.onLang));
  if (o.user) right.append(userMenu(o.user, id, o));
  bar.append(right);
  return bar;
}

/** VI | EN: two toggle buttons, the current one pressed. */
function langSwitch(onLang: (l: Lang) => void): HTMLElement {
  const cur = lang();
  const b = (l: Lang, text: string, name: string) => h('button', { type: 'button', class: 'lang-opt', lang: l, 'aria-pressed': String(l === cur),
    'aria-label': name, 'data-lang': l, onclick: () => { if (l !== lang()) onLang(l); } }, text);
  return h('div', { class: 'lang-switch', role: 'group', 'aria-label': t('lang.label') },
    b('vi', 'VI', 'Tiếng Việt'), b('en', 'EN', 'English'));
}

/** The avatar button and its menu (menu button pattern: arrows move, Escape closes, Tab leaves). */
function userMenu(u: StaffUser, id: number, o: TopBarOptions): HTMLElement {
  const menuId = `user-menu-${id}`;
  const name = displayName(u);
  const role = roleLabel(u.role);
  const btn = h('button', { type: 'button', class: 'user-btn', 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-controls': menuId,
    'aria-label': t('user.menu', `${name}, ${role}`), title: t('user.id', u.id), 'data-user': u.id },
  h('span', { class: 'avatar', 'aria-hidden': 'true' }, initials(u)),
  h('span', { class: 'user-text' }, h('span', { class: 'user-name' }, name), h('span', { class: 'user-role' }, role)));
  const item = (label: string, act: string, run: () => void) => h('button', { type: 'button', role: 'menuitem', tabindex: '-1', 'data-act': act,
    onclick: () => { close(false); run(); } }, label);
  const menu = h('div', { class: 'user-menu', id: menuId, role: 'menu', 'aria-label': name, hidden: true },
    h('div', { class: 'user-menu-head', role: 'presentation' },
      h('strong', {}, name), h('span', { class: 'small muted' }, role), h('code', { class: 'small muted' }, u.id)),
    item(t('user.switch'), 'switch-user', o.onSwitchUser),
    item(t('user.logout'), 'logout', o.onLogout));
  const items = () => [...menu.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')];
  const onDoc = (e: MouseEvent) => {
    if (!wrap.isConnected) { document.removeEventListener('mousedown', onDoc); return; } // the bar was replaced
    if (!wrap.contains(e.target as Node)) close(false);
  };
  teardown.push(() => document.removeEventListener('mousedown', onDoc));
  const open = (focus: 'first' | 'last' = 'first') => {
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    const list = items();
    (focus === 'first' ? list[0] : list[list.length - 1])?.focus();
    document.addEventListener('mousedown', onDoc);
  };
  const close = (refocus: boolean) => {
    if (menu.hidden) return;
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    document.removeEventListener('mousedown', onDoc);
    if (refocus) btn.focus();
  };
  btn.addEventListener('click', () => (menu.hidden ? open() : close(false)));
  btn.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') { e.preventDefault(); open('first'); }
    if (e.key === 'ArrowUp') { e.preventDefault(); open('last'); }
  });
  menu.addEventListener('keydown', (e) => {
    const list = items();
    const i = list.indexOf(document.activeElement as HTMLButtonElement);
    if (e.key === 'ArrowDown') { e.preventDefault(); list[(i + 1) % list.length]?.focus(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); list[(i - 1 + list.length) % list.length]?.focus(); }
    else if (e.key === 'Home') { e.preventDefault(); list[0]?.focus(); }
    else if (e.key === 'End') { e.preventDefault(); list[list.length - 1]?.focus(); }
    else if (e.key === 'Escape') { e.preventDefault(); close(true); }
    else if (e.key === 'Tab') close(false);
  });
  const wrap = h('div', { class: 'user' }, btn, menu);
  return wrap;
}
