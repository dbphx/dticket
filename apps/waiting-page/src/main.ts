// Waiting page entry (spec 06 §7, §9.2; spec 04 "/waiting"; Task 12 rulings 1–9 and review fixes).
import { deviceHash } from './device.js';
import { AdmissionCoordinator, backoffMs, isTransient, type AdmissionInfo, type CheckoutFull } from './admission.js';
import { BotCheck, botCheckLine, isBotCheckFailed, type BotCheckPhase } from './bot-check.js';
import { ServerClock } from './clock.js';
import { pickStrings } from './i18n.js';
import { chosenLang, langSwitch } from './lang.js';
import { errorText, secondsLeft, waitSeconds } from './errors.js';
import { catchUnexpected, watchErrors } from './error-visible.js';
import { GenWatcher, QueueClient, WrApiError } from './queue-client.js';
import { eventParam } from './queue-select.js';
import {
  ACCESS_KEY, ADMISSION_KEY, eventPageOf, handoffToken, loginTarget, memoryStorage, purgeExpiredAdmission, safeReturn, sdel, sget, sset, tokenSubject,
} from './session.js';
import type { StatusJson } from './types.js';
import { TokenKeeper, refreshAccessToken } from './token-keeper.js';
import { TurnstileWidget, type TurnstileState } from './turnstile.js';
import { Ui } from './ui.js';
import { GATE_OFF_NOTICE_MS, GateOffWatch, view } from './view.js';

/** The web login page on this origin (apps/web /login?next=); it stores the token under ACCESS_KEY. */
const LOGIN_URL: string = import.meta.env.VITE_LOGIN_URL || '/login';
const GEN_DELAY_MS = 20_000;
/** `?fastgen=1` (e2e hook): only ever shortens the gen-change delay, to 0–1 s. */
const FASTGEN_DELAY_MS = 1_000;
/** A PRE ticket while the queue is already ACTIVE: ask again if no gen change brought us a number. */
const PRE_RECHECK_MS = 25_000;

const params = new URLSearchParams(location.search);
/** Always an absolute URL on this origin (review fix 1). */
const ret = safeReturn(params.get('return'), location.origin);
/** "Về trang sự kiện" when the turn is over (the checkout's event; null for any other return). */
const eventPage = eventPageOf(ret);
/** An old link from the checkout (time to buy ran out): a note only — never joins the queue by itself. */
const requeued = params.get('expired') === '1';
/** The event the buyer queues for (`event`, a lower-case uuid; anything else is ignored → the main queue). */
const event = eventParam(params);
const fastgen = params.get('fastgen') === '1';
const lang = chosenLang();
const strings = pickStrings(lang);
document.querySelector('header.top')?.append(langSwitch(document, lang));
// an error is seen also when its place is scrolled away or covered, and a failure nobody caught still tells the
// buyer (error-visible.ts)
const errorsInView = watchErrors(document, { closeLabel: strings.closeError });
if (errorsInView) catchUnexpected(window, errorsInView, (e) => errorText(strings, e));

let local: Storage;
try {
  local = window.localStorage;
} catch {
  local = memoryStorage();
}
let session: Storage;
try {
  session = window.sessionStorage;
} catch {
  session = memoryStorage();
}
purgeExpiredAdmission(session, Date.now());

/** Dev/e2e builds only (`pnpm pages:build` sets it): accept the `#token=` hand-off. */
const DEV_TOKEN_FRAGMENT = import.meta.env.VITE_DEV_TOKEN_FRAGMENT === '1';
// Says so in the console. The text exists only in a bundle built with the flag (dead code otherwise), so it is
// also the marker tools/web/prod-build.mjs looks for in a production artifact: keep the env name in it.
if (DEV_TOKEN_FRAGMENT) console.info('dticket dev build: VITE_DEV_TOKEN_FRAGMENT=1, the #token= hand-off is on');

/**
 * Ruling 2: the token lives in sessionStorage only (ACCESS_KEY, written by the web /login page). In dev
 * builds a `#token=` fragment is taken once and moved there; any build strips it from the URL.
 */
function takeToken(): string | null {
  const { token: fromHash, strip } = handoffToken(location.hash, DEV_TOKEN_FRAGMENT);
  if (strip) history.replaceState(history.state, '', location.pathname + location.search);
  if (fromHash) sset(session, ACCESS_KEY, fromHash);
  return fromHash ?? sget(session, ACCESS_KEY);
}

