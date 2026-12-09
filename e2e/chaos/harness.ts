// Chaos harness for the waiting room (e2e/chaos/README.md): fault injection through docker compose and
// redis-cli, a swarm of HTTP bots, one real browser buyer, and the invariant checker run after every case.
// Runs against `pnpm full:up:scale` (compose project dticket-full, profile full; E2E_COMPOSE_PROJECT names another). The admin API, tokens, login
// hand-off and edge-state helpers come from apps/waiting-page/e2e/helpers.ts.
import { spawn } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { mkdirSync, writeFileSync } from 'node:fs';
import { expect, test, type BrowserContext, type Page } from '@playwright/test';
import {
  EDGE_URL, IDENTITY_URL, QUEUE_URL, REPO_ROOT, SEED_EVENT, action, bookOne, composeArgs, dockerEnv, endLiveSessions, jwtPayload, liveStats,
  loginVia, openGate, patchSession, token, waitForEdgeState, type LiveStats,
} from '../../apps/waiting-page/e2e/helpers.js';

export const MIN = 60_000;
export const BOTS = Number(process.env.CHAOS_BOTS ?? 300);
export const EVENT_SLUG = 'dem-nhac-mua-ha';
/**
 * The queue every case runs in: the seed event's own waiting room (queue id = its event id). Since GO-API-73 an
 * event is gated only by its own room, so the browser buyer of `EVENT_SLUG` queues only when that gate is on; a
 * `main` session gates no event. Bots, the buyer and the invariants all use this queue.
 */
export const QID = SEED_EVENT;
/** `?q=<QID>`: the queue of every /wr/v1 call the bots make. */
const Q = `?q=${QID}`;
/** The waiting page's localStorage key of the case queue's ticket. */
const TICKET_KEY = `dt_wr_ticket:${QID}`;
export const CHECKOUT_PATH = `/checkout/${EVENT_SLUG}`;
export const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));
const jitter = (ms: number, frac = 0.3) => Math.round(ms * (1 - frac + 2 * frac * Math.random()));

// ---------------------------------------------------------------- shell / docker / redis / psql

export interface RunResult { code: number; stdout: string; stderr: string }

/** Runs a command without blocking the event loop (the bots keep running while docker works). */
export function run(cmd: string, args: string[], opts: { input?: string; timeoutMs?: number; allowFail?: boolean } = {}): Promise<RunResult> {
  return new Promise((resolve, reject) => {
    const child = spawn(cmd, args, { cwd: REPO_ROOT, env: dockerEnv(), stdio: ['pipe', 'pipe', 'pipe'] });
    let stdout = '';
    let stderr = '';
    child.stdout.on('data', (d: Buffer) => { stdout += d.toString('utf8'); });
    child.stderr.on('data', (d: Buffer) => { stderr += d.toString('utf8'); });
    const timer = setTimeout(() => child.kill('SIGKILL'), opts.timeoutMs ?? 120_000);
    child.on('error', (e) => { clearTimeout(timer); reject(e); });
    child.on('close', (code) => {
      clearTimeout(timer);
      const r = { code: code ?? -1, stdout, stderr };
      if (r.code !== 0 && !opts.allowFail) reject(new Error(`${cmd} ${args.join(' ')} → exit ${r.code}: ${stderr.trim() || stdout.trim()}`));
      else resolve(r);
    });
    child.stdin.end(opts.input ?? '');
  });
}

export const compose = (args: string[], opts?: Parameters<typeof run>[2]) => run('docker', composeArgs(...args), opts);
export const docker = (args: string[], opts?: Parameters<typeof run>[2]) => run('docker', args, opts);

export interface ContainerInfo { id: string; name: string; hostname: string; status: string; health: string | null }

