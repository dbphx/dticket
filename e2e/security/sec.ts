// Security / abuse suite helpers (e2e/security/README.md). Runs against `pnpm full:up` (compose project
// dticket-full). Reuses the chaos harness (docker / redis-cli / psql / restoreStack) and the waiting-page e2e
// helpers (admin API, /dev/token, /dev/otp/last). Every HTTP answer is recorded so a case can assert that
// nothing it sent produced a 500.
import { createHmac, generateKeyPairSync, randomInt, randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join as joinPath } from 'node:path';
import { expect } from '@playwright/test';
import { SignJWT, base64url, importJWK, type JWK } from 'jose';
import {
  EDGE_URL, IDENTITY_URL, QUEUE_URL, REPO_ROOT, action, createSession, endLiveSessions as endAllSessions, waitForState, type Session,
} from '../../apps/waiting-page/e2e/helpers.js';
import { docker, compose, redisCli, psql, sleep } from '../chaos/harness.js';

export { EDGE_URL, IDENTITY_URL, QUEUE_URL, sleep, psql, redisCli, docker, compose };
export const MIN = 60_000;
export const PROJECT = process.env.E2E_COMPOSE_PROJECT ?? 'dticket-full';
/** A stack image: `dticket-<svc>:local`, or `<E2E_IMAGE_PREFIX>-<svc>:local` (a stack built under other tags). */
export const image = (svc: string) => `${process.env.E2E_IMAGE_PREFIX ?? 'dticket'}-${svc}:local`;
export const STAFF = '00000000-0000-4000-8000-0000000000e2';
export const ADMIN_BASE = `${QUEUE_URL}/admin/v1/waiting-room/sessions`;
/** The edge's own origin: a legitimate same-origin browser request carries it. */
export const SITE_ORIGIN = new URL(EDGE_URL).origin;

// ---------------------------------------------------------------- HTTP with a 500 log

export interface Res { status: number; body: any; text: string; headers: Headers; ms: number }
export interface Seen { t: number; method: string; url: string; status: number; code?: string }

/** Every answer of the current case (reset by the spec's beforeEach). */
export const seen: Seen[] = [];

export interface ReqOpts {
  bearer?: string;
  /** JSON body (sets content-type: application/json unless headers say otherwise). */
  json?: unknown;
  /** Raw body (no content-type added). */
  raw?: string;
  headers?: Record<string, string>;
  timeoutMs?: number;
}

export async function req(method: string, url: string, o: ReqOpts = {}): Promise<Res> {
  const headers: Record<string, string> = {};
  if (o.bearer !== undefined) headers.authorization = `Bearer ${o.bearer}`;
  if (o.json !== undefined) headers['content-type'] = 'application/json';
  Object.assign(headers, o.headers ?? {});
  const t0 = Date.now();
  const r = await fetch(url, {
    method, headers, redirect: 'manual',
    body: o.json !== undefined ? JSON.stringify(o.json) : o.raw,
    signal: AbortSignal.timeout(o.timeoutMs ?? 20_000),
  });
  const text = await r.text();
  let body: any = null;
  try { body = text ? JSON.parse(text) : null; } catch { body = text; }
  const code = body && typeof body === 'object' && body.error ? String(body.error.code) : undefined;
  seen.push({ t: Date.now(), method, url: url.length > 200 ? `${url.slice(0, 200)}…` : url, status: r.status, code });
  return { status: r.status, body, text, headers: r.headers, ms: Date.now() - t0 };
}

export const errCode = (r: Res): string | undefined => (r.body && typeof r.body === 'object' && r.body.error ? r.body.error.code : undefined);

/** `expect(r).toBeRefused(status, code)` without a custom matcher: one readable message on failure. */
export function expectErr(r: Res, status: number, code: string, what = ''): void {
  expect({ what, status: r.status, code: errCode(r) }, `${what}: ${r.text.slice(0, 300)}`).toEqual({ what, status, code });
}

export function http500s(since: number): Seen[] {
  return seen.filter((s) => s.t >= since && s.status >= 500 && s.status !== 503);
}

// ---------------------------------------------------------------- identity

export interface DevTokenOpts { customerId?: string; phoneVerified?: boolean; blocked?: boolean; accountCreatedAt?: number }