let token = takeToken();
/** Renews the 15 min access token with the dt_rt cookie (as the web app does) instead of sending to /login. */
const keeper = new TokenKeeper({
  read: () => token,
  write: (t) => {
    token = t;
    if (t) sset(session, ACCESS_KEY, t);
    else sdel(session, ACCESS_KEY);
  },
  refresh: () => refreshAccessToken(),
});
const clock = new ServerClock();
const client = new QueueClient({
  base: '', storage: local, event,
  openChannel: (name) => new BroadcastChannel(name),
  onQueue: (_qid, ch) => enterQueue(ch),
  accessToken: async () => {
    const t = await keeper.get(); // renewed first when missing or about to lapse
    if (!t) throw new WrApiError(401, 'UNAUTHENTICATED');
    return t;
  },
  subject: () => tokenSubject(token),
  deviceHash: () => deviceHash(local),
  onServerTime: (st, sent, received) => clock.observeServerTime(st, sent, received),
});

/**
 * GO-API-132: Cloudflare Turnstile before the queue. The site key is baked in at build time
 * (VITE_TURNSTILE_SITE_KEY, as apps/web); none (unit tests, `pnpm dev` without keys) → the dev token (bot-check.ts).
 */
const TURNSTILE_SITE_KEY: string | null = (import.meta.env.VITE_TURNSTILE_SITE_KEY as string | undefined)?.trim() || null;
/** The verification line: what the buyer sees while a token is being obtained. */
let botPhase: BotCheckPhase = 'idle';
let botInteractive = false;
/** Set once `ui` exists: widget callbacks are async, but never touch `ui` before it is made. */
let uiUp = false;
function onTurnstileState(st: TurnstileState): void {
  botInteractive = st === 'interactive';
  showBotCheck();
}
function showBotCheck(): void {
  if (!uiUp) return;
  ui.botCheck(botCheckLine(strings, botPhase, botInteractive));
}
const widget = (id: string, action: string) => {
  const el = document.getElementById(id)!;
  // 320 px screens: the compact widget (150 px) fits the card; wider ones take its width (flexible, ≥ 300 px)
  const size = el.getBoundingClientRect().width >= 300 ? 'flexible' : 'compact';
  return new TurnstileWidget(TURNSTILE_SITE_KEY, el, undefined, lang, {
    // execute: idle until an attempt asks (no background solves while the buyer waits; expired: not refreshed)
    action, appearance: 'interaction-only', execution: 'execute', theme: 'auto', size, onState: onTurnstileState,
  });
};
const botCheck = new BotCheck(widget('turnstile-join', 'wr-join'), widget('turnstile-redeem', 'wr-redeem'), (p) => {
  botPhase = p;
  if (p !== 'checking') botInteractive = false;
  showBotCheck();
});
botCheck.warm();

let status: StatusJson | null = null;
let pollFailed = false;
let bootstrapped = false;
let bootstrapping = false;
let autoJoinTried = false;
let leftByUser = false;
let joining = false;
let leaving = false;
let navigating = false;
let lastMeAt = 0;
let error: string | null = null;
/** The refusal on screen whose wait is counting down (Retry-After), and when it ends; null = none. */
let errorWait: { e: unknown; until: number } | null = null;
let notice: string | null = null;
/** Our number was called but the checkout is full (maxActive buyers on it): we wait for a free place. */
let full: CheckoutFull | null = null;
/** Bumped when the page moves to another queue: work started for the old one does not count for the new one. */
let queueEpoch = 0;
let queueKnown = false;
/** This page has seen its queue live (not OFF): an OFF from now on means the waiting room was switched off. */
const gateWatch = new GateOffWatch();
let offTimer: ReturnType<typeof setTimeout> | undefined;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function go(url: string): void {
  if (navigating) return;
  navigating = true;
  location.assign(url);
}

/**
 * A 401 (or no token): renew with the cookie and carry on; only when the cookie session is over (or a renewed
 * token is refused right away) does the buyer go to /login. The queue place is kept either way.
 */
let recovering = false;
function goLogin(): void {
  if (navigating || recovering) return;
  recovering = true;
  void keeper.recover().then((ok) => {
    recovering = false;
    if (ok) {
      render(); // the next poll / action runs with the new token
      return;
    }
    sdel(session, ACCESS_KEY);
    token = null;
    const target = loginTarget(LOGIN_URL, location.pathname, location.search);
    if (target) go(target);
    else console.error('waiting page served at the login path; not redirecting (gateway route missing)');
  });
}

function messageFor(e: unknown): string {
  return errorText(strings, e);
}

/** Shows a refused call (null for WR_OFF); a named wait counts down and keeps "Vào hàng chờ" off meanwhile. */
function setError(e: unknown): void {
  error = failText(e);
  const w = error === null ? null : waitSeconds(e);
  errorWait = w ? { e, until: Date.now() + w * 1000 } : null;
}