/** The containers of a compose service (running or not), sorted by name (…-1, …-2). */
export async function containers(service: string): Promise<ContainerInfo[]> {
  const ids = (await compose(['ps', '-a', '-q', service])).stdout.split('\n').map((s) => s.trim()).filter(Boolean);
  if (ids.length === 0) return [];
  const all = JSON.parse((await docker(['inspect', ...ids])).stdout) as {
    Id: string; Name: string; Config: { Hostname: string }; State: { Status: string; Health?: { Status: string } };
  }[];
  return all.map((x) => ({ id: x.Id, name: x.Name.replace(/^\//, ''), hostname: x.Config.Hostname, status: x.State.Status, health: x.State.Health?.Status ?? null }))
    .sort((a, b) => a.name.localeCompare(b.name));
}

export async function killContainer(c: ContainerInfo, signal = 'KILL'): Promise<void> {
  await docker(['kill', '-s', signal, c.id]);
}

export async function startContainer(c: ContainerInfo): Promise<void> {
  await docker(['start', c.id]);
}

/** Waits until the container runs and, when it has a healthcheck, is healthy. */
export async function waitHealthy(c: ContainerInfo, timeoutMs = 90_000): Promise<void> {
  await expect.poll(async () => {
    const out = (await docker(['inspect', '-f', '{{json .State}}', c.id], { allowFail: true })).stdout.trim();
    let st: { Status?: string; Health?: { Status: string } } = {};
    try { st = JSON.parse(out) as typeof st; } catch { /* not there */ }
    return st.Status === 'running' && (!st.Health || st.Health.Status === 'healthy') ? 'ok' : `${st.Status}/${st.Health?.Status ?? '-'}`;
  }, { timeout: timeoutMs, intervals: [500, 1_000] }).toBe('ok');
}

export async function redisCli(args: string[], opts: { input?: string; timeoutMs?: number; allowFail?: boolean } = {}): Promise<string> {
  // Redis is TLS-only with a password (the dev CA is mounted at /tls in the redis container)
  const pw = process.env.REDIS_PASSWORD ?? 'dticket-redis-dev';
  const tls = ['--tls', '--cacert', '/tls/ca.pem', '-a', pw, '--no-auth-warning'];
  return (await compose(['exec', '-T', 'redis', 'redis-cli', ...tls, ...args], { timeoutMs: 30_000, ...opts })).stdout;
}

/** A service's own database (database per service, GO-API-147): one statement reaches one of them. */
export type ServiceDb = 'identity' | 'catalog' | 'commerce' | 'waitingroom' | 'ticketing' | 'notification';

/** The compose Postgres instance that holds each database (spec 2026-12-09-db-per-service §1). */
export const PG_SERVICE: Record<ServiceDb, 'pg-commerce' | 'pg-wrcat' | 'pg-core'> = {
  commerce: 'pg-commerce', catalog: 'pg-wrcat', waitingroom: 'pg-wrcat', identity: 'pg-core', ticketing: 'pg-core', notification: 'pg-core',
};

/**
 * psql -At on one service's database (the owner role, search_path that schema): rows of '|'-separated columns.
 * Data of two services is read with two calls and joined in TypeScript, never in one statement.
 */
export async function psql(sql: string, db: ServiceDb = 'commerce'): Promise<string[][]> {
  const out = (await compose(['exec', '-T', '-e', `PGOPTIONS=-c search_path=${db}`, PG_SERVICE[db], 'psql', '-U', 'dticket', '-d', db,
    '-At', '-F', '|', '-v', 'ON_ERROR_STOP=1', '-c', sql], { timeoutMs: 60_000 })).stdout;
  return out.split('\n').filter((l) => l.length > 0).map((l) => l.split('|'));
}

/** The controller container leading the case's queue (`wr:<QID>:leader` = `${hostname}-${pid}-${hex}`). */
export async function leaderContainer(): Promise<{ value: string; container: ContainerInfo | null }> {
  const value = (await redisCli(['GET', `wr:${QID}:leader`])).trim();
  const host = value.split('-')[0] ?? '';
  const container = (await containers('queue-controller')).find((c) => host && c.hostname === host) ?? null;
  return { value, container };
}

const STACK_SERVICES = ['pg-commerce', 'pg-wrcat', 'pg-core', 'pgbouncer', 'redis', 'kafka', 'queue-http', 'queue-controller', 'identity', 'catalog', 'commerce', 'ticketing', 'notification', 'web'];

/**
 * Teardown of every case, also after a failure: unpause whatever is paused, reset Redis maxmemory, bring every
 * service back (`up -d --no-build --no-deps --wait`: starts stopped and killed containers, keeps the rest), then
 * wait until the edge and the api answer, and end the case's session.
 */
export async function restoreStack(): Promise<void> {
  const errors: string[] = [];
  const note = (where: string, e: unknown) => errors.push(`${where}: ${(e as Error).message}`);
  try {
    for (const svc of STACK_SERVICES) {
      for (const c of await containers(svc)) if (c.status === 'paused') await docker(['unpause', c.id]).catch((e) => note('unpause', e));
    }
  } catch (e) { note('list', e); }
  await compose(['up', '-d', '--no-build', '--no-deps', '--wait', ...STACK_SERVICES], { timeoutMs: 240_000 }).catch((e) => note('up', e));
  await redisCli(['CONFIG', 'SET', 'maxmemory', '0'], { allowFail: true }).catch((e) => note('maxmemory', e));
  // CH-09b feeds the brake through POST /internal/dev/health; drop that sample so no later case inherits it
  await redisCli(['DEL', 'wr:main:health', `wr:${QID}:health`], { allowFail: true }).catch((e) => note('health', e));
  const until = Date.now() + 120_000;
  for (;;) {
    const ok = await Promise.all([
      fetch(`${EDGE_URL}/wr/v1/status`, { signal: AbortSignal.timeout(5_000) }).then((r) => r.status === 200).catch(() => false),
      fetch(`${IDENTITY_URL}/healthz`, { signal: AbortSignal.timeout(5_000) }).then((r) => r.ok).catch(() => false),
      fetch(`${EDGE_URL}/v1/events?status=on_sale`, { signal: AbortSignal.timeout(5_000) }).then((r) => r.ok).catch(() => false),
    ]);
    if (ok.every(Boolean)) break;
    if (Date.now() > until) { errors.push(`stack not answering after restore: status/api/edge-api = ${ok.join('/')}`); break; }
    await sleep(1_000);
  }
  await endLiveSessions().catch((e) => note('endLiveSessions', e));
  if (errors.length) console.warn(`[chaos] restoreStack: ${errors.join('; ')}`);
}

// ---------------------------------------------------------------- HTTP log (invariant 3)

export interface HttpEntry { t: number; who: string; route: string; status: number; code?: string }

/** Every non-2xx answer seen by the bots and the browser (status 0 = no HTTP answer), plus totals per route. */
export class HttpLog {
  readonly bad: HttpEntry[] = [];
  readonly totals = new Map<string, number>();

  record(who: string, route: string, status: number, code?: string): void {
    const k = `${who} ${route} ${status}`;
    this.totals.set(k, (this.totals.get(k) ?? 0) + 1);
    if (status < 200 || status >= 300) this.bad.push({ t: Date.now(), who, route, status, code });
  }

  /** HTTP 500 answers (never allowed). */
  http500(): HttpEntry[] { return this.bad.filter((e) => e.status === 500); }
  /** 5xx other than 500 and 503 (502/504: the nginx edge has no upstream). */
  gateway(): HttpEntry[] { return this.bad.filter((e) => e.status > 500 && e.status !== 503); }

  summary(): Record<string, number> {
    return Object.fromEntries([...this.totals.entries()].sort());
  }
}

// ---------------------------------------------------------------- HTTP bots

interface StatusJson { ep: number | null; gen: number | null; state: string; serving: number; issued: number; hardPause: boolean; updatedAt: string }

export interface Bot {
  cid: string;
  token: string;
  ticket: string | null;
  seq: number | null;
  /** The seq of the first successful join: the place the invariants protect. */
  firstSeq: number | null;
  status: string;
  /** Never redeems by itself (the test drives it). */
  manual: boolean;
  admission: string | null;
  /** Every later seq this bot was given (a lost place shows up here). */
  seqChanges: number[];
  lost: boolean;
  notBefore: number;
  resyncAt: number | null;
  busy: boolean;
}

interface CallResult { status: number; body: any }

function errCode(body: any): string | undefined {
  return body && typeof body === 'object' && body.error ? String(body.error.code) : undefined;
}

export async function call(log: HttpLog, who: string, route: string, method: string, url: string,
  opts: { bearer?: string; body?: unknown; headers?: Record<string, string>; timeoutMs?: number } = {}): Promise<CallResult> {
  const headers: Record<string, string> = { ...(opts.headers ?? {}) };
  if (opts.bearer) headers.authorization = `Bearer ${opts.bearer}`;
  if (opts.body !== undefined) headers['content-type'] = 'application/json';
  try {
    const r = await fetch(url, {
      method, headers, body: opts.body === undefined ? undefined : JSON.stringify(opts.body), signal: AbortSignal.timeout(opts.timeoutMs ?? 20_000),
    });
    const text = await r.text();
    let body: any = null;
    try { body = text ? JSON.parse(text) : null; } catch { body = text; }
    log.record(who, route, r.status, r.ok ? undefined : errCode(body));
    return { status: r.status, body };
  } catch (e) {
    log.record(who, route, 0, (e as Error).name);
    return { status: 0, body: null };
  }
}

function ticketSeq(ticket: string): number | null {
  try {
    const p = JSON.parse(Buffer.from(ticket.split('.')[0]!, 'base64url').toString('utf8')) as { seq?: unknown };
    return typeof p.seq === 'number' ? p.seq : null;
  } catch {
    return null;
  }
}

async function pool<T>(items: T[], concurrency: number, fn: (x: T) => Promise<void>): Promise<void> {
  let i = 0;
  await Promise.all(Array.from({ length: Math.min(concurrency, items.length) }, async () => {
    while (i < items.length) await fn(items[i++]!);
  }));
}

/**
 * N buyers over plain HTTP through the edge, like the waiting page (tools/loadtest/wr/common.js
 * waitAndRedeem): join, one shared /status poll per second, GET /me after a gen change (random delay), redeem
 * once called (429 → retryAfterMs, STALE → the server's ticket, 503 → back-off).
 */
export class Swarm {
  readonly bots: Bot[] = [];
  status: StatusJson | null = null;
  private gen: number | null = null;
  private running = false;
  private loopDone: Promise<void> | null = null;
  private inflight = 0;
  private held = false;

  constructor(readonly log: HttpLog, readonly opts: { genDelayMs?: number; maxInflight?: number } = {}) {}

  async mint(n: number, manual = false): Promise<Bot[]> {
    const out: Bot[] = [];
    await pool(Array.from({ length: n }, (_, i) => i), 8, async () => {
      for (let attempt = 0; ; attempt++) {
        // a fresh id per attempt: /dev/token derives a synthetic phone from the id (identity DevPhone, 10^8 values), so
        // after ~10^4 dev customers a new id can collide on customer_phone_key and that id answers 500 every time
        const cid = randomUUID();
        try {
          out.push({ cid, token: await token(cid), ticket: null, seq: null, firstSeq: null, status: 'NEW', manual, admission: null,
            seqChanges: [], lost: false, notBefore: 0, resyncAt: null, busy: false });
          return;
        } catch (e) {
          if (attempt >= 5) throw e;
          await sleep(1_000 * (attempt + 1));
        }
      }
    });
    this.bots.push(...out);
    return out;
  }

  /** Joins every bot (retrying 503 / no answer like the page does) until `deadlineMs`. */
  async joinAll(bots: Bot[], opts: { concurrency?: number; deadlineMs?: number; onJoined?: (b: Bot) => void } = {}): Promise<void> {
    const deadline = Date.now() + (opts.deadlineMs ?? 3 * MIN);
    await pool(bots, opts.concurrency ?? 16, async (b) => {
      await this.join(b, deadline);
      if (b.seq !== null) opts.onJoined?.(b);
    });
  }

  async join(b: Bot, deadline = Date.now() + 3 * MIN, existingTicket = true): Promise<boolean> {
    for (let attempt = 0; Date.now() < deadline; attempt++) {
      const body: Record<string, string> = { turnstileToken: 'pass' };
      if (existingTicket && b.ticket) body.existingTicket = b.ticket;
      const r = await call(this.log, 'bot', 'join', 'POST', `${EDGE_URL}/wr/v1/join${Q}`, { bearer: b.token, body });
      if (r.status === 200) {
        this.take(b, r.body);
        return true;
      }
      if (r.status === 429) { await sleep(jitter(12_000)); continue; }
      if (r.status === 0 || r.status >= 500) { await sleep(jitter(Math.min(10_000, 1_500 * 2 ** attempt))); continue; }
      b.status = `JOIN_${r.status}_${errCode(r.body) ?? ''}`;
      return false;
    }
    return false;
  }

  private take(b: Bot, body: { ticket?: string; seq?: number | null; status?: string; admission?: string | null }): void {
    if (typeof body.ticket === 'string' && body.ticket) b.ticket = body.ticket;
    const seq = typeof body.seq === 'number' ? body.seq : null;
    if (seq !== null) {
      if (b.firstSeq === null) b.firstSeq = seq;
      else if (seq !== b.seq && seq !== b.firstSeq) b.seqChanges.push(seq);
      b.seq = seq;
    }
    if (body.status) b.status = body.status;
    if (body.admission) { b.admission = body.admission; b.status = 'ADMITTED'; }
  }

  /**
   * Stops (true) or resumes (false) the bots' own redeems; stopping waits for the calls in flight. With the bots
   * quiet, valve 1's bucket refills, so a redeem the test sends next is not refused 429 WR_BUSY RATE.
   */
  async holdRedeems(on: boolean): Promise<void> {
    this.held = on;
    while (on && this.inflight > 0) await sleep(50);
  }

  start(): void {
    if (this.running) return;
    this.running = true;
    this.loopDone = this.loop();
  }

  async stop(): Promise<void> {
    this.running = false;
    await this.loopDone;
  }

  private async loop(): Promise<void> {
    while (this.running) {
      const t0 = Date.now();
      const r = await call(this.log, 'bot', 'status', 'GET', `${EDGE_URL}/wr/v1/status${Q}`, { timeoutMs: 10_000 });
      if (r.status === 200 && r.body && typeof r.body.state === 'string') {
        const s = r.body as StatusJson;
        if (s.gen !== null && this.gen !== null && s.gen !== this.gen && s.state !== 'RECOVERING') {
          // §7.1: a gen change → GET /me after a random delay
          const now = Date.now();
          for (const b of this.bots) if (b.status !== 'ADMITTED' && b.ticket) b.resyncAt = now + Math.random() * (this.opts.genDelayMs ?? 5_000);
        }
        if (s.gen !== null && s.state !== 'RECOVERING') this.gen = s.gen;
        this.status = s;
      }
      this.tick();
      await sleep(Math.max(0, 1_000 - (Date.now() - t0)));
    }
    while (this.inflight > 0) await sleep(100);
  }

  private tick(): void {
    const s = this.status;
    const now = Date.now();
    const max = this.opts.maxInflight ?? 12;
    for (const b of this.bots) {
      if (this.inflight >= max) return;
      if (b.busy || b.status === 'ADMITTED' || b.ticket === null || now < b.notBefore) continue;
      if (b.resyncAt !== null && now >= b.resyncAt) {
        this.spawn(b, () => this.me(b));
        continue;
      }
      if (b.manual || this.held || !s || b.seq === null) continue;
      if (b.status !== 'WAITING') continue;
      if (s.serving >= b.seq && (s.state === 'ACTIVE' || s.state === 'PAUSED' || s.state === 'DRAINING')) this.spawn(b, async () => { await this.redeem(b); });
    }
  }

  private spawn(b: Bot, fn: () => Promise<void>): void {
    b.busy = true;
    this.inflight++;
    void fn().catch(() => {}).finally(() => { b.busy = false; this.inflight--; });
  }

  async me(b: Bot): Promise<void> {
    b.resyncAt = null;
    const r = await call(this.log, 'bot', 'me', 'GET', `${EDGE_URL}/wr/v1/me${Q}`, { bearer: b.token, headers: b.ticket ? { 'x-queue-ticket': b.ticket } : {} });
    if (r.status === 200) return this.take(b, r.body);
    // 404 WR_TICKET_EXPIRED {reason: NO_ENTRY}: neither Redis nor PG knows this customer (the page checks code + reason)
    if (errCode(r.body) === 'WR_TICKET_EXPIRED' && r.body?.error?.details?.reason === 'NO_ENTRY') {
      // the place is gone: the page drops its ticket and the buyer joins again (at the back)
      b.lost = true;
      b.ticket = null;
      await this.join(b, Date.now() + MIN, false);
      return;
    }
    if (r.status === 0 || r.status >= 500) b.resyncAt = Date.now() + jitter(3_000);
  }

  async redeem(b: Bot): Promise<CallResult> {
    const r = await call(this.log, 'bot', 'redeem', 'POST', `${EDGE_URL}/wr/v1/redeem${Q}`, { bearer: b.token, body: { ticket: b.ticket, turnstileToken: 'pass' } });
    const code = errCode(r.body);
    if (r.status === 200) {
      b.admission = r.body.admission;
      b.status = 'ADMITTED';
    } else if (r.status === 429) {
      const ms = r.body?.error?.details?.retryAfterMs;
      b.notBefore = Date.now() + (typeof ms === 'number' ? ms : 1_000);
    } else if (code === 'WR_TICKET_STALE' && typeof r.body?.error?.details?.ticket === 'string') {
      b.ticket = r.body.error.details.ticket;
      const seq = ticketSeq(b.ticket!);
      if (seq !== null && seq !== b.firstSeq) b.seqChanges.push(seq);
      if (seq !== null) b.seq = seq;
    } else if (code === 'WR_NOT_YET') {
      b.notBefore = Date.now() + 3_000;
      b.resyncAt = Date.now();
    } else if (code === 'WR_TICKET_EXPIRED') {
      b.status = 'EXPIRED';
    } else if (r.status === 0 || r.status >= 500) {
      b.notBefore = Date.now() + jitter(2_500);
    } else {
      b.status = `REDEEM_${r.status}_${code ?? ''}`;
    }
    return r;
  }

  admitted(bots: Bot[] = this.bots): number { return bots.filter((b) => b.status === 'ADMITTED').length; }
}

// ---------------------------------------------------------------- the browser buyer

/** One real buyer: event page → "Mua vé" → /dev/token login hand-off → join → waits → checkout. */
export class Buyer {
  readonly cid = randomUUID();
  seq: number | null = null;
  readonly orders: { status: number; admission: string }[] = [];
  readonly views: string[] = [];

  constructor(readonly page: Page, readonly log: HttpLog) {
    watchContext(page.context(), log, this.orders);
  }

  /** Clicks "Mua vé", logs in, joins; returns the seq. */
  async enter(): Promise<number> {
    const page = this.page;
    await page.goto(`/events/${EVENT_SLUG}`);
    const buy = page.getByRole('link', { name: 'Mua vé' });
    await expect(buy).toBeVisible({ timeout: 30_000 });
    await buy.click();
    // the event's gate is on: "Mua vé" leads to the waiting page of the event's own queue, never straight to checkout
    await page.waitForURL((u) => u.pathname === '/waiting' || u.pathname === '/login', { timeout: 30_000 });
    await loginVia(page, this.cid);
    await this.joinHere(page);
    expect(new URL(page.url()).pathname, 'the buyer queues (the waiting page), not straight to checkout').toBe('/waiting');
    // the waiting page keeps an event queue's ticket under dt_wr_ticket:<qid> (apps/waiting-page queue-client.ts)
    const held = await page.evaluate((k) => localStorage.getItem(k) !== null, TICKET_KEY);
    expect(held, `the buyer holds a ticket of the event's own queue (${TICKET_KEY})`).toBe(true);
    this.seq = await this.seqOf(page);
    return this.seq;
  }

  /** On /waiting: click "Vào hàng chờ" when offered, then wait for a number. */
  async joinHere(page: Page): Promise<void> {
    const body = page.locator('body');
    await expect(body).toHaveAttribute('data-view', /^(JOIN|WAITING|OPENING|PAUSED|CALLED)$/, { timeout: 60_000 });
    if ((await body.getAttribute('data-view')) === 'JOIN') await page.locator('#join').click();
    await expect(body).toHaveAttribute('data-seq', /^\d+$/, { timeout: 60_000 });
  }

  async seqOf(page: Page = this.page): Promise<number> {
    return Number(await page.locator('body').getAttribute('data-seq'));
  }

  /** The number shown and the one in localStorage (shared ticket). */
  async shownSeq(page: Page = this.page): Promise<{ shown: number | null; stored: number | null }> {
    return page.evaluate((key) => {
      const shown = document.body.dataset.seq;
      let stored: number | null = null;
      try { stored = (JSON.parse(localStorage.getItem(key) ?? 'null') as { seq: number | null } | null)?.seq ?? null; } catch { /* none */ }
      return { shown: shown === undefined ? null : Number(shown), stored };
    }, TICKET_KEY);
  }

  async view(page: Page = this.page): Promise<string | null> {
    return page.locator('body').getAttribute('data-view').catch(() => null);
  }

  /** Invariant 5: auto-redirected to /checkout/, one GA ticket booked ("Đặt vé"), the order POST answered 201. */
  async expectCheckout(timeoutMs = 8 * MIN, page: Page = this.page): Promise<string> {
    // pathname, not a glob: the waiting page's own URL carries ?return=/checkout/…
    await page.waitForURL((u) => u.pathname === CHECKOUT_PATH, { timeout: timeoutMs });
    await bookOne(page, 'GA', 60_000);
    await expect(page.locator('body')).toHaveAttribute('data-result', '201', { timeout: 60_000 });
    await expect(page.locator('#order-id')).toHaveText(/^[0-9a-f-]{36}$/);
    const ok = this.orders.filter((o) => o.status === 201);
    expect(ok, `orders: ${JSON.stringify(this.orders.map((o) => o.status))}`).toHaveLength(1);
    return ok[0]!.admission;
  }
}

/** Records every response of the browser context into the log, and the order POSTs. */
export function watchContext(context: BrowserContext, log: HttpLog, orders?: { status: number; admission: string }[]): void {
  const flagged = context as unknown as { __chaosWatched?: boolean };
  if (flagged.__chaosWatched) return;
  flagged.__chaosWatched = true;
  context.on('response', (r) => {
    const u = new URL(r.url());
    if (!u.pathname.startsWith('/wr/') && !u.pathname.startsWith('/v1/')) return;
    log.record('browser', `${r.request().method()} ${u.pathname}`, r.status());
    if (orders && r.request().method() === 'POST' && u.pathname === '/v1/me/orders') {
      orders.push({ status: r.status(), admission: r.request().headers()['x-admission-token'] ?? '' });
    }
  });
  context.on('requestfailed', (r) => {
    const u = new URL(r.url());
    if (u.pathname.startsWith('/wr/') || u.pathname.startsWith('/v1/')) log.record('browser', `${r.method()} ${u.pathname}`, 0, r.failure()?.errorText);
  });
}

// ---------------------------------------------------------------- one case

export interface CaseOpts {
  bots?: number;
  /** Van 1 rate while the fault runs: the buyer must still be waiting (default: about 100 s for the bots ahead). */
  rate?: number;
  /** Rate after the fault (speeds the rest of the queue up). */
  fastRate?: number;
  /** 502/504 are allowed in this case (the edge itself has no upstream: e.g. every queue-http down). */
  allowGateway?: boolean | ((e: HttpEntry) => boolean);
}

export interface InvariantResult { id: string; ok: boolean; detail: string }

/** The registry teardown uses to stop the bots of a (possibly failed) case and save its summary. */
const running = new Set<Chaos>();

export async function stopCases(): Promise<void> {
  for (const c of [...running]) {
    await c.swarm.stop().catch(() => {});
    c.save();
  }
}

/**
 * One chaos case: a fresh ACTIVE session at a low rate, N bots joined ahead of the browser buyer, the bots
 * redeeming as they are called. The test injects its fault, then calls finish(): the queue is sped up, the
 * buyer must reach checkout, probes must be admitted, then the invariants are checked.
 */
export class Chaos {
  readonly log = new HttpLog();
  readonly swarm: Swarm;
  buyer!: Buyer;
  sessionId = '';
  epoch = 0;
  readonly results: InvariantResult[] = [];
  readonly marks: { t: number; what: string }[] = [];
  private readonly t0 = Date.now();

  private constructor(readonly name: string, public opts: CaseOpts) {
    this.swarm = new Swarm(this.log);
    running.add(this);
  }

  mark(what: string): void {
    this.marks.push({ t: Date.now(), what });
    console.log(`[${this.name}] +${((Date.now() - this.t0) / 1000).toFixed(1)}s ${what}`);
  }

  static async open(name: string, opts: CaseOpts = {}): Promise<Chaos> {
    const c = new Chaos(name, opts);
    await endLiveSessions();
    // the seed event's own gate (on sale, so the controller makes it ACTIVE at once); retries 503 EVENT_STATE_PENDING
    const s = await openGate(QID, { rate: c.rate, maxActive: 10_000 });
    c.sessionId = s.id;
    c.epoch = s.epoch;
    c.mark(`gate of ${EVENT_SLUG}: session ${s.id} epoch ${s.epoch} ACTIVE rate ${c.rate} (queue ${QID})`);
    return c;
  }

  get rate(): number {
    return this.opts.rate ?? Math.max(1, Math.floor((this.opts.bots ?? BOTS) / 150));
  }

  /** Mints and joins the bots (they start redeeming at once), then the browser buyer joins behind them. */
  async fill(page: Page, opts: { manual?: number } = {}): Promise<Bot[]> {
    const manual = opts.manual ? await this.swarm.mint(opts.manual, true) : [];
    if (manual.length) await this.swarm.joinAll(manual);
    const n = this.opts.bots ?? BOTS;
    const bots = await this.swarm.mint(n);
    this.mark(`minted ${n} bots`);
    this.swarm.start();
    await this.swarm.joinAll(bots);
    this.mark(`bots joined: ${bots.filter((b) => b.firstSeq !== null).length}/${n}`);
    this.buyer = new Buyer(page, this.log);
    const seq = await this.buyer.enter();
    this.mark(`buyer ${this.buyer.cid} joined with seq ${seq}`);
    return manual;
  }

  async live(): Promise<LiveStats> {
    return liveStats(this.sessionId);
  }

  /** Waits until Redis runs the session again (not RECOVERING, live). */
  async waitRecovered(timeoutMs = 3 * MIN): Promise<LiveStats> {
    let last: LiveStats | null = null;
    await expect.poll(async () => {
      try { last = await this.live(); } catch (e) { return `admin: ${(e as Error).message.slice(0, 80)}`; }
      return last.live && last.state !== 'RECOVERING' ? 'recovered' : `${last.live ? 'live' : 'not live'} ${last.state}`;
    }, { timeout: timeoutMs, intervals: [1_000] }).toBe('recovered');
    return last!;
  }

  /** Waits until serving moves past `from` (or its current value). */
  async waitServingAdvance(timeoutMs = 60_000, from?: number): Promise<{ from: number; to: number }> {
    const base = from ?? (await this.live()).serving ?? 0;
    let to = base;
    await expect.poll(async () => {
      try { to = (await this.live()).serving ?? to; } catch { /* outage */ }
      return to > base;
    }, { timeout: timeoutMs, intervals: [1_000], message: `serving stuck at ${base}` }).toBe(true);
    return { from: base, to };
  }

  /** Invariant 4 helper: the buyer still shows (and stores) the seq it joined with. */
  async expectBuyerSeq(page: Page = this.buyer.page): Promise<void> {
    const s = await this.buyer.shownSeq(page);
    expect.soft(s.stored, 'inv4: stored ticket seq').toBe(this.buyer.seq);
    if (s.shown !== null) expect.soft(s.shown, 'inv4: shown seq').toBe(this.buyer.seq);
  }

  /**
   * After the fault: speed the queue up, the buyer reaches checkout (inv 5) with its original seq (inv 4),
   * probes joined now are admitted (inv 6), then inv 1–3.
   */
  async finish(opts: { buyerPage?: Page; skipBuyer?: boolean; checkout?: () => Promise<string> } = {}): Promise<void> {
    await this.waitRecovered();
    const live = await this.live();
    if (live.hardPause) {
      // operator step (runbook): an automatic hard pause (PG down > 30 s) is never cleared by itself
      this.mark('hardPause is on: admin resume');
      // the operator resumes once the cause is gone: resume answers 409 CAUSE_PERSISTS while the ticket writers' lag
      // is still over its limit (catching up after the outage), and a 5xx while the queue's pool reconnects (the
      // waiting room's own instance is back before PgBouncer retries its login: server_login_retry); retried like
      // the operator would, for up to 2 min
      await expect.poll(async () => {
        try { await action(this.sessionId, 'resume'); return 'resumed'; } catch (e) {
          const m = String(e);
          if (!m.includes('CAUSE_PERSISTS') && !/ → 5\d\d /.test(m)) throw e;
          return m.slice(0, 160);
        }
      }, { timeout: 2 * MIN, intervals: [3_000] }).toBe('resumed');
    }
    await patchSession(this.sessionId, { rate: this.opts.fastRate ?? 40, confirm: true });
    this.mark(`rate → ${this.opts.fastRate ?? 40}`);

    if (!opts.skipBuyer) {
      const page = opts.buyerPage ?? this.buyer.page;
      let admission = '';
      await test.step('inv5: buyer auto-redirected to checkout, order 201', async () => {
        admission = opts.checkout ? await opts.checkout() : await this.buyer.expectCheckout(8 * MIN, page);
      }).then(() => this.result('inv5', true, 'checkout 201'), (e: Error) => { this.result('inv5', false, e.message.split('\n')[0]!); throw e; });
      const claimSeq = jwtPayload(admission).seq;
      this.result('inv4', claimSeq === this.buyer.seq, `joined with ${this.buyer.seq}, admitted with ${String(claimSeq)}`);
      expect.soft(claimSeq, 'inv4: the buyer is admitted with the seq it joined with').toBe(this.buyer.seq);
      this.mark(`buyer at checkout (admission seq ${String(claimSeq)})`);
    }

    // inv 6: the queue makes progress afterwards
    const probes = await this.swarm.mint(5);
    await this.swarm.joinAll(probes, { deadlineMs: 2 * MIN });
    const progressed = await expect.poll(() => this.swarm.admitted(probes), { timeout: 4 * MIN, intervals: [2_000] }).toBe(5)
      .then(() => true, () => false);
    const pl = await this.live().catch(() => null);
    this.result('inv6', progressed, `probes admitted ${this.swarm.admitted(probes)}/5, serving ${pl?.serving} issued ${pl?.issued}`);
    expect.soft(progressed, 'inv6: probes joined after the fault are called and admitted').toBe(true);
    // give the stragglers a moment, then stop the bots before the checks
    await expect.poll(() => this.swarm.bots.filter((b) => !b.manual && b.firstSeq !== null && b.status !== 'ADMITTED').length,
      { timeout: 2 * MIN, intervals: [2_000] }).toBe(0).catch(() => {});
    await this.swarm.stop();
    await this.checkInvariants();
  }

  result(id: string, ok: boolean, detail: string): void {
    this.results.push({ id, ok, detail });
    console.log(`[${this.name}] ${ok ? 'OK  ' : 'FAIL'} ${id}: ${detail}`);
  }

  /** inv 1–3 (PG ↔ client seqs, Redis ↔ PG, no duplicates, no HTTP 500). */
  async checkInvariants(): Promise<void> {
    const sid = this.sessionId;
    const people = [
      ...this.swarm.bots.filter((b) => b.firstSeq !== null).map((b) => ({ cid: b.cid, seq: b.firstSeq!, lost: b.lost, changes: b.seqChanges })),
      ...(this.buyer?.seq ? [{ cid: this.buyer.cid, seq: this.buyer.seq, lost: false, changes: [] as number[] }] : []),
    ];

    // inv 1a: every customer that got a seq has its PG row with that seq (the writer flushes every 1 s)
    let pgRows = new Map<string, { seq: number | null; status: string }>();
    let missing: string[] = [];
    const deadline = Date.now() + 45_000;
    for (;;) {
      pgRows = new Map((await psql(`SELECT customer_id, coalesce(seq::text, ''), status FROM waitingroom.waiting_room_ticket WHERE session_id = '${sid}'`, 'waitingroom'))
        .map(([cid, seq, status]) => [cid!, { seq: seq ? Number(seq) : null, status: status! }]));
      missing = people.filter((p) => pgRows.get(p.cid)?.seq !== p.seq).map((p) => `${p.cid.slice(0, 8)} seq ${p.seq} → pg ${pgRows.get(p.cid)?.seq ?? 'none'}${p.changes.length ? ` (got ${p.changes.join(',')} later)` : ''}`);
      if (missing.length === 0 || Date.now() > deadline) break;
      await sleep(3_000);
    }
    const lost = people.filter((p) => p.lost).length;
    this.result('inv1-pg', missing.length === 0, `${people.length} customers with a seq; ${missing.length} without their PG row/seq; ${lost} saw NO_ENTRY${missing.length ? `: ${missing.slice(0, 8).join('; ')}` : ''}`);
    expect.soft(missing, 'inv1: every seq handed out is in waiting_room_ticket with that seq').toEqual([]);

    // inv 1b: after recovery Redis agrees with PG
    const present = people.filter((p) => pgRows.has(p.cid));
    const out = await redisCli(['--no-raw'], { input: present.map((p) => `HGET wr:${QID}:e:${p.cid} seq`).join('\n') + '\n', timeoutMs: 60_000 });
    const vals = out.split('\n').filter((l) => l.length > 0).map((l) => l.replace(/^"|"$/g, ''));
    const disagree = present.map((p, i) => ({ p, v: vals[i] })).filter(({ p, v }) => String(pgRows.get(p.cid)!.seq) !== v)
      .map(({ p, v }) => `${p.cid.slice(0, 8)} pg ${pgRows.get(p.cid)!.seq} redis ${v ?? '?'}`);
    this.result('inv1-redis', disagree.length === 0, `${present.length} checked; ${disagree.length} disagree${disagree.length ? `: ${disagree.slice(0, 8).join('; ')}` : ''}`);
    expect.soft(disagree, 'inv1: Redis e:{cid}.seq equals PG after recovery').toEqual([]);

    // inv 2: no duplicate seq; no two live admissions of a customer at once. An admission is live from redeemed_at
    // until it expires or is revoked (GO-API-106: a paid order revokes it, and the buyer may queue again for a
    // second admission, so several admissions per customer are fine as long as their live spans do not overlap).
    const dupSeq = await psql(`SELECT seq, count(*) FROM waitingroom.waiting_room_ticket WHERE session_id = '${sid}' AND seq IS NOT NULL GROUP BY seq HAVING count(*) > 1 LIMIT 20`, 'waitingroom');
    const dupAdm = await psql(`SELECT a.customer_id, a.jti, b.jti FROM waitingroom.waiting_room_admission a
      JOIN waitingroom.waiting_room_admission b ON b.session_id = a.session_id AND b.customer_id = a.customer_id
       AND (b.redeemed_at, b.jti) > (a.redeemed_at, a.jti)
       AND b.redeemed_at < LEAST(a.expires_at, a.revoked_at)
      WHERE a.session_id = '${sid}' LIMIT 20`, 'waitingroom');
    this.result('inv2', dupSeq.length === 0 && dupAdm.length === 0, `dup seqs ${JSON.stringify(dupSeq)}; dup admissions ${JSON.stringify(dupAdm)}`);
    expect.soft(dupSeq, 'inv2: no seq handed out twice').toEqual([]);
    expect.soft(dupAdm, 'inv2: no two live admissions of a customer at once').toEqual([]);

    // inv 3: no HTTP 500; 502/504 only where the case allows them
    const e500 = this.log.http500();
    const allow = this.opts.allowGateway;
    const gw = this.log.gateway().filter((e) => !(allow === true || (typeof allow === 'function' && allow(e))));
    const fmt = (es: HttpEntry[]) => es.slice(0, 10).map((e) => `${e.who} ${e.route} ${e.status}${e.code ? ` ${e.code}` : ''} @${((e.t - this.t0) / 1000).toFixed(1)}s`).join('; ');
    this.result('inv3', e500.length === 0 && gw.length === 0, `500: ${e500.length}${e500.length ? ` (${fmt(e500)})` : ''}; unallowed 502/504: ${gw.length}${gw.length ? ` (${fmt(gw)})` : ''}; 503: ${this.log.bad.filter((e) => e.status === 503).length}; 429: ${this.log.bad.filter((e) => e.status === 429).length}; no answer: ${this.log.bad.filter((e) => e.status === 0).length}`);
    expect.soft(e500.map((e) => `${e.who} ${e.route} ${e.code ?? ''}`), 'inv3: no HTTP 500').toEqual([]);
    expect.soft(gw.map((e) => `${e.who} ${e.route} ${e.status}`), 'inv3: no 502/504 (edge without upstream) in this case').toEqual([]);
  }

  /** Writes the case summary (test-results/chaos/<name>.json) for the report. */
  save(): void {
    const dir = `${REPO_ROOT}test-results/chaos`;
    mkdirSync(dir, { recursive: true });
    writeFileSync(`${dir}/${this.name}.json`, JSON.stringify({
      name: this.name, sessionId: this.sessionId, buyer: this.buyer ? { cid: this.buyer.cid, seq: this.buyer.seq, orders: this.buyer.orders.map((o) => o.status) } : null,
      results: this.results, marks: this.marks.map((m) => ({ s: (m.t - this.t0) / 1000, what: m.what })),
      bots: { total: this.swarm.bots.length, admitted: this.swarm.admitted(), lost: this.swarm.bots.filter((b) => b.lost).length,
        statuses: this.swarm.bots.reduce<Record<string, number>>((m, b) => { m[b.status] = (m[b.status] ?? 0) + 1; return m; }, {}) },
      http: this.log.summary(),
      bad: this.log.bad.filter((e) => e.status !== 429).slice(0, 200).map((e) => ({ ...e, t: (e.t - this.t0) / 1000 })),
    }, null, 2));
    running.delete(this);
  }
}

export { QUEUE_URL, EDGE_URL, IDENTITY_URL };