export async function devToken(o: DevTokenOpts = {}): Promise<{ token: string; cid: string }> {
  const r = await req('POST', `${IDENTITY_URL}/dev/token`, { json: { customerId: o.customerId ?? randomUUID(), ...o } });
  if (r.status !== 200) throw new Error(`/dev/token → ${r.status} ${r.text}`);
  return { token: r.body.accessToken as string, cid: r.body.customerId as string };
}

/** A fresh Vietnamese mobile number (+84 9x xxx xxxx). */
export function freshPhone(): string {
  return `+849${String(randomInt(0, 1e8)).padStart(8, '0')}`;
}

export function freshEmail(): string {
  return `sec-${randomUUID().slice(0, 12)}@example.com`;
}

const authHeaders = (h: Record<string, string> = {}) => ({ origin: SITE_ORIGIN, 'sec-fetch-site': 'same-origin', ...h });

export function otpRequest(destination: string, channel = destination.includes('@') ? 'email' : 'sms', headers?: Record<string, string>): Promise<Res> {
  return req('POST', `${EDGE_URL}/v1/auth/otp/request`, { json: { channel, destination, purpose: 'login' }, headers: authHeaders(headers) });
}

export function otpVerify(challengeId: string, code: string, headers?: Record<string, string>): Promise<Res> {
  return req('POST', `${EDGE_URL}/v1/auth/otp/verify`, { json: { challengeId, code }, headers: authHeaders(headers) });
}

export function refresh(rt: string | null): Promise<Res> {
  return req('POST', `${EDGE_URL}/v1/auth/refresh`, { json: {}, headers: authHeaders(rt ? { cookie: `dt_rt=${rt}` } : {}) });
}

export function logout(rt: string, all = false): Promise<Res> {
  return req('POST', `${EDGE_URL}/v1/auth/logout`, { json: { all }, headers: authHeaders({ cookie: `dt_rt=${rt}` }) });
}

/** The dt_rt value a response sets ('' = cleared, null = no Set-Cookie for it). */
export function setRefreshCookie(r: Res): string | null {
  for (const c of r.headers.getSetCookie()) {
    const m = c.match(/^dt_rt=([^;]*)/);
    if (m) return m[1]!;
  }
  return null;
}

/** Last code issued to `destination` (GET /dev/otp/last). */
export async function lastCode(destination: string): Promise<{ challengeId: string; code: string }> {
  const r = await req('GET', `${IDENTITY_URL}/dev/otp/last?destination=${encodeURIComponent(destination)}`);
  if (r.status !== 200) throw new Error(`/dev/otp/last → ${r.status} ${r.text}`);
  return r.body;
}

export const wrongCode = (code: string, k = 1) => String((Number(code) + k) % 1_000_000).padStart(6, '0');

export interface Login { accessToken: string; rt: string; customerId: string; destination: string }

/** A real OTP login (request → code from /dev/otp/last → verify). Clears the destination's 60 s window first. */
export async function otpLogin(destination: string): Promise<Login> {
  await clearDestinationLimits(destination, ['d60s']);
  const rq = await otpRequest(destination);
  if (rq.status !== 200) throw new Error(`otp/request ${destination} → ${rq.status} ${rq.text}`);
  const { challengeId, code } = await lastCode(destination);
  expect(challengeId).toBe(rq.body.challengeId);
  const v = await otpVerify(challengeId, code);
  if (v.status !== 200) throw new Error(`otp/verify → ${v.status} ${v.text}`);
  return { accessToken: v.body.accessToken, rt: setRefreshCookie(v)!, customerId: v.body.customer.id, destination };
}

// ---------------------------------------------------------------- keys (dev keys volume)

let keysCache: Record<string, string> | null = null;

/**
 * The keys of the stack under test. Test-side only. The compose stack (`E2E_COMPOSE_PROJECT` set): `/keys/.env.local`
 * in its keys volume, written by the `keys` one-shot. `pnpm dev` (unset): the repo root's `.env.local`, which the host
 * processes load (`-envfile`, written by `pnpm keys:dev`). Reading the `dticket-full` volume there gave another
 * stack's OTP_PEPPER, so clearDestinationLimits deleted keys that did not exist and a phone reused within 60 s got
 * 429 RATE_LIMITED (web account.spec "sign in by phone").
 */