function clearError(): void {
  error = null;
  errorWait = null;
}

/** WR_OFF: the queue is not live (any more). No error text: ask the status now and the OFF view sends the buyer back. */
function isOff(e: unknown): boolean {
  if (!(e instanceof WrApiError) || e.code !== 'WR_OFF') return false;
  client.refreshStatus();
  return true;
}

/** The text to show for a failed call (null for WR_OFF, see isOff). */
function failText(e: unknown): string | null {
  return isOff(e) ? null : messageFor(e);
}

async function me(): Promise<void> {
  lastMeAt = Date.now();
  try {
    await client.me();
  } catch (e) {
    if (e instanceof WrApiError && e.status === 401) return goLogin();
    // WR_TICKET_EXPIRED: the client already dropped (NO_ENTRY) or marked spent the ticket of the queue the call was for
    if (isOff(e)) return;
    if (!(e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED')) throw e;
  } finally {
    render();
  }
}

async function bootstrap(): Promise<void> {
  if (bootstrapping || bootstrapped) return;
  bootstrapping = true;
  const epoch = queueEpoch;
  try {
    for (let attempt = 0; ; attempt++) {
      try {
        await me();
        break;
      } catch (e) {
        if (!isTransient(e)) break;
        await sleep(backoffMs(attempt));
      }
    }
    if (epoch === queueEpoch) bootstrapped = true; // else the new queue bootstraps on the next render
  } finally {
    bootstrapping = false;
    render();
  }
}

async function join(auto: boolean): Promise<void> {
  if (joining) return;
  joining = true;
  clearError();
  notice = null;
  render();
  try {
    for (let attempt = 0; ; attempt++) {
      try {
        // a fresh single-use Turnstile token for every attempt (bot-check.ts)
        await client.join(await botCheck.joinToken());
        leftByUser = false;
        return;
      } catch (e) {
        if (e instanceof WrApiError && e.status === 401) return goLogin();
        if (isBotCheckFailed(e)) botCheck.joinRefused(); // the next attempt solves a new challenge
        if (!auto || !isTransient(e)) {
          setError(e);
          return;
        }
        await sleep(Math.max(backoffMs(attempt), e instanceof WrApiError && e.retryAfterS ? e.retryAfterS * 1000 : 0));
      }
    }
  } finally {
    joining = false;
    render();
  }
}

/** This tab takes the admission to checkout (leader on success, or a follower's "Mở ở tab này"). */
function admit(a: AdmissionInfo): void {
  if (navigating) return;
  document.title = strings.admittedTitle;
  try {
    navigator.vibrate?.(200);
  } catch {
    // vibrate may be blocked (no user gesture); not important
  }
  sset(session, ADMISSION_KEY, JSON.stringify({ admission: a.admission, expiresAt: a.expiresAt }));
  go(ret);
}

/** Review fix 3: only the leader redeems; the other tabs are told and offer to open checkout there. One per queue. */
let admission: AdmissionCoordinator | null = null;
const newAdmission = (channel: BroadcastChannel) => new AdmissionCoordinator({
  redeem: () => botCheck.redeemWith((token) => client.redeem(token)), // strict / flagged: a wr-redeem token
  isLeader: () => client.isLeader(),
  channel,
  onAdmitted: (r) => admit(r),
  onOtherTab: () => render(),
  onAuth: () => goLogin(),
  onNotYet: () => void me().catch(() => {}),
  onFull: (f) => {
    const changed = (f?.maxActive ?? -1) !== (full?.maxActive ?? -1) || !!f !== !!full || f?.ahead !== full?.ahead;
    full = f;
    if (changed) render();
  },
  onError: (e) => {
    if (e instanceof WrApiError && (e.code === 'WR_TICKET_EXPIRED' || e.code === 'WR_REVOKED')) clearError();
    else setError(e);
    render();
  },
});

/**
 * The client now waits in a queue (the first status, or its qid changed: the event's queue went live, or ended
 * → main / OFF). Admissions are coordinated on that queue's channel; on a change the old queue's work is
 * dropped and the new queue is read afresh (its ticket, if any, comes back with me()).
 */
function enterQueue(channel: BroadcastChannel): void {
  admission?.stop();
  admission = newAdmission(channel);
  admission.start();
  if (!queueKnown) {
    queueKnown = true;
    return;
  }
  queueEpoch++;
  gateWatch.reset(); // another queue: its OFF is not this one switched off
  status = null; // the old queue's status must not re-arm the switched-off notice before the new one arrives
  if (offTimer) { clearTimeout(offTimer); offTimer = undefined; }
  bootstrapped = false;
  autoJoinTried = false;
  leftByUser = false;
  lastMeAt = 0;
  full = null;
  clearError();
  notice = null;
  genWatcher.reset();
  if (!navigating) sdel(session, ADMISSION_KEY); // an admission of the old queue is not for this one
}

async function leave(): Promise<void> {
  if (leaving) return;
  leaving = true;
  clearError();
  try {
    await client.leave();
    leftByUser = true;
    notice = strings.left;
  } catch (e) {
    if (e instanceof WrApiError && e.status === 401) return goLogin();
    setError(e);
  } finally {
    leaving = false;
    render();
  }
}

const ui = new Ui(strings, {
  onJoin: () => void join(false),
  onLeave: () => void leave(),
  onOpenHere: () => {
    const a = admission?.otherTab();
    if (a) admit(a);
  },
  onRetryCheck: () => {
    clearError();
    admission?.retryNow();
    render();
  },
});
uiUp = true;

function render(): void {
  // a refusal that named its wait: count it down here (render runs every second), then say it is over
  let waiting = false;
  if (errorWait) {
    const left = secondsLeft(errorWait.until, Date.now());
    if (left > 0) {
      error = errorText(strings, errorWait.e, left);
      waiting = true;
    } else {
      error = strings.canRetry;
      errorWait = null;
    }
  }
  const ticket = client.ticket();
  const base = view(status, ticket, clock, { strings, pollFailed });
  // called, but every checkout place is taken: say so instead of "taking you to checkout"
  const vm = gateWatch.see(base.kind === 'CALLED' && full
    ? { ...base, headline: strings.calledFull, detail: full.ahead ? strings.calledAheadDetail : strings.calledFullDetail(full.maxActive), held: true }
    : base, !!status, strings);
  const turn = vm.kind === 'CALLED' || vm.kind === 'ADMITTED';
  ui.render(vm, {
    error, notice: vm.kind === 'JOIN' || vm.kind === 'PREQUEUE' ? notice : null, seq: ticket?.seq ?? null,
    busy: joining || leaving || waiting, errorTicking: waiting, otherTab: turn && (admission?.otherTab() ?? null) !== null,
    requeued: requeued && !turn && vm.kind !== 'OFF' ? strings.requeued : null,
    eventPage,
    retryCheck: turn && (admission?.botCheckHeld() ?? false),
  });
  if (!status || navigating) return;

  if (vm.kind === 'OFF') {
    if (!gateWatch.sawQueue) return go(ret); // Review#4: straight back, no login needed
    // switched off while waiting: "Phòng chờ đã tắt — bạn có thể mua ngay." for a moment, then the checkout
    offTimer ??= setTimeout(() => go(ret), GATE_OFF_NOTICE_MS);
    return;
  }
  if (vm.kind === 'SCHEDULED') return; // not open yet: wait here, polling, no login needed yet
  if (!token) return goLogin();
  if (!bootstrapped) {
    void bootstrap();
    return;
  }
  if (turn) {
    admission?.want(); // no-op unless this tab leads and no other tab took the admission
  } else if (vm.kind === 'PREQUEUE' && !ticket && !autoJoinTried && !leftByUser) {
    autoJoinTried = true; // ruling 7: in PREQUEUE, join right after login
    void join(true);
  } else if (vm.kind === 'OPENING' && status.state !== 'OPENING' && ticket?.status === 'PRE'
    && client.isLeader() && Date.now() - lastMeAt > PRE_RECHECK_MS) {
    void me().catch(() => {});
  }
}

const genWatcher = new GenWatcher(async () => {
  // the leader re-reads its entry; other tabs follow through the shared ticket (storage event)
  if (!client.isLeader() || !token || !bootstrapped) return;
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      await me();
      return;
    } catch (e) {
      if (!isTransient(e)) return;
      await sleep(backoffMs(attempt));
    }
  }
}, { maxDelayMs: fastgen ? FASTGEN_DELAY_MS : GEN_DELAY_MS });

const stopPolling = client.pollStatus((s, at) => {
  clock.observe(s.updatedAt, at); // low-confidence fallback; ignored once serverTime samples exist
  status = s;
  pollFailed = false;
  genWatcher.observe(s.gen);
  render();
}, () => {
  pollFailed = true;
  render();
});

// only this queue's ticket key: a tab waiting for another event writes its own
window.addEventListener('storage', (e) => { if (e.key === null || e.key === client.ticketKey()) render(); });
window.addEventListener('pagehide', () => { stopPolling(); genWatcher.stop(); admission?.stop(); });
// back/forward cache: the poll and leader election were stopped on pagehide; start clean
window.addEventListener('pageshow', (e) => { if (e.persisted) location.reload(); });
setInterval(render, 1_000); // countdown, staleness
render();
