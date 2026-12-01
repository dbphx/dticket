// /login?next= and /signup?next= (spec 04 §1.3, §4.3; plan "Password login and one-time profile").
// /login: two tabs, "Tên đăng nhập" (username + password, the default) and "Số điện thoại" (a one-time code; an
// e-mail still works for older accounts); the last tab is remembered per browser. "Quên mật khẩu" switches to
// the phone tab and, once signed in, lands on the account page's password section.
// /signup: phone → code → the "Thông tin tài khoản" form (PUT /v1/me/account) → next; a phone that already has a
// complete account is simply signed in.
// A sign-in always goes straight to `next` (an incomplete account only gets the nav link "Hoàn tất tài khoản");
// only the "Quên mật khẩu" flow lands on /account. A live dt_rt cookie skips the forms.
import type { Me } from './account.js';
import { accountForm, showApiError, wirePasswordToggle } from './account-form.js';
import { ApiError, type LoginAnswer } from './api.js';
import { channelOf, codeDigits, mmss } from './format.js';
import { errorMessage } from './i18n.js';
import { go } from './go.js';
import { authMode, loginUrl, safeNext, signupUrl } from './nav.js';
import { afterSignIn } from './setup.js';
import { $, shell } from './shell.js';
import { showWithCountdown, stopCountdown } from './retry-countdown.js';
import { forgetMine } from './my-tickets-store.js';
import { localStore } from './storage.js';
import { tablist } from './tabs.js';

export const LOGIN_TAB_KEY = 'dt_login_tab';

const mode = authMode(location.pathname);
const { t, api } = shell('login', mode === 'signup' ? 'Đăng ký' : 'Đăng nhập');
const params = new URLSearchParams(location.search);
const next = safeNext(params.get('next'), location.origin);
let reset = mode === 'login' && params.get('reset') === '1';
const pageTitle = mode === 'signup' ? t.login.signupTitle : t.login.title;
const pageLead = mode === 'signup' ? t.login.signupLead : t.login.lead;
document.title = `${pageTitle} — DTicket`;

const signin = $('signin');
// a native submit (script failed) must never put a password or code in a query string: POST to this very page
for (const id of ['pw-form', 'dest-form', 'code-form']) ($(id) as HTMLFormElement).action = location.pathname;
const pwForm = $('pw-form') as HTMLFormElement;
const destForm = $('dest-form') as HTMLFormElement;
const codeForm = $('code-form') as HTMLFormElement;
const accountStep = $('account-step');
const userInput = $('username') as HTMLInputElement;
const passInput = $('password') as HTMLInputElement;
const destInput = $('destination') as HTMLInputElement;
const codeInput = $('code') as HTMLInputElement;
const pwErr = $('pw-error');
const destErr = $('dest-error');
const codeErr = $('code-error');
const pwSubmit = $('pw-submit') as HTMLButtonElement;
const send = $('send') as HTMLButtonElement;
const verify = $('verify') as HTMLButtonElement;
const resend = $('resend') as HTMLButtonElement;
const devBox = $('dev-otp');
const board = $('board');
const live = $('live');
const doneNote = $('done-note');
const resetNote = $('reset-note');

// static copy
$('title').textContent = pageTitle;
$('lead').textContent = pageLead;
$('checking').textContent = t.login.checking;
$('stub-lbl').textContent = t.login.stubLabel;
$('board-lbl').textContent = t.login.boardLabel;
board.textContent = t.login.boardWaiting;
$('tabs').setAttribute('aria-label', t.login.tabsLabel);
$('tab-username').textContent = t.login.tabUsername;
$('tab-phone').textContent = t.login.tabPhone;
$('username-lbl').textContent = t.login.username;
$('password-lbl').textContent = t.login.password;
pwSubmit.textContent = t.login.signIn;
$('forgot').textContent = t.login.forgot;
resetNote.textContent = t.login.resetNote;
$('destination-lbl').textContent = mode === 'signup' ? t.login.phone : t.login.destination;
$('destination-hint').textContent = mode === 'signup' ? t.login.phoneHint : t.login.destinationHint;
$('dev-otp-fill').textContent = t.login.devFill;
send.textContent = mode === 'signup' ? t.login.signupSend : t.login.send;
$('code-lbl').textContent = t.login.code;
verify.textContent = t.login.verify;
$('change').textContent = t.login.change;
const sw = $('switch') as HTMLAnchorElement;
sw.textContent = mode === 'signup' ? t.login.toLogin : t.login.toSignup;
sw.href = mode === 'signup' ? loginUrl(next) : signupUrl(next);
wirePasswordToggle($('password-toggle') as HTMLButtonElement, passInput, t);

const tabs = mode === 'signup' ? null : tablist($('tabs'), {
  storage: localStore(), key: LOGIN_TAB_KEY, fallback: 'username', initial: reset ? 'phone' : null,
  onChange: () => { showError(pwErr, null); showError(destErr, null); },
});
if (mode === 'signup') {
  // sign-up is phone only: no tabs, the phone form alone (and no tabpanel naming it "Số điện thoại")
  $('tabs').hidden = true;
  $('panel-username').hidden = true;
  const panel = $('panel-phone');
  panel.hidden = false;
  panel.removeAttribute('role');
  panel.removeAttribute('aria-labelledby');
  destInput.setAttribute('inputmode', 'tel');
}
resetNote.hidden = !reset;

