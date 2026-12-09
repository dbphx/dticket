// E2E helpers: admin API (queue-http :3000, X-Dev-Staff), buyer tokens from the api's POST /dev/token, Redis FLUSHALL through
// docker compose, and pausing the controller process.
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { existsSync } from 'node:fs';
import { homedir } from 'node:os';
import { fileURLToPath } from 'node:url';
import { expect, type Page } from '@playwright/test';

export const REPO_ROOT = fileURLToPath(new URL('../../../', import.meta.url));
export const QUEUE_URL = process.env.E2E_QUEUE_URL ?? 'http://localhost:3000';
export const EDGE_URL = process.env.E2E_BASE_URL ?? 'http://localhost:8080';
export const IDENTITY_URL = process.env.E2E_IDENTITY_URL ?? 'http://127.0.0.1:4020';
// the stack's other published origins (a second stack on shifted ports sets them all, see playwright.config.ts)
export const ADMIN_URL = process.env.E2E_ADMIN_URL ?? 'http://localhost:8081';
export const CDN_URL = process.env.E2E_CDN_URL ?? 'http://localhost:8090';
export const S3_URL = process.env.E2E_S3_URL ?? 'http://localhost:9000';
const STAFF_ID = '00000000-0000-4000-8000-0000000000e2';

export interface Session { id: string; state: string; epoch: number }
export interface LiveStats { live: boolean; state: string; serving?: number; issued?: number; gen?: number; [k: string]: unknown }

async function admin<T>(method: string, path: string, body?: unknown): Promise<T> {
  const r = await fetch(`${QUEUE_URL}/admin/v1/waiting-room/sessions${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF_ID, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30_000), // never hang a test on a dead upstream (chaos suite)
  });
  const text = await r.text();
  if (!r.ok) throw new Error(`admin ${method} ${path} → ${r.status} ${text}`);
  return (text ? JSON.parse(text) : undefined) as T;
}

/** Ends every live session (force), so each test starts from OFF. */
export async function endLiveSessions(): Promise<void> {
  const { sessions } = await admin<{ sessions: Session[] }>('GET', '');
  for (const s of sessions.filter((x) => x.state !== 'ENDED')) {
    await admin('POST', `/${s.id}/actions/end`, { force: true, reason: 'e2e cleanup' });
  }
}

export async function createSession(input: Record<string, unknown>): Promise<Session> {
  return admin<Session>('POST', '', input);
}

export async function action(id: string, name: 'open-prequeue' | 'open' | 'pause' | 'resume' | 'drain' | 'end', body: object = {}): Promise<Session> {
  return admin<Session>('POST', `/${id}/actions/${name}`, body);
}

export async function patchSession(id: string, patch: Record<string, unknown>): Promise<Session> {
  return admin<Session>('PATCH', `/${id}`, patch);
}

/** The seeded ON_SALE event "Đêm nhạc Mùa Hạ" (/events/dem-nhac-mua-ha): its buy link waits in its own queue. */
export const SEED_EVENT = '01900000-0000-7000-8000-000000000011';
export const SEED_SLUG = 'dem-nhac-mua-ha';

async function gate<T>(method: string, path: string, body?: unknown): Promise<T> {
  const r = await fetch(`${QUEUE_URL}/admin/v1/waiting-room/events/${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF_ID, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30_000),
  });
  const text = await r.text();
  if (!r.ok) throw new Error(`gate ${method} ${path} → ${r.status} ${text}`);
  return (text ? JSON.parse(text) : undefined) as T;
}

/**
 * Switches the event's waiting room on (staff API; idempotent): every buyer of the event queues. The switch judges
 * the event by the waiting room's projection of catalog's events (waitingroom.event_state, GO-API-91), which trails
 * a catalog write by the relay and consumer lag (~1 s): an event the waiting room has no state of yet answers
 * 503 EVENT_STATE_PENDING (Retry-After: 1), retried here for 10 s; nothing else is retried.
 */
