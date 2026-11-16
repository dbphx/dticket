// Waiting page entry (spec 06 §7, §9.2; spec 04 "/waiting"; Task 12 rulings 1–9).
import { ServerClock } from './clock.js';
import { pickStrings } from './i18n.js';
import { GenWatcher, QueueClient, TICKET_KEY, WrApiError } from './queue-client.js';
import { ACCESS_KEY, ADMISSION_KEY, memoryStorage, safeReturn, sdel, sget, sset } from './session.js';
import type { RedeemResp, StatusJson } from './types.js';
import { Ui } from './ui.js';
import { view } from './view.js';

const LOGIN_URL: string = import.meta.env.VITE_LOGIN_URL || 'http://localhost:4010/dev/login';
const GEN_DELAY_MS = 20_000;
/** `?fastgen=1` (e2e hook): only ever shortens the gen-change delay, to 0–1 s. */
const FASTGEN_DELAY_MS = 1_000;
const RETRY_MS = 3_000;
const RECOVERING_RETRY_MS = 5_000;
/** A PRE ticket while the queue is already ACTIVE: ask again if no gen change brought us a number. */
const PRE_RECHECK_MS = 25_000;

const params = new URLSearchParams(location.search);
const ret = safeReturn(params.get('return'), location.origin);
const fastgen = params.get('fastgen') === '1';
const strings = pickStrings(navigator.language);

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

/** Ruling 2: the token arrives once in the fragment, then lives in sessionStorage only. */
function takeToken(): string | null {
  const h = location.hash.startsWith('#') ? location.hash.slice(1) : '';
  const fromHash = h ? new URLSearchParams(h).get('token') : null;
  if (fromHash) {
    sset(session, ACCESS_KEY, fromHash);
    history.replaceState(history.state, '', location.pathname + location.search);
    return fromHash;
  }
  return sget(session, ACCESS_KEY);
}

let token = takeToken();
const clock = new ServerClock();
const channel = new BroadcastChannel('dt-wr');
const client = new QueueClient({
  base: '', storage: local, channel,
  accessToken: async () => {
    if (!token) throw new WrApiError(401, 'UNAUTHENTICATED');
    return token;
  },
});

let status: StatusJson | null = null;
let pollFailed = false;
let bootstrapped = false;
let bootstrapping = false;
let autoJoinTried = false;
let leftByUser = false;
let joining = false;
let redeeming = false;
let redeemNotBefore = 0;
let leaving = false;
let navigating = false;
let lastMeAt = 0;
let error: string | null = null;
let notice: string | null = null;

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function go(url: string): void {
  if (navigating) return;
  navigating = true;
  location.assign(url);
}

function goLogin(): void {
  sdel(session, ACCESS_KEY);
  token = null;
  const here = location.origin + location.pathname + location.search;
  go(`${LOGIN_URL}?return=${encodeURIComponent(here)}`);
}

function messageFor(e: unknown): string {
  if (e instanceof WrApiError) return strings.errors[e.code] ?? strings.genericError;
  return strings.genericError;
}

const transient = (e: unknown) =>
  !(e instanceof WrApiError) || e.status >= 500 || e.code === 'WR_RECOVERING' || e.code === 'WR_PAUSED';

async function me(): Promise<void> {
  lastMeAt = Date.now();
  try {
    await client.me();
  } catch (e) {
    if (e instanceof WrApiError && e.status === 401) return goLogin();
    if (e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED') {
      // NO_ENTRY: not in this session's queue (the client dropped the ticket); otherwise the number is spent
      if (e.details.reason !== 'NO_ENTRY') client.setTicket({ ticket: '', seq: null, status: 'EXPIRED' });
    } else {
      throw e;
    }
  } finally {
    render();
  }
}

async function bootstrap(): Promise<void> {
  if (bootstrapping || bootstrapped) return;
  bootstrapping = true;
  try {
    for (;;) {
      try {
        await me();
        break;
      } catch (e) {
        if (!transient(e)) break;
        await sleep(RETRY_MS);
      }
    }
    bootstrapped = true;
  } finally {
    bootstrapping = false;
    render();
  }
}

