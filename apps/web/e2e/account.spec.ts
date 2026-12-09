// Password sign-in and the one-time account form (plan "Password login and one-time profile", Task 3) against
// the running stack: sign up with a phone (dev code) → "Thông tin tài khoản" → signed in; sign out → sign in with
// username + password; a wrong password; sign in by phone; "Quên mật khẩu" → a new password without the old one;
// an account made through the phone code without a profile lands on `next` and keeps the nav link to finish it.
import { randomUUID } from 'node:crypto';
import { expect, test, type Page } from '@playwright/test';
import { clearDestinationLimits, clearOtpIpLimit, redisDelPattern } from '../../../e2e/security/sec.js';

test.describe.configure({ mode: 'serial' });

// one host makes every request: the per-IP OTP and password windows of earlier runs are dropped first
test.beforeAll(async () => {
  await clearOtpIpLimit();
  await redisDelPattern('identity:pw:fail:ip:*');
});

const freshPhone = () => `09${String(Math.floor(Math.random() * 1e8)).padStart(8, '0')}`;
const username = `e2e${randomUUID().replace(/-/g, '').slice(0, 10)}`;
const phone = freshPhone();
let password = 'matkhau123';

/** Signed in: the bar's account menu (GO-API-144: avatar + name as a menu button) holds "Tài khoản". */
async function expectAccountEntry(page: Page): Promise<void> {
  await page.locator('#account').click();
  await expect(page.getByRole('menuitem', { name: 'Tài khoản', exact: true })).toBeVisible();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('menuitem', { name: 'Tài khoản', exact: true })).toBeHidden();
}

async function signOut(page: Page): Promise<void> {
  await page.locator('#account').click(); // "Đăng xuất" is in the account menu
  await page.locator('#logout').click();
  await page.waitForURL((u) => u.pathname === '/events');
  await expect(page.locator('#login-link')).toBeVisible();
}

/** The phone form → the dev code (the destination's 1-per-60 s window is cleared: the tests reuse one phone). */
async function phoneCode(page: Page, number: string): Promise<void> {
  await clearDestinationLimits(`+84${number.slice(1)}`);
  await page.getByLabel('Email hoặc số điện thoại').fill(number);
  await page.getByRole('button', { name: 'Gửi mã' }).click();
  await expect(page.getByRole('heading', { name: 'Nhập mã xác thực' })).toBeVisible();
  await page.getByRole('button', { name: 'Điền mã' }).click();
}

test('sign up with a phone → "Thông tin tài khoản" → signed in; the bar has "Tài khoản"', async ({ page }) => {
  await page.goto('/signup?next=%2Fevents');
  await expect(page.getByRole('heading', { name: 'Tạo tài khoản' })).toBeVisible();
  await clearDestinationLimits(`+84${phone.slice(1)}`);
  await page.getByLabel('Số điện thoại').fill(phone);
  await page.getByRole('button', { name: 'Tạo tài khoản' }).click();
  await page.getByRole('button', { name: 'Điền mã' }).click();
  await expect(page.getByRole('heading', { name: 'Thông tin tài khoản' })).toBeVisible();

  // instant feedback from the same rules as the api
  await page.locator('#acc-username').fill('1x');
  await page.locator('#acc-password').focus();
  await expect(page.locator('#acc-username-error')).toContainText('Tên đăng nhập cần 3–30 ký tự');
  await page.locator('#acc-username').fill(username.toUpperCase()); // stored lower-case
  await page.locator('#acc-password').fill(password);
  await page.locator('#acc-confirm').fill(password);
  await page.locator('#acc-full-name').fill('Phạm Thị Hoa');
  await page.locator('#acc-email').fill('hoa@example.com');
  await page.locator('#acc-dob').fill('1995-03-08');
  await page.locator('#acc-gender').selectOption('female');
  await page.getByRole('button', { name: 'Lưu và tiếp tục' }).click();

  await page.waitForURL((u) => u.pathname === '/events');
  await expectAccountEntry(page);
  await expect(page.locator('#finish-account')).toHaveCount(0);
  const me = await page.evaluate(async () => {
    const r = await fetch('/v1/me', { headers: { authorization: `Bearer ${sessionStorage.getItem('dt_access')}` } });
    return r.json();
  });
  expect(me).toMatchObject({ username, fullName: 'Phạm Thị Hoa', email: 'hoa@example.com', dateOfBirth: '1995-03-08', gender: 'female', hasPassword: true, profileComplete: true });

  // the account page: the details, the username read-only
  await page.locator('#account').click();
  await page.getByRole('menuitem', { name: 'Tài khoản', exact: true }).click();
  await page.waitForURL((u) => u.pathname === '/account');
  await expect(page.getByRole('heading', { name: 'Thông tin cá nhân' })).toBeVisible();
  await expect(page.locator('#p-username')).toHaveValue(username);
  await expect(page.locator('#p-username')).toHaveAttribute('readonly', '');
  await page.locator('#p-full-name').fill('Phạm Thị Hoa Mai');
  await page.getByRole('button', { name: 'Lưu thay đổi' }).click();
  await expect(page.locator('#details-done')).toHaveText('Đã lưu thông tin.');
  await page.goto('/events');
  await signOut(page);
});

