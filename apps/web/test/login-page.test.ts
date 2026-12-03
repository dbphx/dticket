// @vitest-environment-options {"url": "http://localhost:8080/login?next=%2Fevents"}
// The sign-in / sign-up page (src/login.ts) in jsdom with a fake api: the two tabs, the password sign-in and its
// refusals (one message for a wrong username or password, a live countdown when rate limited), "Quên mật khẩu",
// the sign-up form after the phone code, and the one-time setup page after a sign-in.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const nav = vi.hoisted(() => ({ to: [] as string[] }));
vi.mock('../src/go.js', () => ({ go: { replace: (u: string) => { nav.to.push(u); }, assign: (u: string) => { nav.to.push(u); } } }));

const html = readFileSync(resolve(__dirname, '../login.html'), 'utf8');
const bodyHtml = html.slice(html.indexOf('<body'), html.indexOf('</body>')).replace(/<script[\s\S]*?<\/script>/g, '');

type Answer = { status: number; body?: unknown; headers?: Record<string, string> };
interface Sent { method: string; path: string; body: unknown }
let routes: Record<string, (body: unknown) => Answer> = {};
let sent: Sent[] = [];

const ME_INCOMPLETE = {
  id: 'c1', email: null, emailVerified: false, loginEmail: null, phone: '+84912345678', phoneVerified: true, fullName: null,
  locale: 'vi', status: 'active', username: null, hasPassword: false, dateOfBirth: null, gender: null, profileComplete: false,
};
const ME_COMPLETE = { ...ME_INCOMPLETE, fullName: 'Nguyễn Văn An', username: 'annguyen', hasPassword: true, profileComplete: true };
const LOGIN = { accessToken: 'tok-1', expiresIn: 900, customer: { id: 'c1' } };

beforeEach(() => {
  vi.resetModules();
  Object.defineProperty(navigator, 'language', { value: 'vi-VN', configurable: true });
  nav.to = [];
  sent = [];
  sessionStorage.clear();
  localStorage.clear();
  history.replaceState(null, '', '/login?next=%2Fevents');
  document.body.outerHTML = bodyHtml;
  routes = {
    'POST /v1/auth/refresh': () => ({ status: 401, body: { error: { code: 'REFRESH_INVALID' } } }),
    'GET /v1/me': () => ({ status: 200, body: ME_COMPLETE }),
    'POST /v1/auth/password/login': () => ({ status: 200, body: LOGIN }),
    'POST /v1/auth/otp/request': () => ({ status: 200, body: { challengeId: 'ch1', resendAfter: 60, devCode: '123456' } }),
    'POST /v1/auth/otp/verify': () => ({ status: 200, body: { ...LOGIN, isNewCustomer: true } }),
    'PUT /v1/me/account': () => ({ status: 200, body: ME_COMPLETE }),
  };
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
    const u = new URL(url, 'http://localhost:8080');
    const method = init.method ?? 'GET';
    const body = init.body ? JSON.parse(init.body as string) : undefined;
    sent.push({ method, path: u.pathname, body });
    const r = routes[`${method} ${u.pathname}`];
    const a = r ? r(body) : { status: 404, body: { error: { code: 'NOT_FOUND' } } };
    return new Response(a.body === undefined ? '' : JSON.stringify(a.body), { status: a.status, headers: a.headers });
  }));
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const flush = async () => { for (let i = 0; i < 15; i++) await new Promise((r) => setTimeout(r, 0)); };
async function open(path = '/login?next=%2Fevents'): Promise<void> {
  history.replaceState(null, '', path);
  await import('../src/login.js');
  await flush();
}
const q = <T extends HTMLElement = HTMLElement>(s: string) => document.querySelector(s) as T;
const type = (sel: string, v: string) => {
  const i = q<HTMLInputElement>(sel);
  i.value = v;
  i.dispatchEvent(new Event('input', { bubbles: true }));
};
const submit = (sel: string) => q<HTMLFormElement>(sel).dispatchEvent(new Event('submit', { cancelable: true, bubbles: true }));

