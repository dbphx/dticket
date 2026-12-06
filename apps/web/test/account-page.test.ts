// @vitest-environment-options {"url": "http://localhost:8080/account"}
// The account page (src/account-page.ts) in jsdom with a fake api: signed-out bounce, the one-time setup form
// ("Để sau"), personal details (PATCH /v1/me), the password change incl. the "Quên mật khẩu" reset, and the nav.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const nav = vi.hoisted(() => ({ to: [] as string[] }));
vi.mock('../src/go.js', () => ({ go: { replace: (u: string) => { nav.to.push(u); }, assign: (u: string) => { nav.to.push(u); } } }));

const html = readFileSync(resolve(__dirname, '../account.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

type Answer = { status: number; body?: unknown };
interface Sent { method: string; path: string; body: unknown }
let routes: Record<string, (body: unknown) => Answer> = {};
let sent: Sent[] = [];

const ME_INCOMPLETE = {
  id: 'c1', email: 'an@example.com', emailVerified: false, loginEmail: null, phone: '+84912345678', phoneVerified: true,
  fullName: 'Nguyễn Văn An', locale: 'vi', status: 'active', username: null, hasPassword: false, dateOfBirth: null, gender: null,
  profileComplete: false,
};
const ME = { ...ME_INCOMPLETE, username: 'annguyen', hasPassword: true, dateOfBirth: '1990-05-01', gender: 'male', profileComplete: true };

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  nav.to = [];
  sent = [];
  sessionStorage.clear();
  localStorage.clear();
  sessionStorage.setItem('dt_access', 'tok');
  document.body.outerHTML = bodyHtml;
  routes = {
    'GET /v1/me': () => ({ status: 200, body: ME }),
    'PATCH /v1/me': (b) => ({ status: 200, body: { ...ME, ...(b as object) } }),
    'PUT /v1/me/password': () => ({ status: 204 }),
    'PUT /v1/me/account': () => ({ status: 200, body: ME }),
    'POST /v1/auth/refresh': () => ({ status: 401, body: { error: { code: 'REFRESH_INVALID' } } }),
  };
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
    const u = new URL(url, 'http://localhost:8080');
    const method = init.method ?? 'GET';
    const body = init.body ? JSON.parse(init.body as string) : undefined;
    sent.push({ method, path: u.pathname, body });
    const r = routes[`${method} ${u.pathname}`];
    const a = r ? r(body) : { status: 404, body: { error: { code: 'NOT_FOUND' } } };
    return new Response(a.body === undefined ? null : JSON.stringify(a.body), { status: a.status });
  }));
});
afterEach(() => { vi.unstubAllGlobals(); });

const flush = async () => { for (let i = 0; i < 15; i++) await new Promise((r) => setTimeout(r, 0)); };
async function open(path = '/account'): Promise<void> {
  history.replaceState(null, '', path);
  await import('../src/account-page.js');
  await flush();
}
const q = <T extends HTMLElement = HTMLElement>(s: string) => document.querySelector(s) as T;
const type = (sel: string, v: string) => {
  const i = q<HTMLInputElement>(sel);
  i.value = v;
  i.dispatchEvent(new Event('input', { bubbles: true }));
};
const submit = (sel: string) => q<HTMLFormElement>(sel).dispatchEvent(new Event('submit', { cancelable: true, bubbles: true }));