export async function gateOn(eventId: string, settings: { maxActive?: number; rate?: number; burst?: number; admissionTtlS?: number } = {}): Promise<Session> {
  const until = Date.now() + 10_000;
  for (;;) {
    try {
      return await gate<Session>('POST', `${eventId}/on`, settings);
    } catch (e) {
      if (Date.now() > until || !/→ 503 .*EVENT_STATE_PENDING/.test(String(e))) throw e;
      await new Promise((r) => setTimeout(r, 250));
    }
  }
}

/** Switches the event's waiting room off: its buyers go straight to the checkout. */
export async function gateOff(eventId: string): Promise<void> {
  await gate('POST', `${eventId}/off`, {});
}

/**
 * The event's gate switched on and running: the controller has made it ACTIVE (the sale has started, so it opens
 * at once) and the edge serves ACTIVE for the event's page, from the event's own queue.
 */
export async function openGate(eventId: string, settings: Parameters<typeof gateOn>[1] = {}): Promise<Session> {
  const s = await gateOn(eventId, { rate: 200, ...settings });
  await waitForState(s.id, 'ACTIVE');
  await waitForEdgeState('ACTIVE', s.epoch, 30_000, { event: eventId, qid: eventId });
  return s;
}

export async function liveStats(id: string): Promise<LiveStats> {
  return admin<LiveStats>('GET', `/${id}/live`);
}

/** Waits until the controller has applied `state` to Redis (it syncs PG once per 1 s tick). */
export async function waitForState(id: string, state: string, timeoutMs = 30_000): Promise<LiveStats> {
  let last: LiveStats | null = null;
  await expect.poll(async () => {
    last = await liveStats(id);
    return last.live ? last.state : `not live (${last.state})`;
  }, { timeout: timeoutMs, intervals: [200] }).toBe(state);
  return last!;
}

/**
 * Waits until the edge (nginx cache) serves `state` (for epoch `ep`, when given) twice in a row: the main status,
 * or with `event` the status an event page asks (`?event=<id>`), which must then come from queue `qid` (when given).
 */
export async function waitForEdgeState(state: string, ep?: number, timeoutMs = 15_000,
  at: { event?: string; qid?: string } = {}): Promise<void> {
  const want = (ep === undefined ? state : `${state}@${ep}`) + (at.qid ? ` in ${at.qid}` : '');
  const url = at.event ? `${EDGE_URL}/wr/v1/status?event=${encodeURIComponent(at.event)}` : `${EDGE_URL}/wr/v1/status`;
  let streak = 0;
  await expect.poll(async () => {
    const r = await fetch(url);
    const s = r.ok ? (await r.json()) as { state: string; ep: number | null; qid?: string } : null;
    const got = !s ? `HTTP ${r.status}`
      : (ep === undefined ? s.state : `${s.state}@${s.ep}`) + (at.qid ? ` in ${s.qid ?? 'main'}` : '');
    streak = got === want ? streak + 1 : 0;
    return streak >= 2 ? got : `${got} (streak ${streak})`;
  }, { timeout: timeoutMs, intervals: [500] }).toBe(want);
}

export async function token(customerId: string = randomUUID()): Promise<string> {
  const r = await fetch(`${IDENTITY_URL}/dev/token`, {
    method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ customerId }),
  });
  if (!r.ok) throw new Error(`/dev/token → ${r.status}`);
  return ((await r.json()) as { accessToken: string }).accessToken;
}

/** A filler customer joining through the edge, like a browser would (mock Turnstile 'pass'); `q`: an event's queue. */
export async function apiJoin(accessToken: string, q?: string): Promise<{ seq: number | null; status: string }> {
  const r = await fetch(`${EDGE_URL}/wr/v1/join${q ? `?q=${encodeURIComponent(q)}` : ''}`, {
    method: 'POST',
    headers: { authorization: `Bearer ${accessToken}`, 'content-type': 'application/json' },
    body: JSON.stringify({ turnstileToken: 'pass' }),
  });
  if (!r.ok) throw new Error(`join → ${r.status} ${await r.text()}`);
  return (await r.json()) as { seq: number | null; status: string };
}

