// /login?next= and /signup?next= (spec 04 §1.3, §4.3): destination → 6-digit code (autocomplete
// one-time-code), resend countdown, then back to `next` (same origin only). /signup also asks the full name
// and takes a phone number only (checkout needs a verified phone); a signed-in buyer without a name gets
// the profile step before `next`. A live dt_rt cookie skips the form.
import { ApiError, type LoginAnswer } from './api.js';
import { channelOf, cleanFullName, codeDigits, mmss } from './format.js';
import { errorMessage } from './i18n.js';
import { authMode, loginUrl, safeNext, signupUrl } from './nav.js';
import { $, shell } from './shell.js';
import { showWithCountdown, stopCountdown } from './retry-countdown.js';

const mode = authMode(location.pathname);
const { t, api } = shell('login', mode === 'signup' ? 'Đăng ký' : 'Đăng nhập');
const next = safeNext(new URLSearchParams(location.search).get('next'), location.origin);
const pageTitle = mode === 'signup' ? t.login.signupTitle : t.login.title;
const pageLead = mode === 'signup' ? t.login.signupLead : t.login.lead;
document.title = `${pageTitle} — DTicket`;

const destForm = $('dest-form') as HTMLFormElement;
const codeForm = $('code-form') as HTMLFormElement;
const profileForm = $('profile-form') as HTMLFormElement;
const destInput = $('destination') as HTMLInputElement;
const nameInput = $('full-name') as HTMLInputElement;
const codeInput = $('code') as HTMLInputElement;
const profileInput = $('profile-name') as HTMLInputElement;
const destErr = $('dest-error');
const codeErr = $('code-error');
const profileErr = $('profile-error');
const send = $('send') as HTMLButtonElement;
const verify = $('verify') as HTMLButtonElement;
const resend = $('resend') as HTMLButtonElement;
const save = $('profile-save') as HTMLButtonElement;
const devBox = $('dev-otp');
const board = $('board');
const live = $('live');

// static copy
$('title').textContent = pageTitle;
$('lead').textContent = pageLead;
$('checking').textContent = t.login.checking;
$('stub-lbl').textContent = t.login.stubLabel;
$('board-lbl').textContent = t.login.boardLabel;
board.textContent = t.login.boardWaiting;
$('destination-lbl').textContent = mode === 'signup' ? t.login.phone : t.login.destination;
$('destination-hint').textContent = mode === 'signup' ? t.login.phoneHint : t.login.destinationHint;
$('full-name-lbl').textContent = t.login.fullName;
$('full-name-hint').textContent = t.login.fullNameHint;
$('profile-name-lbl').textContent = t.login.fullName;
$('dev-otp-fill').textContent = t.login.devFill;
send.textContent = mode === 'signup' ? t.login.signupSend : t.login.send;
$('code-lbl').textContent = t.login.code;
verify.textContent = t.login.verify;
$('change').textContent = t.login.change;
save.textContent = t.login.profileSave;
const sw = $('switch') as HTMLAnchorElement;
sw.textContent = mode === 'signup' ? t.login.toLogin : t.login.toSignup;
sw.href = mode === 'signup' ? loginUrl(next) : signupUrl(next);
if (mode === 'signup') {
  $('name-field').hidden = false;
  nameInput.required = true;
  destInput.setAttribute('inputmode', 'tel');
  destInput.setAttribute('autocomplete', 'tel');
}

let challengeId = '';
let destination = '';
let fullName: string | null = null; // signup: the name to store once the code is right
let devCode = '';
let resendAt = 0;
let timer: ReturnType<typeof setInterval> | undefined;
let busy = false;

function showError(box: HTMLElement, input: HTMLInputElement, msg: string | null): void {
  stopCountdown(box);
  box.textContent = msg ?? '';
  box.hidden = !msg;
  if (msg) input.setAttribute('aria-invalid', 'true');
  else input.removeAttribute('aria-invalid');
}