let challengeId = '';
let destination = '';
let devCode = '';
let resendAt = 0;
let timer: ReturnType<typeof setInterval> | undefined;
let busy = false;

function showError(box: HTMLElement, msg: string | null, ...inputs: HTMLInputElement[]): void {
  stopCountdown(box);
  box.textContent = msg ?? '';
  box.hidden = !msg;
  for (const i of inputs) {
    if (msg) i.setAttribute('aria-invalid', 'true');
    else i.removeAttribute('aria-invalid');
  }
}

type Step = 'signin' | 'code' | 'account' | 'done';

function step(s: Step): void {
  document.body.dataset.step = s;
  $('checking').hidden = true;
  signin.hidden = s !== 'signin';
  codeForm.hidden = s !== 'code';
  accountStep.hidden = s !== 'account';
  doneNote.hidden = s !== 'done';
  devBox.hidden = s !== 'code' || !devCode;
  $('title').textContent = s === 'code' ? t.login.codeTitle : s === 'account' ? t.account.formTitle : pageTitle;
  $('lead').textContent = s === 'code' ? t.login.codeLead(destination) : s === 'account' ? t.account.formLead : pageLead;
  board.textContent = s === 'signin' ? t.login.boardWaiting : s === 'code' ? t.login.boardSent : 'OK';
  if (s === 'code') codeInput.focus();
  else if (s === 'signin') (mode === 'signup' || tabs?.current() === 'phone' ? destInput : userInput).focus();
}

// --- after a sign-in -------------------------------------------------------------------------------------

async function readMe(): Promise<Me | null> {
  try {
    return (await api.call<Me>('GET', '/v1/me', { auth: true })).data;
  } catch {
    return null; // unreadable: `next` still works (the checkout reads the profile itself)
  }
}

/** /signup after the code (or with a live session): the "Thông tin tài khoản" form, then `next`. */
function showAccountForm(me: Me | null): void {
  const f = accountForm(document, {
    t, api, me, submitLabel: t.account.save,
    onDone: () => go.replace(next),
  });
  accountStep.replaceChildren(f.form);
  step('account');
  f.focus();
}

/** Signed in (a token is stored): where to now. */
async function afterLogin(byPhone: boolean): Promise<void> {
  const me = await readMe();
  if (mode === 'signup') {
    if (me?.profileComplete === false) return showAccountForm(me);
    // this phone already has a complete account: signed in, nothing to fill in
    doneNote.textContent = t.login.existingAccount;
    step('done');
    live.textContent = t.login.existingAccount;
    setTimeout(() => go.replace(next), 1500);
    return;
  }
  go.replace(afterSignIn({ me, next, reset: reset && byPhone }));
}

// --- username + password -------------------------------------------------------------------------------

pwForm.addEventListener('submit', async (ev) => {
  ev.preventDefault();
  if (busy || pwSubmit.disabled) return;
  const username = userInput.value.trim();
  const password = passInput.value;
  if (!username || !password) {
    showError(pwErr, t.login.credentialsRequired, ...(username ? [] : [userInput]), ...(password ? [] : [passInput]));
    (username ? passInput : userInput).focus();
    return;
  }
  busy = true;
  pwSubmit.disabled = true;
  pwSubmit.textContent = t.login.signingIn;
  showError(pwErr, null, userInput, passInput);
  let wait = false;
  try {
    const r = await api.call<LoginAnswer>('POST', '/v1/auth/password/login', { body: { username, password } });
    api.setToken(r.data.accessToken);
    forgetMine(localStore()); // a new sign-in: no offline tickets of whoever used this browser before
    board.textContent = 'OK';
    await afterLogin(false);
    return;
  } catch (e) {
    showError(pwErr, errorMessage(t, e), userInput, passInput);
    if (e instanceof ApiError && e.code === 'RATE_LIMITED') {
      // the wait counts down in the message; the button comes back at zero
      wait = true;
      showApiError(pwErr, t, e, () => { pwSubmit.disabled = false; });
    } else if (e instanceof ApiError && e.code === 'INVALID_CREDENTIALS') {
      passInput.select();
    }
  } finally {
    busy = false;
    pwSubmit.textContent = t.login.signIn;
    if (!wait) pwSubmit.disabled = false;
  }
});

$('forgot').addEventListener('click', () => {
  reset = true;
  resetNote.hidden = false;
  const u = new URL(location.href);
  u.searchParams.set('reset', '1');
  history.replaceState(history.state, '', u.pathname + u.search + u.hash);
  tabs?.select('phone', { focus: false });
  destInput.focus();
});

// --- phone (one-time code) -----------------------------------------------------------------------------

function tick(): void {
  const left = (resendAt - Date.now()) / 1000;
  if (left > 0) {
    resend.disabled = true;
    resend.textContent = t.login.resendIn(mmss(left));
  } else {
    resend.disabled = busy;
    resend.textContent = t.login.resend;
    if (timer) clearInterval(timer);
    timer = undefined;
  }
}