export async function devKeys(): Promise<Record<string, string>> {
  if (keysCache) return keysCache;
  const out = process.env.E2E_COMPOSE_PROJECT
    ? (await docker(['run', '--rm', '-v', `${PROJECT}_keys:/keys:ro`, '--entrypoint', 'cat', 'redis:7-alpine', '/keys/.env.local'])).stdout
    : readFileSync(joinPath(REPO_ROOT, '.env.local'), 'utf8');
  const m: Record<string, string> = {};
  for (const line of out.split('\n')) {
    const x = line.match(/^([A-Z0-9_]+)=(.*)$/);
    if (!x) continue;
    let v = x[2]!.trim();
    if ((v.startsWith("'") && v.endsWith("'")) || (v.startsWith('"') && v.endsWith('"'))) v = v.slice(1, -1);
    m[x[1]!] = v;
  }
  keysCache = m;
  return m;
}

export function destHash(pepper: string, channel: string, dest: string): string {
  return createHmac('sha256', pepper).update(channel).update(Buffer.from([0])).update(dest).digest('hex');
}

/** Drops a destination's OTP windows (d60s, d1h, d1d), fail count and lock (keys are HMACs of the pepper). */
export async function clearDestinationLimits(destination: string, kinds = ['d60s', 'd1h', 'd1d', 'fails', 'lock']): Promise<void> {
  const { OTP_PEPPER } = await devKeys();
  const channel = destination.includes('@') ? 'email' : 'sms';
  const h = destHash(OTP_PEPPER!, channel, destination);
  const keys = kinds.map((k) => (k === 'fails' || k === 'lock' ? `identity:otp:${k}:${h}` : `identity:otp:rl:${k}:${h}`));
  await redisCli(['DEL', ...keys]);
}

export async function redisDelPattern(pattern: string): Promise<number> {
  const keys = (await redisCli(['--scan', '--pattern', pattern])).split('\n').map((s) => s.trim()).filter(Boolean);
  for (let i = 0; i < keys.length; i += 200) await redisCli(['DEL', ...keys.slice(i, i + 200)]);
  return keys.length;
}

/** The per-IP OTP window (20 / h): every request from the host shares the edge's view of one IP. */
export const clearOtpIpLimit = () => redisDelPattern('identity:otp:rl:ip1h:*');

// ---------------------------------------------------------------- JWT forging

export function b64json(v: unknown): string {
  return base64url.encode(JSON.stringify(v));
}

export function jwtParts(jwt: string): { header: any; payload: any; sig: string } {
  const [h, p, s] = jwt.split('.');
  return { header: JSON.parse(Buffer.from(h!, 'base64url').toString()), payload: JSON.parse(Buffer.from(p!, 'base64url').toString()), sig: s! };
}

/** Same header and signature, another payload: a tampered token. */
export function tamper(jwt: string, patch: Record<string, unknown>): string {
  const [h, p, s] = jwt.split('.');
  const payload = { ...JSON.parse(Buffer.from(p!, 'base64url').toString()), ...patch };
  return `${h}.${b64json(payload)}.${s}`;
}

/** Flips one character of the signature (keeps it valid base64url). */
export function flipSig(token: string): string {
  const i = token.lastIndexOf('.');
  const sig = token.slice(i + 1);
  const pos = Math.floor(sig.length / 2);
  const c = sig[pos] === 'A' ? 'B' : 'A';
  return `${token.slice(0, i + 1)}${sig.slice(0, pos)}${c}${sig.slice(pos + 1)}`;
}

export function unsigned(header: Record<string, unknown>, payload: Record<string, unknown>, sig = ''): string {
  return `${b64json(header)}.${b64json(payload)}.${sig}`;
}

export function hs256(payload: Record<string, unknown>, secret: Buffer | string, kid?: string): string {
  const head = b64json({ alg: 'HS256', typ: 'JWT', ...(kid ? { kid } : {}) });
  const body = b64json(payload);
  const sig = createHmac('sha256', secret).update(`${head}.${body}`).digest('base64url');
  return `${head}.${body}.${sig}`;
}

type KeyChoice = 'real' | 'random';

async function edKey(which: KeyChoice, realJwk: () => Promise<JWK>) {
  if (which === 'real') return importJWK(await realJwk(), 'EdDSA');
  const { privateKey } = generateKeyPairSync('ed25519');
  return privateKey;
}