describe('/login: two tabs', () => {
  it('"Tên đăng nhập" is the default; the phone tab is one arrow key away and is remembered', async () => {
    await open();
    expect(document.body.dataset.step).toBe('signin');
    expect(q('#tabs').getAttribute('role')).toBe('tablist');
    expect(q('#tab-username').getAttribute('aria-selected')).toBe('true');
    expect(q('#panel-username').hidden).toBe(false);
    expect(q('#panel-phone').hidden).toBe(true);
    q('#tab-username').dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    expect(q('#tab-phone').getAttribute('aria-selected')).toBe('true');
    expect(q('#panel-phone').hidden).toBe(false);
    expect(localStorage.getItem('dt_login_tab')).toBe('phone');
  });

  it('opens on the remembered tab; the autocomplete attributes are set', async () => {
    localStorage.setItem('dt_login_tab', 'phone');
    await open();
    expect(q('#tab-phone').getAttribute('aria-selected')).toBe('true');
    expect(q('#username').getAttribute('autocomplete')).toBe('username');
    expect(q('#password').getAttribute('autocomplete')).toBe('current-password');
    expect(q('#destination').getAttribute('autocomplete')).toBe('tel');
    expect(q('#code').getAttribute('autocomplete')).toBe('one-time-code');
  });

  it('the password show / hide toggle', async () => {
    await open();
    const b = q<HTMLButtonElement>('#password-toggle');
    expect(b.textContent).toBe('Hiện mật khẩu');
    b.click();
    expect(q<HTMLInputElement>('#password').type).toBe('text');
    expect(b.getAttribute('aria-pressed')).toBe('true');
    expect(b.textContent).toBe('Ẩn mật khẩu');
  });
});

describe('/login: username + password', () => {
  it('posts {username, password}, stores the token, goes to next (complete account)', async () => {
    localStorage.setItem('dt_my_tickets_v1', JSON.stringify({ owner: 'someone-else', data: { shows: [] }, savedAt: '2026-12-01T03:04:00Z' }));
    await open();
    type('#username', ' AnNguyen ');
    type('#password', 'matkhau123');
    submit('#pw-form');
    await flush();
    expect(sent.find((s) => s.path === '/v1/auth/password/login')?.body).toEqual({ username: 'AnNguyen', password: 'matkhau123' });
    expect(sessionStorage.getItem('dt_access')).toBe('tok-1');
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull(); // a new sign-in drops the offline tickets copy
    expect(nav.to).toEqual(['/events']);
  });

  it('empty fields are asked for before any request', async () => {
    await open();
    submit('#pw-form');
    await flush();
    expect(q('#pw-error').textContent).toBe('Vui lòng nhập tên đăng nhập và mật khẩu.');
    expect(sent.some((s) => s.path === '/v1/auth/password/login')).toBe(false);
  });

  it('INVALID_CREDENTIALS: one message for a wrong username or password', async () => {
    routes['POST /v1/auth/password/login'] = () => ({ status: 401, body: { error: { code: 'INVALID_CREDENTIALS', message: 'x' } } });
    await open();
    type('#username', 'annguyen');
    type('#password', 'wrong1234');
    submit('#pw-form');
    await flush();
    expect(q('#pw-error').hidden).toBe(false);
    expect(q('#pw-error').textContent).toBe('Tên đăng nhập hoặc mật khẩu không đúng.');
    expect(q('#password').getAttribute('aria-invalid')).toBe('true');
    expect(nav.to).toEqual([]);
  });

  it('RATE_LIMITED: "Thử lại sau {n} giây" counts down, the button comes back at zero', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
    routes['POST /v1/auth/password/login'] = () => ({ status: 429, body: { error: { code: 'RATE_LIMITED', details: { retryAfter: 42 } } }, headers: { 'retry-after': '42' } });
    await open();
    type('#username', 'annguyen');
    type('#password', 'wrong1234');
    submit('#pw-form');
    await flush();
    expect(q('#pw-error').textContent).toBe('Bạn thao tác quá nhanh. Thử lại sau 42 giây.');
    expect(q<HTMLButtonElement>('#pw-submit').disabled).toBe(true);
    vi.advanceTimersByTime(2000);
    expect(q('#pw-error').textContent).toBe('Bạn thao tác quá nhanh. Thử lại sau 40 giây.');
    vi.advanceTimersByTime(40_000);
    expect(q('#pw-error').textContent).toBe('Bạn có thể thử lại.');
    expect(q<HTMLButtonElement>('#pw-submit').disabled).toBe(false);
  });

  it('SERVICE_UNAVAILABLE (busy) is said plainly', async () => {
    routes['POST /v1/auth/password/login'] = () => ({ status: 503, body: { error: { code: 'SERVICE_UNAVAILABLE' } } });
    await open();
    type('#username', 'annguyen');
    type('#password', 'matkhau123');
    submit('#pw-form');
    await flush();
    expect(q('#pw-error').textContent).toBe('Hệ thống đang quá tải. Vui lòng thử lại sau ít phút.');
  });
});