/**
 * `docker compose` arguments for the stack under test. `E2E_COMPOSE_PROJECT` (e.g. `dticket-full`, the
 * `pnpm full:up` stack) adds `-p <project> --profile full`; unset, it is the `pnpm dev` compose project.
 */
export function composeArgs(...args: string[]): string[] {
  const project = process.env.E2E_COMPOSE_PROJECT;
  // E2E_COMPOSE_FILES (comma list, e.g. docker-compose.yml,docker-compose.scale.yml) keeps overrides on every call:
  // a call without the scale file would reconcile the replicas back to the base file's 1.
  const files = (process.env.E2E_COMPOSE_FILES ?? '').split(',').map((f) => f.trim()).filter(Boolean).flatMap((f) => ['-f', f]);
  return ['compose', ...files, ...(project ? ['-p', project, '--profile', 'full'] : []), ...args];
}

/** The environment for docker commands: DOCKER_HOST as given, else OrbStack's socket when it exists. */
export function dockerEnv(): NodeJS.ProcessEnv {
  if (process.env.DOCKER_HOST) return process.env;
  const orb = `${homedir()}/.orbstack/run/docker.sock`;
  return existsSync(orb) ? { ...process.env, DOCKER_HOST: `unix://${orb}` } : process.env;
}

/** Ruling 11: `docker compose exec -T redis redis-cli FLUSHALL` over TLS with the password (Redis is TLS-only; the
 *  dev CA is mounted at /tls in the container), DOCKER_HOST passed through. */
export function redisFlushAll(): void {
  const pw = process.env.REDIS_PASSWORD ?? 'dticket-redis-dev';
  const tls = ['--tls', '--cacert', '/tls/ca.pem', '-a', pw, '--no-auth-warning'];
  const out = execFileSync('docker', composeArgs('exec', '-T', 'redis', 'redis-cli', ...tls, 'FLUSHALL'), {
    cwd: REPO_ROOT, env: dockerEnv(), encoding: 'utf8', timeout: 30_000,
  });
  if (!out.includes('OK')) throw new Error(`FLUSHALL: ${out}`);
}

/** W16b needs `lsof` and POSIX signals (macOS/Linux) to find and pause the controller process (`pnpm dev`), or a
 *  compose stack (`E2E_COMPOSE_PROJECT`: `docker compose pause queue-controller`). */
export function canPauseController(): boolean {
  if (process.env.E2E_COMPOSE_PROJECT) return true;
  if (process.platform === 'win32') return false;
  try {
    execFileSync('lsof', ['-v'], { stdio: 'ignore', timeout: 5_000 });
    return true;
  } catch (e) {
    // `lsof -v` exits non-zero on some systems but still exists; ENOENT means it is missing
    return (e as { code?: string }).code !== 'ENOENT';
  }
}

function sh(cmd: string, args: string[]): string {
  try {
    return execFileSync(cmd, args, { encoding: 'utf8', timeout: 10_000 });
  } catch (e) {
    return (e as { stdout?: string }).stdout ?? '';
  }
}

/**
 * The queue controller's processes (`pnpm dev`): the `backend/bin/queue` process that is not the
 * queue-http listener on :3000. (macOS hides other processes' environment, so WR_ROLE
 * cannot be read from `ps`.)
 */
export function controllerPids(): number[] {
  const port = new URL(QUEUE_URL).port || '3000';
  const httpPid = Number(sh('lsof', ['-nP', `-iTCP:${port}`, '-sTCP:LISTEN', '-t']).trim().split('\n')[0]);
  if (!httpPid) throw new Error(`queue-http is not listening on :${port}`);
  const rows = sh('ps', ['-axww', '-o', 'pid=,ppid=,command=']).split('\n')
    .map((l) => l.trim().match(/^(\d+)\s+(\d+)\s+(.*)$/)).filter((m): m is RegExpMatchArray => !!m)
    .map((m) => ({ pid: Number(m[1]), cmd: m[3]! }));
  // the executable itself (not the shell / concurrently command lines that mention it)
  const goPids = rows
    .filter((r) => r.pid !== httpPid && /(^|\/)backend\/bin\/queue$/.test(r.cmd.split(/\s+/)[0]!))
    .map((r) => r.pid);
  if (goPids.length === 0) throw new Error('queue controller process not found (is `pnpm dev` running?)');
  return goPids;
}