async function realAdmissionJwk(): Promise<{ kid: string; jwk: JWK }> {
  const k = await devKeys();
  const list = JSON.parse(k.WR_ADMISSION_KEYS!) as { kid: string; privateJwk: JWK }[];
  const e = list.find((x) => x.kid === k.WR_ADMISSION_ACTIVE_KID) ?? list[0]!;
  return { kid: e.kid, jwk: e.privateJwk };
}

/** An admission JWT signed by the queue's real key (key = 'real') or a fresh Ed25519 key. */
export async function signAdmission(payload: Record<string, unknown>, o: { key?: KeyChoice; kid?: string } = {}): Promise<string> {
  const real = await realAdmissionJwk();
  const key = await edKey(o.key ?? 'real', async () => real.jwk);
  return new SignJWT(payload).setProtectedHeader({ alg: 'EdDSA', typ: 'JWT', kid: o.kid ?? real.kid }).sign(key);
}

/** A buyer access token signed by the api's real identity key, or a fresh one. */
export async function signAccess(payload: Record<string, unknown>, o: { key?: KeyChoice; kid?: string } = {}): Promise<string> {
  const k = await devKeys();
  const key = await edKey(o.key ?? 'real', async () => JSON.parse(k.IDENTITY_PRIVATE_JWK!) as JWK);
  return new SignJWT(payload).setProtectedHeader({ alg: 'EdDSA', typ: 'JWT', kid: o.kid ?? k.IDENTITY_KID! }).sign(key);
}

/** A queue ticket HMAC-signed with the stack's real ticket key (a key holder's forgery). */
export async function signTicket(payload: Record<string, unknown>): Promise<string> {
  const k = await devKeys();
  const keys = JSON.parse(k.WR_TICKET_KEYS!) as Record<string, string>;
  const kid = (payload.kid as string) ?? k.WR_TICKET_ACTIVE_KID!;
  const body = b64json({ v: 1, kid, ...payload });
  return `${body}.${createHmac('sha256', Buffer.from(keys[kid]!, 'base64')).update(body).digest('base64url')}`;
}

export function ticketPayload(ticket: string): any {
  return JSON.parse(Buffer.from(ticket.split('.')[0]!, 'base64url').toString());
}

// ---------------------------------------------------------------- admin + sessions

export function admin(method: string, path: string, body?: unknown, headers: Record<string, string> = { 'x-dev-staff': STAFF }, base = ADMIN_BASE): Promise<Res> {
  return req(method, `${base}${path}`, { json: body, headers });
}

/**
 * The queue the current case's session runs in: the order target's event (its own waiting room, queue id = event
 * id), since an event is gated by its own queue only (GO-API-73); `main` (no `?q=`) when no session was opened.
 * join / redeem / me / entryField follow it.
 */
let gateQ: string | null = null;
export const wrQ = (): string => gateQ ?? 'main';
/** `?q=<event id>` while a case's session runs in the event's queue, else ''. */
export const qParam = (): string => (gateQ ? `?q=${gateQ}` : '');

/** Ends every live session; the next case starts on main again until it opens one. */
export async function endLiveSessions(): Promise<void> {
  gateQ = null;
  await endAllSessions();
}

/**
 * A fresh ACTIVE session (every live one ended first) in the order target's event queue. `rate` defaults to 200/s so a joined buyer is called
 * within a tick. Waits until the api's AdmissionGuard enforces it (its cfg cache is 1 s): until then an order
 * without admission would pass as if the room were OFF.
 */
export async function openSession(extra: Record<string, unknown> = {}, o: { paused?: boolean } = {}): Promise<Session> {
  await endLiveSessions();
  const { eventId } = await orderTarget();
  gateQ = eventId;
  const now = Date.now();
  const s = await createSession({ eventId, prequeueAt: now + 5 * MIN, opensAt: now + 10 * MIN, rate: 200, ...extra });
  await action(s.id, 'open-prequeue');
  await waitForState(s.id, 'PREQUEUE');
  await action(s.id, 'open');
  await waitForState(s.id, 'ACTIVE');
  if (o.paused) {
    await action(s.id, 'pause');
    await waitForState(s.id, 'PAUSED');
  }
  const probe = await devToken();
  await expect.poll(async () => errCode(await order(probe.token)), { timeout: 15_000, intervals: [250] }).toBe('ADMISSION_REQUIRED');
  return s;
}

export async function flags(sessionId: string, rule?: string): Promise<any[]> {
  const r = await admin('GET', `/${sessionId}/flags${rule ? `?rule=${rule}` : ''}`);
  expect(r.status).toBe(200);
  return r.body.flags as any[];
}