/** Phone tab: number → code (the dev code button) → signed in. */
async function phoneSignIn(phone = '0912345678'): Promise<void> {
  type('#destination', phone);
  submit('#dest-form');
  await flush();
  expect(document.body.dataset.step).toBe('code');
  q<HTMLButtonElement>('#dev-otp-fill').click();
  await flush();
}

describe('/login: phone, and what comes after a sign-in', () => {
  it('a complete account goes to next', async () => {
    localStorage.setItem('dt_login_tab', 'phone');
    localStorage.setItem('dt_my_tickets_v1', JSON.stringify({ owner: 'someone-else', data: { shows: [] }, savedAt: '2026-12-01T03:04:00Z' }));
    await open();
    await phoneSignIn();
    expect(localStorage.getItem('dt_my_tickets_v1')).toBeNull(); // OTP sign-in / sign-up too
    expect(sent.find((s) => s.path === '/v1/auth/otp/verify')?.body).toEqual({ challengeId: 'ch1', code: '123456' });
    expect(nav.to).toEqual(['/events']);
  });

  it('an incomplete account also goes straight to next (no setup page)', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    localStorage.setItem('dt_login_tab', 'phone');
    await open();
    await phoneSignIn();
    expect(nav.to).toEqual(['/events']);
  });

  it('...and so does a username + password sign-in of an incomplete account', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open('/login?next=%2Fwaiting%3Freturn%3D%2Fcheckout%2Fdem-nhac');
    type('#username', 'annguyen');
    type('#password', 'matkhau123');
    submit('#pw-form');
    await flush();
    expect(nav.to).toEqual(['/waiting?return=/checkout/dem-nhac']);
  });

  it('"Quên mật khẩu": the phone tab with a note, then the password section of the account page', async () => {
    await open();
    q<HTMLButtonElement>('#forgot').click();
    expect(q('#tab-phone').getAttribute('aria-selected')).toBe('true');
    expect(q('#reset-note').hidden).toBe(false);
    expect(new URL(location.href).searchParams.get('reset')).toBe('1');
    await phoneSignIn();
    expect(nav.to).toEqual(['/account?reset=1&next=%2Fevents#password']);
  });

  it('?reset=1 opens on the phone tab (a reload keeps the reset)', async () => {
    await open('/login?next=%2Fevents&reset=1');
    expect(q('#tab-phone').getAttribute('aria-selected')).toBe('true');
    expect(q('#reset-note').hidden).toBe(false);
    expect(localStorage.getItem('dt_login_tab')).toBeNull();
  });

  it('a stale ?reset=1 only counts after a phone sign-in, not a username / password one', async () => {
    await open('/login?next=%2Fevents&reset=1');
    q<HTMLButtonElement>('#tab-username').click();
    type('#username', 'annguyen');
    type('#password', 'matkhau123');
    submit('#pw-form');
    await flush();
    expect(nav.to).toEqual(['/events']);
  });

  it('every form posts to its own page, so a native submit can never put a password in the URL', async () => {
    await open('/login?next=%2Fevents');
    for (const id of ['#pw-form', '#dest-form', '#code-form']) {
      const f = q<HTMLFormElement>(id);
      expect(f.method, id).toBe('post');
      expect(f.getAttribute('action'), id).toBe('/login');
    }
    expect(q<HTMLInputElement>('#password').type).toBe('password');
  });

  it('already signed in (cookie): straight to next', async () => {
    routes['POST /v1/auth/refresh'] = () => ({ status: 200, body: { accessToken: 'tok-r' } });
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open();
    expect(nav.to).toEqual(['/events']);
  });
});