describe('account page', () => {
  it('signed out → /login?next=/account…', async () => {
    sessionStorage.clear();
    await open('/account?reset=1#password');
    expect(nav.to).toEqual(['/login?next=%2Faccount%3Freset%3D1%23password']);
  });

  it('shows the details (username read-only) and the password section; the nav has "Tài khoản"', async () => {
    await open();
    expect(q('#details').hidden).toBe(false);
    expect(q('#password').hidden).toBe(false);
    expect(q('#details-title').textContent).toBe('Thông tin cá nhân');
    expect(q<HTMLInputElement>('#p-username').readOnly).toBe(true);
    expect(q<HTMLInputElement>('#p-username').value).toBe('annguyen');
    expect(q<HTMLInputElement>('#p-full-name').value).toBe('Nguyễn Văn An');
    expect(q<HTMLInputElement>('#p-dob').value).toBe('1990-05-01');
    expect(q<HTMLSelectElement>('#p-gender').value).toBe('male');
    expect(q('#pw-current').getAttribute('autocomplete')).toBe('current-password');
    expect(q('#pw-new').getAttribute('autocomplete')).toBe('new-password');
    const link = q<HTMLAnchorElement>('#account-link');
    expect(link.textContent).toBe('Tài khoản');
    expect(link.getAttribute('aria-current')).toBe('page');
    expect(q('#finish-account')).toBeNull();
  });

  it('PATCH /v1/me with every detail (an emptied one as null)', async () => {
    await open();
    type('#p-email', '');
    q<HTMLSelectElement>('#p-gender').value = '';
    submit('#details-form');
    await flush();
    expect(sent.find((s) => s.method === 'PATCH')?.body).toEqual({ fullName: 'Nguyễn Văn An', email: null, dateOfBirth: '1990-05-01', gender: null });
    expect(q('#details-done').textContent).toBe('Đã lưu thông tin.');
  });

  it('changes the password; a wrong current one is shown on its field', async () => {
    let n = 0;
    routes['PUT /v1/me/password'] = () => (++n === 1
      ? { status: 400, body: { error: { code: 'VALIDATION_FAILED', details: { fields: { currentPassword: 'wrong password' } } } } }
      : { status: 204 });
    await open();
    type('#pw-current', 'cu123456');
    type('#pw-new', 'moi12345');
    type('#pw-confirm', 'moi12346');
    submit('#password-form');
    await flush();
    expect(q('#pw-confirm-error').textContent).toBe('Mật khẩu nhập lại không khớp.');
    expect(sent.some((s) => s.path === '/v1/me/password')).toBe(false);
    type('#pw-confirm', 'moi12345');
    submit('#password-form');
    await flush();
    expect(q('#pw-current-error').textContent).toBe('Mật khẩu hiện tại không đúng.');
    submit('#password-form');
    await flush();
    expect(sent.filter((s) => s.path === '/v1/me/password').at(-1)?.body).toEqual({ currentPassword: 'cu123456', newPassword: 'moi12345' });
    expect(q('#password-done').textContent).toBe('Đã đổi mật khẩu. Các thiết bị khác đã được đăng xuất.');
    expect(q<HTMLInputElement>('#pw-new').value).toBe('');
  });

  it('"Quên mật khẩu" (reset=1): the note, the current password optional, sent without it', async () => {
    await open('/account?reset=1&next=%2Fevents#password');
    expect(q('#reset-note').hidden).toBe(false);
    expect(q('#reset-note').textContent).toBe('Đặt mật khẩu mới (không cần mật khẩu cũ trong 15 phút)');
    expect(q('#pw-current-lbl').textContent).toBe('Mật khẩu hiện tại (không bắt buộc)');
    expect(document.activeElement).toBe(q('#pw-new'));
    type('#pw-new', 'moi12345');
    type('#pw-confirm', 'moi12345');
    submit('#password-form');
    await flush();
    expect(sent.find((s) => s.path === '/v1/me/password')?.body).toEqual({ newPassword: 'moi12345' });
    expect(q('#password-done').textContent).toBe('Đã đổi mật khẩu. Các thiết bị khác đã được đăng xuất.');
    expect(q('#reset-note').hidden).toBe(true);
    expect(q('#pw-current-lbl').textContent).toBe('Mật khẩu hiện tại');
  });

  it('password inputs are capped at 72 and every form holding one posts to this page', async () => {
    await open();
    for (const id of ['#pw-current', '#pw-new', '#pw-confirm']) expect(q<HTMLInputElement>(id).maxLength, id).toBe(72);
    for (const id of ['#password-form', '#details-form']) {
      expect(q<HTMLFormElement>(id).method, id).toBe('post');
      expect(q<HTMLFormElement>(id).getAttribute('action'), id).toBe('/account');
    }
    vi.resetModules();
    document.body.outerHTML = bodyHtml;
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open('/account?setup=1');
    for (const id of ['#acc-password', '#acc-confirm']) expect(q<HTMLInputElement>(id).maxLength, id).toBe(72);
    expect(q<HTMLFormElement>('#account-form').method).toBe('post');
    expect(q<HTMLFormElement>('#account-form').getAttribute('action')).toBe('/account');
  });

  it('setup=1: the one-time form prefilled from /v1/me; "Để sau" returns to next', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open('/account?setup=1&next=%2Fevents%2Fdem-nhac');
    expect(q('h1').textContent).toBe('Hoàn tất tài khoản');
    expect(q('#details').hidden).toBe(true);
    expect(q<HTMLInputElement>('#acc-full-name').value).toBe('Nguyễn Văn An');
    expect(q<HTMLInputElement>('#acc-email').value).toBe('an@example.com');
    q<HTMLButtonElement>('#acc-later').click();
    expect(nav.to).toEqual(['/events/dem-nhac']);
  });

  it('setup=1: completing sends PUT /v1/me/account and returns to next', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open('/account?setup=1&next=%2Fevents');
    type('#acc-username', 'annguyen');
    type('#acc-password', 'matkhau123');
    type('#acc-confirm', 'matkhau123');
    submit('#account-form');
    await flush();
    expect(sent.find((s) => s.path === '/v1/me/account')?.body)
      .toEqual({ username: 'annguyen', password: 'matkhau123', fullName: 'Nguyễn Văn An', email: 'an@example.com' });
    expect(nav.to).toEqual(['/events']);
  });

  it('setup=1 on a complete account: nothing to do, on to next', async () => {
    await open('/account?setup=1&next=%2Fevents');
    expect(nav.to).toEqual(['/events']);
  });
});

describe('nav on other pages: "Hoàn tất tài khoản" for an incomplete account', () => {
  it('shows the link to the setup page, back to this page', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    document.body.innerHTML = '<nav id="nav"></nav>';
    history.replaceState(null, '', '/checkout/dem-nhac');
    const { shell } = await import('../src/shell.js');
    shell('checkout', 'Chọn vé');
    await flush();
    const a = q<HTMLAnchorElement>('#finish-account');
    expect(a.textContent).toBe('Hoàn tất tài khoản');
    expect(a.getAttribute('href')).toBe('/account?setup=1&next=%2Fcheckout%2Fdem-nhac');
    expect(q('#account-link').getAttribute('href')).toBe('/account');
    // signed in: "Quản lý vé" in the account menu on every page
    expect(q('#tickets-link').getAttribute('href')).toBe('/me/tickets');
    expect(q('#tickets-link').textContent).toBe('Quản lý vé');
    expect(q('#tickets-link').hasAttribute('aria-current')).toBe(false);
  });
});
