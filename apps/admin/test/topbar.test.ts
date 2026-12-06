// @vitest-environment jsdom
// The top bar (GO-API-137): section tabs with the active one marked, the VI / EN switch, and the signed-in staff's
// menu (keyboard: arrows, Escape) with "Đổi người dùng" / "Đăng xuất".
import { afterEach, describe, expect, it, vi } from 'vitest';
import { setLang } from '../src/i18n.js';
import { devStaffSource, displayName, focusLang, initials, roleLabel, sectionOf, teardownTopBar, topBar, type StaffUser } from '../src/topbar.js';

const ID = '00000000-0000-4000-8000-0000000000a1';
const DEV: StaffUser = { id: ID, name: null, role: 'DEV' };

afterEach(() => {
  teardownTopBar();
  document.body.replaceChildren();
  setLang('vi', { persist: false });
});

function mount(here: string, user: StaffUser | null = DEV) {
  const hooks = { onLang: vi.fn(), onSwitchUser: vi.fn(), onLogout: vi.fn() };
  const el = topBar({ here, user, ...hooks });
  document.body.append(el);
  return { el, ...hooks };
}

const key = (el: Element, k: string) => el.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true }));

describe('who is signed in', () => {
  it('the dev source reads the X-Dev-Staff id; no id, nobody', () => {
    expect(devStaffSource({ staff: () => ID }).current()).toEqual(DEV);
    expect(devStaffSource({ staff: () => null }).current()).toBeNull();
  });
  it('a name gives initials and is shown; without one the id stands in', () => {
    expect(initials({ id: ID, name: 'Nguyễn Văn An', role: 'X' })).toBe('NA');
    expect(initials({ id: ID, name: 'Linh', role: 'X' })).toBe('LI');
    expect(initials(DEV)).toBe('A1');
    expect(displayName(DEV)).toBe('…0000a1');
    expect(displayName({ id: ID, name: 'Trần Thu Hà', role: 'X' })).toBe('Trần Thu Hà');
    expect(roleLabel('DEV')).toBe('Nhân viên (dev)');
    setLang('en', { persist: false });
    expect(roleLabel('DEV')).toBe('Staff (dev)');
  });
});

describe('the section tabs', () => {
  it('maps a hash to its section', () => {
    expect(sectionOf('#/events')).toBe('events');
    expect(sectionOf('#/events/0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f?tab=checkin')).toBe('events');
    expect(sectionOf('#/sales?eventId=x')).toBe('sales');
    expect(sectionOf('#/emails/abc')).toBe('emails');
    expect(sectionOf('')).toBe('events');
    expect(sectionOf('#/login')).toBeNull();
  });

  it('marks the current section (aria-current) and names the tabs in the language', () => {
    const { el } = mount('#/venues/x');
    const nav = el.querySelector('nav')!;
    expect(nav.getAttribute('aria-label')).toBe('Mục chính');
    const links = [...nav.querySelectorAll('a')];
    expect(links.map((a) => a.textContent)).toEqual(['Sự kiện', 'Địa điểm', 'Chống bot', 'Đối soát', 'Email', 'Truy vết']);
    expect(links.filter((a) => a.getAttribute('aria-current') === 'page').map((a) => a.dataset.section)).toEqual(['venues']);
    setLang('en', { persist: false });
    const en = mount('#/trace').el;
    expect([...en.querySelectorAll('nav a')].map((a) => a.textContent)).toEqual(['Events', 'Venues', 'Anti-bot', 'Sales', 'Emails', 'Trace']);
  });

  it('the menu button opens / closes the tabs (aria-expanded) and a picked tab closes them', () => {
    const { el } = mount('#/events');
    const toggle = el.querySelector<HTMLButtonElement>('.topnav-toggle')!;
    const nav = el.querySelector('nav')!;
    expect(toggle.getAttribute('aria-controls')).toBe(nav.id);
    toggle.click();
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
    expect(nav.classList.contains('open')).toBe(true);
    nav.querySelector('a')!.click();
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
  });

  it('Escape on the menu button closes the tabs', () => {
    const { el } = mount('#/events');
    const toggle = el.querySelector<HTMLButtonElement>('.topnav-toggle')!;
    toggle.click();
    key(toggle, 'Escape');
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(el.querySelector('nav')!.classList.contains('open')).toBe(false);
  });

  it('the sign-in page has no tabs and no user, only the language switch', () => {
    const { el } = mount('#/login', null);
    expect(el.querySelector('nav')).toBeNull();
    expect(el.querySelector('.user')).toBeNull();
    expect(el.querySelectorAll('.lang-btn')).toHaveLength(1);
  });
});