async function join(auto: boolean): Promise<void> {
  if (joining) return;
  joining = true;
  error = null;
  notice = null;
  render();
  try {
    for (;;) {
      try {
        await client.join(); // TODO(spec 06 §8.1): real Turnstile widget; the mock token is sent meanwhile
        leftByUser = false;
        return;
      } catch (e) {
        if (e instanceof WrApiError && e.status === 401) return goLogin();
        if (!auto || !transient(e)) {
          error = messageFor(e);
          return;
        }
        await sleep(e instanceof WrApiError && e.code === 'WR_RECOVERING' ? RECOVERING_RETRY_MS : RETRY_MS);
      }
    }
  } finally {
    joining = false;
    render();
  }
}

function admit(r: RedeemResp | { admission: string; expiresAt: string | null }): void {
  if (navigating) return;
  document.title = strings.admittedTitle;
  try {
    navigator.vibrate?.(200);
  } catch {
    // vibrate may be blocked (no user gesture); not important
  }
  sset(session, ADMISSION_KEY, JSON.stringify({ admission: r.admission, expiresAt: r.expiresAt }));
  go(ret);
}

/** Ruling 7: seq ≤ serving → redeem; 429 → wait details.retryAfterMs; stale ticket handled in the client. */
async function redeem(): Promise<void> {
  if (redeeming || navigating || Date.now() < redeemNotBefore) return;
  redeeming = true;
  try {
    for (;;) {
      try {
        admit(await client.redeem());
        return;
      } catch (e) {
        if (!(e instanceof WrApiError)) { await sleep(RETRY_MS); continue; }
        if (e.status === 401) return goLogin();
        if (e.status === 429) {
          const ms = typeof e.details.retryAfterMs === 'number' ? e.details.retryAfterMs : 1_000;
          await sleep(ms);
          continue;
        }
        if (e.code === 'WR_NOT_YET') {
          // our status copy ran ahead of the server's view, or a pre-queue ticket: re-sync, retry later
          redeemNotBefore = Date.now() + RETRY_MS;
          void me().catch(() => {});
          return;
        }
        if (transient(e)) { await sleep(RETRY_MS); continue; }
        if (e.code === 'WR_TICKET_INVALID') {
          redeemNotBefore = Date.now() + RETRY_MS;
          void me().catch(() => {});
          return;
        }
        error = e.code === 'WR_TICKET_EXPIRED' || e.code === 'WR_REVOKED' ? null : messageFor(e);
        return;
      }
    }
  } finally {
    redeeming = false;
    render();
  }
}

async function leave(): Promise<void> {
  if (leaving) return;
  leaving = true;
  error = null;
  try {
    await client.leave();
    leftByUser = true;
    notice = strings.left;
  } catch (e) {
    if (e instanceof WrApiError && e.status === 401) return goLogin();
    error = messageFor(e);
  } finally {
    leaving = false;
    render();
  }
}

const ui = new Ui(strings, { onJoin: () => void join(false), onLeave: () => void leave() });

function render(): void {
  const ticket = client.ticket();
  const vm = view(status, ticket, clock, { strings, pollFailed });
  ui.render(vm, { error, notice: vm.kind === 'JOIN' || vm.kind === 'PREQUEUE' ? notice : null, seq: ticket?.seq ?? null, busy: joining || leaving });
  if (!status || navigating) return;

  if (vm.kind === 'OFF') return go(ret); // Review#4: straight back, no login needed
  if (!token) return goLogin();
  if (!bootstrapped) {
    void bootstrap();
    return;
  }
  if (vm.kind === 'ADMITTED') {
    if (ticket?.admission) admit({ admission: ticket.admission, expiresAt: null });
    else void redeem();
  } else if (vm.kind === 'CALLED') {
    void redeem();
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
  for (let i = 0; i < 3; i++) {
    try {
      await me();
      return;
    } catch (e) {
      if (!transient(e)) return;
      await sleep(RETRY_MS);
    }
  }
}, { maxDelayMs: fastgen ? FASTGEN_DELAY_MS : GEN_DELAY_MS });

const stopPolling = client.pollStatus((s, at) => {
  clock.observe(s.updatedAt, at);
  status = s;
  pollFailed = false;
  genWatcher.observe(s.gen);
  render();
}, () => {
  pollFailed = true;
  render();
});

window.addEventListener('storage', (e) => { if (e.key === TICKET_KEY || e.key === null) render(); });
window.addEventListener('pagehide', () => { stopPolling(); genWatcher.stop(); });
// back/forward cache: the poll and leader election were stopped on pagehide; start clean
window.addEventListener('pageshow', (e) => { if (e.persisted) location.reload(); });
setInterval(render, 1_000); // countdown, staleness
render();
