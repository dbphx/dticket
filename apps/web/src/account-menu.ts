// The signed-in buyer in the top bar (GO-API-144): the avatar and name as a menu button, its menu "Quản lý vé"
// (/me/tickets), "Tài khoản" (/account), "Đăng xuất". Menu button pattern: Enter / Space / ArrowDown open on the
// first item, ArrowUp on the last; arrows, Home, End move; Escape closes back on the button; Tab and a click
// outside close. The ids #tickets-link, #account-link and #logout stay (the checkout's leave guard and the e2e
// suites find them).
import { displayName, initialOf, maskContact, type Me } from './account.js';

export interface AccountMenuLabels {
  fallback: string;
  menuLabel: (name: string) => string;
}

export interface AccountMenu {
  root: HTMLElement;
  /** The buyer is known (GET /v1/me answered): the avatar and name follow. */
  setMe(me: Me | null): void;
}

let seq = 0;

export function accountMenu(doc: Document, items: HTMLElement[], l: AccountMenuLabels): AccountMenu {
  const menuId = `account-menu-${++seq}`;
  const root = doc.createElement('div');
  root.className = 'account-menu';
  const btn = doc.createElement('button');
  btn.type = 'button';
  btn.id = 'account';
  btn.className = 'account';
  btn.setAttribute('aria-haspopup', 'menu');
  btn.setAttribute('aria-expanded', 'false');
  btn.setAttribute('aria-controls', menuId);
  const av = doc.createElement('span');
  av.className = 'avatar';
  av.setAttribute('aria-hidden', 'true');
  const nm = doc.createElement('span');
  nm.className = 'account-name';
  nm.setAttribute('aria-hidden', 'true');
  const caret = doc.createElement('span');
  caret.className = 'account-caret';
  caret.setAttribute('aria-hidden', 'true');
  btn.append(av, nm, caret);

  const menu = doc.createElement('div');
  menu.className = 'account-pop';
  menu.id = menuId;
  menu.setAttribute('role', 'menu');
  menu.hidden = true;
  for (const it of items) {
    it.setAttribute('role', 'menuitem');
    it.tabIndex = -1;
    it.classList.add('menu-item');
    menu.append(it);
  }

  const setMe = (me: Me | null) => {
    const name = displayName(me, l.fallback);
    av.textContent = initialOf(name);
    nm.textContent = name;
    btn.setAttribute('aria-label', l.menuLabel(name));
    menu.setAttribute('aria-label', name);
    const contact = me ? maskContact(me) : null;
    btn.title = contact && contact !== name ? `${name} · ${contact}` : name;
  };
  setMe(null);

  const onDoc = (e: Event) => {
    if (!root.isConnected) { doc.removeEventListener('mousedown', onDoc); return; }
    if (!root.contains(e.target as Node)) close(false);
  };
  const open = (focus: 'first' | 'last' = 'first') => {
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    (focus === 'first' ? items[0] : items[items.length - 1])?.focus();
    doc.addEventListener('mousedown', onDoc);
  };
  const close = (refocus: boolean) => {
    if (menu.hidden) return;
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    doc.removeEventListener('mousedown', onDoc);
    if (refocus) btn.focus();
  };
  btn.addEventListener('click', () => (menu.hidden ? open() : close(false)));
  btn.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') { e.preventDefault(); open('first'); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); open('last'); }
    else if (e.key === 'Escape') close(true);
  });
  menu.addEventListener('keydown', (e) => {
    const i = items.indexOf(doc.activeElement as HTMLElement);
    let j = -1;
    if (e.key === 'ArrowDown') j = (i + 1) % items.length;
    else if (e.key === 'ArrowUp') j = (i - 1 + items.length) % items.length;
    else if (e.key === 'Home') j = 0;
    else if (e.key === 'End') j = items.length - 1;
    else if (e.key === 'Escape') { e.preventDefault(); close(true); return; }
    else if (e.key === 'Tab') { close(false); return; }
    else if (e.key === ' ' && doc.activeElement instanceof HTMLAnchorElement) { e.preventDefault(); doc.activeElement.click(); return; }
    if (j < 0) return;
    e.preventDefault();
    items[j]?.focus();
  });
  // a link followed (or "Đăng xuất" pressed): the menu closes behind it
  menu.addEventListener('click', () => close(false));
  root.append(btn, menu);
  return { root, setMe };
}