test('signed out → sign in with username + password; a wrong password gets one message', async ({ page }) => {
  await page.goto('/login?next=%2Fevents');
  await expect(page.getByRole('tab', { name: 'Tên đăng nhập' })).toHaveAttribute('aria-selected', 'true');
  await page.locator('#username').fill(username);
  await page.locator('#password').fill('saimatkhau9');
  await page.getByRole('button', { name: 'Đăng nhập', exact: true }).click();
  await expect(page.locator('#pw-error')).toHaveText('Tên đăng nhập hoặc mật khẩu không đúng.');
  // an unknown username: the very same message
  await page.locator('#username').fill(`${username}x`);
  await page.getByRole('button', { name: 'Đăng nhập', exact: true }).click();
  await expect(page.locator('#pw-error')).toHaveText('Tên đăng nhập hoặc mật khẩu không đúng.');

  await page.locator('#username').fill(username.toUpperCase());
  await page.locator('#password').fill(password);
  await page.getByRole('button', { name: 'Đăng nhập', exact: true }).click();
  await page.waitForURL((u) => u.pathname === '/events');
  await expectAccountEntry(page);
  await signOut(page);
});

test('sign in by phone (the tab is remembered); a complete account goes straight to next', async ({ page }) => {
  await page.goto('/login?next=%2Fevents%2Fdem-nhac-mua-ha');
  await page.getByRole('tab', { name: 'Số điện thoại' }).click();
  await phoneCode(page, phone);
  await page.waitForURL((u) => u.pathname === '/events/dem-nhac-mua-ha');
  await page.locator('#account').click();
  await page.locator('#logout').click();
  await page.waitForURL((u) => u.pathname === '/events');
  await page.goto('/login');
  await expect(page.getByRole('tab', { name: 'Số điện thoại' })).toHaveAttribute('aria-selected', 'true');
});

test('"Quên mật khẩu": phone sign-in → a new password without the old one → sign in with it', async ({ page }) => {
  await page.goto('/login?next=%2Fevents');
  await page.getByRole('tab', { name: 'Tên đăng nhập' }).click();
  await page.getByRole('button', { name: 'Quên mật khẩu? Đăng nhập bằng số điện thoại' }).click();
  await expect(page.getByRole('tab', { name: 'Số điện thoại' })).toHaveAttribute('aria-selected', 'true');
  await phoneCode(page, phone);
  await page.waitForURL((u) => u.pathname === '/account' && u.searchParams.get('reset') === '1' && u.hash === '#password');
  await expect(page.locator('#reset-note')).toHaveText('Đặt mật khẩu mới (không cần mật khẩu cũ trong 15 phút)');
  password = 'matkhaumoi456';
  await page.locator('#pw-new').fill(password);
  await page.locator('#pw-confirm').fill(password);
  await page.getByRole('button', { name: 'Đổi mật khẩu' }).click();
  await expect(page.locator('#password-done')).toHaveText('Đã đổi mật khẩu. Các thiết bị khác đã được đăng xuất.');
  await page.goto('/events');
  await signOut(page);

  await page.goto('/login?next=%2Fevents');
  await page.getByRole('tab', { name: 'Tên đăng nhập' }).click();
  await page.locator('#username').fill(username);
  await page.locator('#password').fill(password);
  await page.getByRole('button', { name: 'Đăng nhập', exact: true }).click();
  await page.waitForURL((u) => u.pathname === '/events');
  await signOut(page);
});

test('an account made by a phone code alone lands on next; the nav keeps a "Hoàn tất tài khoản" link', async ({ page }) => {
  await page.goto('/login?next=%2Fevents');
  await page.getByRole('tab', { name: 'Số điện thoại' }).click();
  await phoneCode(page, freshPhone());
  await page.waitForURL((u) => u.pathname === '/events');
  await expect(page.locator('#finish-account')).toHaveText('Hoàn tất tài khoản');
  await expect(page.locator('#finish-account')).toHaveAttribute('href', '/account?setup=1&next=%2Fevents');
  // the checkout is never interrupted: from there, the link is the only way to the form
  await page.goto('/checkout/dem-nhac-mua-ha');
  await expect(page.locator('#finish-account')).toHaveAttribute('href', '/account?setup=1&next=%2Fcheckout%2Fdem-nhac-mua-ha');
  expect(new URL(page.url()).pathname).toBe('/checkout/dem-nhac-mua-ha');
});