describe('/signup: phone → code → "Thông tin tài khoản"', () => {
  it('no tabs; the form after the code sends PUT /v1/me/account with the right body, then next', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    await open('/signup?next=%2Fcheckout%2Fdem-nhac');
    expect(q('#tabs').hidden).toBe(true);
    expect(q('#panel-phone').hidden).toBe(false);
    expect(q('#panel-phone').hasAttribute('role')).toBe(false);
    type('#destination', 'an@example.com');
    submit('#dest-form');
    await flush();
    expect(q('#dest-error').textContent).toBe('Vui lòng nhập số điện thoại Việt Nam hợp lệ.');
    await phoneSignIn();
    expect(document.body.dataset.step).toBe('account');
    expect(q('h1').textContent).toBe('Thông tin tài khoản');
    expect(q('#acc-dob').getAttribute('autocomplete')).toBe('bday');
    expect(q('#acc-email').getAttribute('autocomplete')).toBe('email');
    expect(q('#acc-password').getAttribute('autocomplete')).toBe('new-password');
    expect(q<HTMLInputElement>('#acc-password').maxLength).toBe(72);
    expect(q<HTMLInputElement>('#acc-confirm').maxLength).toBe(72);
    expect(q<HTMLFormElement>('#account-form').method).toBe('post');
    expect(q<HTMLFormElement>('#account-form').getAttribute('action')).toBe('/signup');
    expect(q('label[for="acc-username"]').textContent).toBe('Tên đăng nhập');

    // client rules first: nothing is sent while a field is wrong
    type('#acc-username', '1an');
    type('#acc-password', 'short');
    submit('#account-form');
    await flush();
    expect(q('#acc-username-error').textContent).toMatch(/^Tên đăng nhập cần 3–30 ký tự/);
    expect(q('#acc-password-error').textContent).toBe('Mật khẩu cần từ 8 đến 72 ký tự.');
    expect(q('#acc-full-name-error').textContent).toBe('Họ tên cần từ 2 đến 100 ký tự.');
    expect(sent.some((s) => s.path === '/v1/me/account')).toBe(false);

    type('#acc-username', 'AnNguyen');
    type('#acc-password', 'matkhau123');
    type('#acc-confirm', 'matkhau123');
    type('#acc-full-name', 'Nguyễn  Văn An');
    type('#acc-dob', '1990-05-01');
    q<HTMLSelectElement>('#acc-gender').value = 'female';
    submit('#account-form');
    await flush();
    const put = sent.find((s) => s.method === 'PUT' && s.path === '/v1/me/account');
    expect(put?.body).toEqual({ username: 'annguyen', password: 'matkhau123', fullName: 'Nguyễn Văn An', dateOfBirth: '1990-05-01', gender: 'female' });
    expect(nav.to).toEqual(['/checkout/dem-nhac']);
    // the old "name before the code" step is gone
    expect(sent.some((s) => s.method === 'PATCH')).toBe(false);
  });

  it('USERNAME_TAKEN and field issues from the api are shown on their fields', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    let n = 0;
    routes['PUT /v1/me/account'] = () => (++n === 1
      ? { status: 409, body: { error: { code: 'USERNAME_TAKEN' } } }
      : { status: 400, body: { error: { code: 'VALIDATION_FAILED', details: { fields: { email: 'invalid e-mail address' } } } } });
    await open('/signup?next=%2Fevents');
    await phoneSignIn();
    type('#acc-username', 'annguyen');
    type('#acc-password', 'matkhau123');
    type('#acc-confirm', 'matkhau123');
    type('#acc-full-name', 'Nguyễn Văn An');
    submit('#account-form');
    await flush();
    expect(q('#acc-username-error').textContent).toBe('Tên đăng nhập này đã có người dùng. Hãy chọn tên khác.');
    expect(q('#acc-username').getAttribute('aria-invalid')).toBe('true');
    submit('#account-form');
    await flush();
    expect(q('#acc-email-error').textContent).toBe('Email không hợp lệ.');
    expect(nav.to).toEqual([]);
  });

  it('ACCOUNT_ALREADY_SET (another tab finished it): on to next', async () => {
    routes['GET /v1/me'] = () => ({ status: 200, body: ME_INCOMPLETE });
    routes['PUT /v1/me/account'] = () => ({ status: 409, body: { error: { code: 'ACCOUNT_ALREADY_SET' } } });
    await open('/signup?next=%2Fevents');
    await phoneSignIn();
    type('#acc-username', 'annguyen');
    type('#acc-password', 'matkhau123');
    type('#acc-confirm', 'matkhau123');
    type('#acc-full-name', 'Nguyễn Văn An');
    submit('#account-form');
    await flush();
    expect(nav.to).toEqual(['/events']);
  });

  it('a phone that already has a complete account: told so, signed in, on to next', async () => {
    await open('/signup?next=%2Fevents');
    await phoneSignIn();
    expect(document.body.dataset.step).toBe('done');
    expect(q('#done-note').textContent).toBe('Số điện thoại này đã có tài khoản — bạn đã được đăng nhập.');
    await vi.waitFor(() => expect(nav.to).toEqual(['/events']), { timeout: 3000 });
  });
});