// ---------------------------------------------------------------- queue buyers

export interface Buyer { cid: string; token: string; ticket: string; seq: number | null; admission: string | null }

export function join(token: string, body: unknown = { turnstileToken: 'pass' }, headers: Record<string, string> = {}, base = EDGE_URL): Promise<Res> {
  return req('POST', `${base}/wr/v1/join${qParam()}`, { bearer: token, json: body, headers });
}

export function redeem(token: string, ticket: unknown, extra: Record<string, unknown> = {}, headers: Record<string, string> = {}): Promise<Res> {
  return req('POST', `${EDGE_URL}/wr/v1/redeem${qParam()}`, { bearer: token, json: { ticket, ...extra }, headers });
}

export function me(token: string, headers: Record<string, string> = {}): Promise<Res> {
  return req('GET', `${EDGE_URL}/wr/v1/me${qParam()}`, { bearer: token, headers });
}

/** The first on-sale GA ticket type of a scheduled show (the dev seed: Đêm nhạc Mùa Hạ, "Vé thường"), cached. */
let saleTarget: Promise<{ showId: string; ticketTypeId: string; eventId: string }> | undefined;
export function orderTarget(): Promise<{ showId: string; ticketTypeId: string; eventId: string }> {
  // two databases (GO-API-147): the scheduled shows of on-sale events, in order, from catalog; then commerce's
  // on-sale GA ticket types of those shows; the first show (in catalog's order) with one wins
  saleTarget ??= (async () => {
    const shows = await psql(`SELECT s.id, e.id FROM catalog.show s JOIN catalog.event e ON e.id = s.event_id
      WHERE e.status IN ('ON_SALE','SOLD_OUT') AND s.status = 'SCHEDULED' ORDER BY e.slug, s.starts_at`, 'catalog');
    const tts = shows.length === 0 ? [] : await psql(`SELECT tt.show_id, tt.id FROM commerce.ticket_type tt
      WHERE tt.show_id IN (${shows.map(([id]) => `'${id}'`).join(',')}) AND tt.mode = 'GA' AND tt.status = 'ACTIVE'
        AND now() >= tt.sale_starts_at AND now() < tt.sale_ends_at AND tt.capacity > 0 ORDER BY tt.seq_no`, 'commerce');
    for (const [showId, eventId] of shows) {
      const tt = tts.find(([s]) => s === showId);
      if (tt) return { showId: showId!, ticketTypeId: tt[1]!, eventId: eventId! };
    }
    throw new Error('no on-sale GA ticket type: is the dev seed loaded (cmd/migrate -seed)?');
  })();
  return saleTarget;
}

/**
 * POST /v1/me/orders through the edge (the AdmissionGuard): one ticket of orderTarget(), a fresh
 * Idempotency-Key per call (one intended order). A created order (201) is cancelled right away unless
 * `keep`: a customer holds at most one order per show (ACTIVE_ORDER_EXISTS), and these suites test the
 * guard, which has already counted the hold by then.
 */
export async function order(token: string, admission?: string | null, headers: Record<string, string> = {},
  o: { keep?: boolean } = {}): Promise<Res> {
  const { showId, ticketTypeId } = await orderTarget();
  const r = await req('POST', `${EDGE_URL}/v1/me/orders`, {
    bearer: token, json: { showId, items: [{ ticketTypeId, qty: 1 }] },
    headers: { 'idempotency-key': randomUUID(), ...(admission ? { 'x-admission-token': admission } : {}), ...headers },
  });
  if (r.status === 201 && !o.keep) {
    const c = await req('POST', `${EDGE_URL}/v1/me/orders/${r.body.orderId}/cancel`, {
      bearer: token, headers: { 'idempotency-key': randomUUID() },
    });
    if (c.status !== 200) throw new Error(`cancel ${r.body.orderId} → ${c.status} ${c.text}`);
  }
  return r;
}

/** A buyer joined through the edge (mock Turnstile 'pass'). */
export async function joined(o: DevTokenOpts & { headers?: Record<string, string> } = {}): Promise<Buyer> {
  const { token, cid } = await devToken(o);
  const r = await join(token, { turnstileToken: 'pass' }, o.headers ?? {});
  if (r.status !== 200) throw new Error(`join → ${r.status} ${r.text}`);
  return { cid, token, ticket: r.body.ticket, seq: r.body.seq, admission: r.body.admission };
}