/**
 * Holds the controller still (SIGSTOP) while `fn` runs, then lets it go (SIGCONT, always). Used by W16b to
 * keep the post-FLUSHALL outage open long enough to observe: a real recovery with 200k entries takes up
 * to 60 s (§9.1), the dev one well under a second.
 */
export async function withControllerStopped<T>(fn: () => Promise<T>): Promise<T> {
  if (process.env.E2E_COMPOSE_PROJECT) { // the stack's controller containers, frozen (cgroup freezer) like SIGSTOP
    const dc = (cmd: string) => execFileSync('docker', composeArgs(cmd, 'queue-controller'), { cwd: REPO_ROOT, env: dockerEnv(), stdio: 'ignore', timeout: 60_000 });
    dc('pause');
    try {
      return await fn();
    } finally {
      dc('unpause');
    }
  }
  const pids = controllerPids();
  for (const p of pids) process.kill(p, 'SIGSTOP');
  try {
    return await fn();
  } finally {
    for (const p of pids) {
      try { process.kill(p, 'SIGCONT'); } catch { /* gone */ }
    }
  }
}

/**
 * The waiting page sends a signed-out tab to the web login (`/login?next=/waiting?...`). Tests that need a
 * known customer id skip the OTP form: they mint a token for `customerId` (POST /dev/token) and follow
 * `next` with the `#token=` hand-off the waiting page still accepts (it moves it to sessionStorage).
 * The OTP form itself is covered by apps/web/e2e/buy-flow.spec.ts.
 */
export async function loginVia(page: Page, customerId: string): Promise<void> {
  await page.waitForURL((u) => u.pathname === '/login' && u.searchParams.has('next'), { timeout: 15_000 });
  await expect(page.getByRole('heading', { name: 'Đăng nhập' })).toBeVisible();
  const next = new URL(page.url()).searchParams.get('next')!;
  expect(next.startsWith('/waiting')).toBe(true);
  await page.goto(`${next}#token=${encodeURIComponent(await token(customerId))}`);
  await page.waitForURL((u) => u.origin === new URL(EDGE_URL).origin && u.pathname === '/waiting', { timeout: 15_000 });
  // the token is taken from the fragment once and removed from the URL
  await expect.poll(() => new URL(page.url()).hash).toBe('');
}

/** Last OTP issued to `destination` (api GET /dev/otp/last, IDENTITY_DEV=1). */
export async function lastOtp(destination: string): Promise<{ challengeId: string; code: string }> {
  const r = await fetch(`${IDENTITY_URL}/dev/otp/last?destination=${encodeURIComponent(destination)}`);
  if (!r.ok) throw new Error(`/dev/otp/last → ${r.status} ${await r.text()}`);
  return (await r.json()) as { challengeId: string; code: string };
}

/** Payload of a JWT (no verification: test assertions only). */
export function jwtPayload(jwt: string): Record<string, unknown> {
  return JSON.parse(Buffer.from(jwt.split('.')[1]!, 'base64url').toString('utf8')) as Record<string, unknown>;
}

/**
 * On the web checkout (/checkout/{slug}, GO-API-31): waits for the choice step, takes one ticket of the GA type
 * `code` and presses "Đặt vé". The order POST is made by this click (the page no longer orders by itself).
 */
export async function bookOne(page: Page, code = 'GA', timeoutMs = 30_000): Promise<void> {
  await expect(page.locator('body')).toHaveAttribute('data-step', 'PICK', { timeout: timeoutMs });
  await page.locator(`li[data-code="${code}"] .more`).click();
  await page.locator('#place').click();
}

/** Signs this tab in as `customerId` without the OTP form: a /dev/token access token in sessionStorage. */
export async function signIn(page: Page, customerId: string): Promise<string> {
  const t = await token(customerId);
  await page.goto('/events');
  await page.evaluate((v) => sessionStorage.setItem('dt_access', v), t);
  return t;
}