function step(s: 'destination' | 'code' | 'profile'): void {
  document.body.dataset.step = s;
  $('checking').hidden = true;
  destForm.hidden = s !== 'destination';
  codeForm.hidden = s !== 'code';
  profileForm.hidden = s !== 'profile';
  devBox.hidden = s !== 'code' || !devCode;
  $('title').textContent = s === 'code' ? t.login.codeTitle : s === 'profile' ? t.login.profileTitle : pageTitle;
  $('lead').textContent = s === 'code' ? t.login.codeLead(destination) : s === 'profile' ? t.login.profileLead : pageLead;
  board.textContent = s === 'destination' ? t.login.boardWaiting : t.login.boardSent;
  const focus = s === 'code' ? codeInput : s === 'profile' ? profileInput : mode === 'signup' ? nameInput : destInput;
  focus.focus();
}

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
function showApiError(box: HTMLElement, input: HTMLInputElement, e: unknown): void {
  showError(box, input, errorMessage(t, e));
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
  if (mode === 'signup') {
    const name = cleanFullName(nameInput.value);
    if (!name) {
      showError(destErr, nameInput, t.login.nameInvalid);
      return false;
    }
    nameInput.removeAttribute('aria-invalid');
    if (!raw || channelOf(raw) !== 'sms') {
      showError(destErr, destInput, t.login.phoneRequired);
      return false;
    }
    fullName = name;
  }
  if (!raw) {
    showError(destErr, destInput, errorMessage(t, new ApiError(400, 'VALIDATION_FAILED')));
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
  showError(destErr, destInput, null);
  try {
    if (await requestCode()) {
      codeInput.value = '';
      showError(codeErr, codeInput, null);
      step('code');
      live.textContent = t.login.codeLead(destination);
    }
  } catch (e) {
    showApiError(destErr, destInput, e);
    if (e instanceof ApiError && e.code === 'RATE_LIMITED' && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    send.disabled = false;
    send.textContent = mode === 'signup' ? t.login.signupSend : t.login.send;
  }
});

/** PATCH /v1/me with the full name (throws ApiError when it is not stored). */
async function saveName(name: string): Promise<void> {
  await api.call('PATCH', '/v1/me', { auth: true, body: { fullName: name } });
}

/** Signed in: store the signup name, or ask for one, then `next`. */
async function afterLogin(a: LoginAnswer): Promise<void> {
  const known = a.customer?.fullName ?? null;
  if (mode === 'signup' && fullName && !(a.isNewCustomer === false && known)) {
    try {
      await saveName(fullName);
      location.replace(next);
      return;
    } catch {
      profileInput.value = fullName; // could not store it: the profile step retries with the same name
      step('profile');
      return;
    }
  }
  if (mode === 'signup' && a.isNewCustomer === false && known) live.textContent = t.login.existingAccount;
  if (!known) {
    if (fullName) profileInput.value = fullName;
    step('profile');
    return;
  }
  location.replace(next);
}

async function submitCode(): Promise<void> {
  if (busy) return;
  const code = codeDigits(codeInput.value);
  codeInput.value = code;
  if (code.length !== 6) {
    showError(codeErr, codeInput, errorMessage(t, new ApiError(400, 'OTP_INVALID')));
    return;
  }
  busy = true;
  verify.disabled = true;
  verify.textContent = t.login.verifying;
  showError(codeErr, codeInput, null);
  try {
    const r = await api.call<LoginAnswer>('POST', '/v1/auth/otp/verify', { body: { challengeId, code } });
    api.setToken(r.data.accessToken);
    board.textContent = 'OK';
    await afterLogin(r.data);
    return;
  } catch (e) {
    showApiError(codeErr, codeInput, e);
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
  showError(codeErr, codeInput, null);
  try {
    await requestCode();
    codeInput.value = '';
    devBox.hidden = !devCode;
    codeInput.focus();
    live.textContent = t.login.codeLead(destination);
  } catch (e) {
    showApiError(codeErr, codeInput, e);
    if (e instanceof ApiError && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    tick();
  }
});

$('change').addEventListener('click', () => {
  showError(destErr, destInput, null);
  showDevCode(undefined);
  step('destination');
  destInput.select();
});

profileForm.addEventListener('submit', async (ev) => {
  ev.preventDefault();
  if (busy) return;
  const name = cleanFullName(profileInput.value);
  if (!name) {
    showError(profileErr, profileInput, t.login.nameInvalid);
    return;
  }
  busy = true;
  save.disabled = true;
  save.textContent = t.login.saving;
  showError(profileErr, profileInput, null);
  try {
    await saveName(name);
    location.replace(next);
  } catch (e) {
    showApiError(profileErr, profileInput, e);
  } finally {
    busy = false;
    save.disabled = false;
    save.textContent = t.login.profileSave;
  }
});

// Already signed in on this browser (refresh cookie): straight to `next`, through the profile step when
// the account has no name yet.
void api.refresh().then(async (ok) => {
  if (!ok) return step('destination');
  try {
    const me = await api.call<{ fullName: string | null }>('GET', '/v1/me', { auth: true });
    if (!me.data.fullName) return step('profile');
  } catch {
    // profile unreadable: the checkout still works without it
  }
  location.replace(next);
}, () => step('destination')); // api unreachable: the form shows the error on submit