/** Redeems until admitted (WR_NOT_YET / WR_BUSY / WR_TICKET_STALE handled like the waiting page). */
export async function admit(b: Buyer, o: { timeoutMs?: number; extra?: Record<string, unknown>; pollMs?: number; headers?: Record<string, string> } = {}): Promise<Buyer & { admission: string }> {
  const until = Date.now() + (o.timeoutMs ?? 30_000);
  for (;;) {
    const r = await redeem(b.token, b.ticket, o.extra ?? {}, o.headers ?? {});
    if (r.status === 200) {
      b.admission = r.body.admission;
      return b as Buyer & { admission: string };
    }
    const code = errCode(r);
    if (code === 'WR_TICKET_STALE') b.ticket = r.body.error.details.ticket;
    else if (code !== 'WR_NOT_YET' && code !== 'WR_BUSY') throw new Error(`redeem → ${r.status} ${r.text}`);
    if (Date.now() > until) throw new Error(`not admitted in time: last ${r.status} ${r.text}`);
    await sleep(code === 'WR_BUSY' ? Math.min(2_000, Number(r.body.error.details?.retryAfterMs ?? 500)) : o.pollMs ?? 200);
  }
}

export async function admitted(o: DevTokenOpts = {}): Promise<Buyer & { admission: string }> {
  return admit(await joined(o));
}

export async function entryField(cid: string, field: string): Promise<string> {
  return (await redisCli(['HGET', `wr:${wrQ()}:e:${cid}`, field])).trim();
}

// ---------------------------------------------------------------- containers

/** Runs `sh -c script` in a throwaway container on the compose network (busybox wget for HTTP). */
export async function inNetwork(script: string, timeoutMs = 120_000): Promise<string> {
  const r = await docker(['run', '--rm', '--network', `${PROJECT}_default`, '--entrypoint', 'sh', 'redis:7-alpine', '-c', script], { timeoutMs, allowFail: true });
  return r.stdout + r.stderr;
}

export const REAL_QH = 'dticket-sec-realmode';
export const REAL_QH_URL = 'http://127.0.0.1:3901';
/** Cloudflare's documented Turnstile test secret that always fails verification. */
export const TURNSTILE_ALWAYS_FAIL_SECRET = '2x0000000000000000000000000000000AA';

/**
 * A third queue-http (not behind the edge: no service alias) with STAFF_AUTH_MODE=real and TURNSTILE_MODE=real,
 * on 127.0.0.1:3901, sharing the stack's Redis and Postgres. The compose stack itself only runs mock adapters.
 */
export async function startRealModeQueue(): Promise<void> {
  await docker(['rm', '-f', REAL_QH], { allowFail: true });
  await compose(['run', '-d', '--rm', '--no-deps', '--name', REAL_QH, '-p', '127.0.0.1:3901:3000',
    '-e', 'STAFF_AUTH_MODE=real', '-e', 'TURNSTILE_MODE=real', '-e', `TURNSTILE_SECRET=${TURNSTILE_ALWAYS_FAIL_SECRET}`, 'queue-http'],
  { timeoutMs: 120_000 });
  await expect.poll(async () => {
    try { return (await fetch(`${REAL_QH_URL}/wr/v1/.well-known/jwks.json`, { signal: AbortSignal.timeout(2_000) })).status; } catch { return 0; }
  }, { timeout: 60_000, intervals: [500] }).toBe(200);
}

export async function stopRealModeQueue(): Promise<void> {
  await docker(['rm', '-f', REAL_QH], { allowFail: true });
}

/** `docker run --rm --network none` of a stack image with `env` (no -envfile): exit code and output. */
export async function runImage(image: string, env: Record<string, string>, timeoutMs = 60_000): Promise<{ code: number; out: string }> {
  const name = `dticket-sec-boot-${randomUUID().slice(0, 8)}`;
  const args = ['run', '--rm', '--name', name, '--network', 'none'];
  for (const [k, v] of Object.entries(env)) args.push('-e', `${k}=${v}`);
  args.push(image);
  try {
    const r = await docker(args, { timeoutMs, allowFail: true });
    return { code: r.code, out: r.stdout + r.stderr };
  } finally {
    await docker(['rm', '-f', name], { allowFail: true }); // a process that did not exit in time
  }
}

export { waitForState, action, createSession };