function startCountdown(seconds: number): void {
  resendAt = Date.now() + seconds * 1000;
  if (timer) clearInterval(timer);
  timer = setInterval(tick, 250);
  tick();
}

/** An api refusal in a box: a message with a wait ("Thử lại sau 12 giây") counts down live to "Bạn có thể thử lại." */
function showOtpError(box: HTMLElement, input: HTMLInputElement, e: unknown): void {
  showError(box, errorMessage(t, e), input);
  showWithCountdown(box, e, { render: (x) => errorMessage(t, x), doneText: t.canRetry });
}

/** Dev/test builds of the api answer the code itself (devCode); show it in place of an SMS. */
function showDevCode(code: string | undefined): void {
  devCode = code && /^[0-9]{6}$/.test(code) ? code : '';
  $('dev-otp-text').textContent = devCode ? t.login.devCode(devCode) : '';
  devBox.hidden = !devCode;
}

async function requestCode(): Promise<boolean> {
  const raw = destInput.value.trim();
  if (mode === 'signup' && (!raw || channelOf(raw) !== 'sms')) {
    showError(destErr, t.login.phoneRequired, destInput);
    return false;
  }
  if (!raw) {
    showError(destErr, errorMessage(t, new ApiError(400, 'VALIDATION_FAILED')), destInput);
    return false;
  }
  const r = await api.call<{ challengeId: string; resendAfter?: number; devCode?: string }>('POST', '/v1/auth/otp/request', {
    body: { channel: channelOf(raw), destination: raw, purpose: 'login' },
  });
  challengeId = r.data.challengeId;
  destination = raw;
  showDevCode(r.data.devCode);
  startCountdown(r.data.resendAfter && r.data.resendAfter > 0 ? r.data.resendAfter : 60);
  return true;
}

destForm.addEventListener('submit', async (ev) => {
  ev.preventDefault();
  if (busy) return;
  busy = true;
  send.disabled = true;
  send.textContent = t.login.sending;
  showError(destErr, null, destInput);
  try {
    if (await requestCode()) {
      codeInput.value = '';
      showError(codeErr, null, codeInput);
      step('code');
      live.textContent = t.login.codeLead(destination);
    }
  } catch (e) {
    showOtpError(destErr, destInput, e);
    if (e instanceof ApiError && e.code === 'RATE_LIMITED' && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    send.disabled = false;
    send.textContent = mode === 'signup' ? t.login.signupSend : t.login.send;
  }
});

async function submitCode(): Promise<void> {
  if (busy) return;
  const code = codeDigits(codeInput.value);
  codeInput.value = code;
  if (code.length !== 6) {
    showError(codeErr, errorMessage(t, new ApiError(400, 'OTP_INVALID')), codeInput);
    return;
  }
  busy = true;
  verify.disabled = true;
  verify.textContent = t.login.verifying;
  showError(codeErr, null, codeInput);
  try {
    const r = await api.call<LoginAnswer>('POST', '/v1/auth/otp/verify', { body: { challengeId, code } });
    api.setToken(r.data.accessToken);
    forgetMine(localStore()); // a new sign-in: no offline tickets of whoever used this browser before
    board.textContent = 'OK';
    await afterLogin(true);
    return;
  } catch (e) {
    showOtpError(codeErr, codeInput, e);
    codeInput.select();
  } finally {
    busy = false;
    verify.disabled = false;
    verify.textContent = t.login.verify;
    tick();
  }
}

codeForm.addEventListener('submit', (ev) => {
  ev.preventDefault();
  void submitCode();
});
codeInput.addEventListener('input', () => {
  const d = codeDigits(codeInput.value);
  if (d !== codeInput.value) codeInput.value = d;
  if (d.length === 6) void submitCode(); // SMS autofill / paste completes the step
});

$('dev-otp-fill').addEventListener('click', () => {
  if (!devCode) return;
  codeInput.value = devCode;
  void submitCode();
});

resend.addEventListener('click', async () => {
  if (busy || Date.now() < resendAt) return;
  busy = true;
  resend.disabled = true;
  showError(codeErr, null, codeInput);
  try {
    await requestCode();
    codeInput.value = '';
    devBox.hidden = !devCode;
    codeInput.focus();
    live.textContent = t.login.codeLead(destination);
  } catch (e) {
    showOtpError(codeErr, codeInput, e);
    if (e instanceof ApiError && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    tick();
  }
});

$('change').addEventListener('click', () => {
  showError(destErr, null, destInput);
  showDevCode(undefined);
  step('signin');
  destInput.select();
});

// Already signed in on this browser (refresh cookie): straight to `next` ;
// /signup with an account still to complete shows its form.
void api.refresh().then(async (ok) => {
  if (!ok) return step('signin');
  if (mode === 'signup') {
    const me = await readMe();
    if (me?.profileComplete === false) return showAccountForm(me);
  }
  go.replace(next);
}, () => step('signin')); // api unreachable: the form shows the error on submit