describe('the language switch', () => {
  it('shows the current flag; its menu offers both languages and asks for the other one', () => {
    const { el, onLang } = mount('#/events');
    const b = el.querySelector<HTMLButtonElement>('.lang-btn')!;
    expect(b.getAttribute('aria-label')).toBe('Ngôn ngữ: Tiếng Việt');
    expect(b.getAttribute('aria-haspopup')).toBe('menu');
    expect(b.querySelector('svg.flag-vi')).not.toBeNull();
    b.click();
    expect(b.getAttribute('aria-expanded')).toBe('true');
    const [vi, en] = [...el.querySelectorAll<HTMLButtonElement>('.lang-item')];
    expect(vi!.getAttribute('aria-checked')).toBe('true');
    expect(en!.getAttribute('aria-checked')).toBe('false');
    expect(en!.textContent).toBe('English');
    vi!.click();
    expect(onLang).not.toHaveBeenCalled();
    b.click();
    en!.click();
    expect(onLang).toHaveBeenCalledWith('en');
  });

  it('focus goes back to the language flag after the re-render', () => {
    mount('#/events');
    focusLang('vi');
    expect((document.activeElement as HTMLElement).classList.contains('lang-btn')).toBe(true);
  });
});

describe('the user menu', () => {
  it('a bar rebuilt while its menu is open leaves no listener on the document', () => {
    const add = vi.spyOn(document, 'addEventListener');
    const remove = vi.spyOn(document, 'removeEventListener');
    const { el } = mount('#/events');
    el.querySelector<HTMLButtonElement>('.user-btn')!.click();
    const onDoc = add.mock.calls.find(([type]) => type === 'mousedown')![1];
    el.remove();
    mount('#/events'); // the router rebuilds the bar
    expect(remove.mock.calls.some(([type, f]) => type === 'mousedown' && f === onDoc)).toBe(true);
    add.mockRestore();
    remove.mockRestore();
  });

  it('shows avatar initials, the id and the dev role', () => {
    const { el } = mount('#/events');
    const btn = el.querySelector<HTMLButtonElement>('.user-btn')!;
    expect(btn.querySelector('.avatar')!.textContent).toBe('A1');
    expect(btn.querySelector('.user-name')!.textContent).toBe('…0000a1');
    expect(btn.querySelector('.user-role')!.textContent).toBe('Nhân viên (dev)');
    expect(btn.getAttribute('aria-haspopup')).toBe('menu');
    expect(btn.title).toContain(ID);
  });

  it('opens with the keyboard, moves with the arrows, closes on Escape back to the button', () => {
    const { el } = mount('#/events');
    const btn = el.querySelector<HTMLButtonElement>('.user-btn')!;
    const menu = el.querySelector<HTMLElement>('.user-menu[role="menu"]')!;
    expect(menu.hidden).toBe(true);
    key(btn, 'ArrowDown');
    expect(menu.hidden).toBe(false);
    expect(btn.getAttribute('aria-expanded')).toBe('true');
    const items = [...menu.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')];
    expect(items.map((i) => i.textContent)).toEqual(['Đổi người dùng', 'Đăng xuất']);
    expect(document.activeElement).toBe(items[0]);
    key(items[0]!, 'ArrowDown');
    expect(document.activeElement).toBe(items[1]);
    key(items[1]!, 'ArrowDown');
    expect(document.activeElement).toBe(items[0]);
    key(items[0]!, 'Escape');
    expect(menu.hidden).toBe(true);
    expect(document.activeElement).toBe(btn);
  });

  it('"Đổi người dùng" and "Đăng xuất" call their hooks and close the menu', () => {
    const { el, onSwitchUser, onLogout } = mount('#/events');
    const btn = el.querySelector<HTMLButtonElement>('.user-btn')!;
    btn.click();
    el.querySelector<HTMLButtonElement>('[data-act="switch-user"]')!.click();
    expect(onSwitchUser).toHaveBeenCalledTimes(1);
    expect(el.querySelector<HTMLElement>('.user-menu[role="menu"]')!.hidden).toBe(true);
    btn.click();
    el.querySelector<HTMLButtonElement>('[data-act="logout"]')!.click();
    expect(onLogout).toHaveBeenCalledTimes(1);
  });

  it('a click outside closes it', () => {
    const { el } = mount('#/events');
    el.querySelector<HTMLButtonElement>('.user-btn')!.click();
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(el.querySelector<HTMLElement>('.user-menu[role="menu"]')!.hidden).toBe(true);
  });
});
