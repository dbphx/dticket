// /login?next= (spec 04 §1.3): destination → 6-digit code (autocomplete one-time-code), resend countdown,
// then back to `next` (same origin only). A live dt_rt cookie skips the form.
import { ApiError, type LoginAnswer } from './api.js';
import { channelOf, codeDigits, mmss } from './format.js';
import { errorMessage } from './i18n.js';
import { safeNext } from './nav.js';
import { $, shell } from './shell.js';

const { t, api } = shell('login', 'Đăng nhập');
document.title = `${t.login.title} — dticket`;
const next = safeNext(new URLSearchParams(location.search).get('next'), location.origin);

const destForm = $('dest-form') as HTMLFormElement;
const codeForm = $('code-form') as HTMLFormElement;
const destInput = $('destination') as HTMLInputElement;
const codeInput = $('code') as HTMLInputElement;
const destErr = $('dest-error');
const codeErr = $('code-error');
const send = $('send') as HTMLButtonElement;
const verify = $('verify') as HTMLButtonElement;
const resend = $('resend') as HTMLButtonElement;
const board = $('board');
const live = $('live');

// static copy
$('title').textContent = t.login.title;
$('lead').textContent = t.login.lead;
$('checking').textContent = t.login.checking;
$('stub-lbl').textContent = t.login.stubLabel;
$('board-lbl').textContent = t.login.boardLabel;
board.textContent = t.login.boardWaiting;
$('destination-lbl').textContent = t.login.destination;
$('destination-hint').textContent = t.login.destinationHint;
send.textContent = t.login.send;
$('code-lbl').textContent = t.login.code;
verify.textContent = t.login.verify;
$('change').textContent = t.login.change;

let challengeId = '';
let destination = '';
let resendAt = 0;
let timer: ReturnType<typeof setInterval> | undefined;
let busy = false;

function showError(box: HTMLElement, input: HTMLInputElement, msg: string | null): void {
  box.textContent = msg ?? '';
  box.hidden = !msg;
  if (msg) input.setAttribute('aria-invalid', 'true');
  else input.removeAttribute('aria-invalid');
}

function step(s: 'destination' | 'code'): void {
  document.body.dataset.step = s;
  $('checking').hidden = true;
  destForm.hidden = s !== 'destination';
  codeForm.hidden = s !== 'code';
  $('title').textContent = s === 'code' ? t.login.codeTitle : t.login.title;
  $('lead').textContent = s === 'code' ? t.login.codeLead(destination) : t.login.lead;
  board.textContent = s === 'code' ? t.login.boardSent : t.login.boardWaiting;
  (s === 'code' ? codeInput : destInput).focus();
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

async function requestCode(): Promise<boolean> {
  const raw = destInput.value.trim();
  if (!raw) {
    showError(destErr, destInput, errorMessage(t, new ApiError(400, 'VALIDATION_FAILED')));
    return false;
  }
  const r = await api.call<{ challengeId: string; resendAfter?: number }>('POST', '/v1/auth/otp/request', {
    body: { channel: channelOf(raw), destination: raw, purpose: 'login' },
  });
  challengeId = r.data.challengeId;
  destination = raw;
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
    showError(destErr, destInput, errorMessage(t, e));
    if (e instanceof ApiError && e.code === 'RATE_LIMITED' && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    send.disabled = false;
    send.textContent = t.login.send;
  }
});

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
    location.replace(next);
    return;
  } catch (e) {
    showError(codeErr, codeInput, errorMessage(t, e));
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

resend.addEventListener('click', async () => {
  if (busy || Date.now() < resendAt) return;
  busy = true;
  resend.disabled = true;
  showError(codeErr, codeInput, null);
  try {
    await requestCode();
    codeInput.value = '';
    codeInput.focus();
    live.textContent = t.login.codeLead(destination);
  } catch (e) {
    showError(codeErr, codeInput, errorMessage(t, e));
    if (e instanceof ApiError && e.retryAfterS) startCountdown(e.retryAfterS);
  } finally {
    busy = false;
    tick();
  }
});

$('change').addEventListener('click', () => {
  showError(destErr, destInput, null);
  step('destination');
  destInput.select();
});

// Already signed in on this browser (refresh cookie): straight to `next`.
void api.refresh().then((ok) => {
  if (ok) location.replace(next);
  else step('destination');
}, () => step('destination')); // api unreachable: the form shows the error on submit
