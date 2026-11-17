// Records the queue-http wire contract from the TS service for the Go port's TestGoldenJSONShapes.
// Drives the Nest/Fastify app in-process exactly as apps/queue/test/http/helpers.ts does (testcontainers
// PG + Redis, in-process mock-identity) and writes one JSON file per scenario to
// backend/internal/wr/httpapi/testdata/<name>.json: {status, headers, body}. Volatile values (tokens,
// timestamps, ids, numbers that depend on time) are replaced by placeholders of the SAME JSON type, so
// key sets, nesting, types and nulls stay exact.
//
// Run (Docker reachable, e.g. DOCKER_HOST=unix://$HOME/.orbstack/run/docker.sock):
//   pnpm exec tsx tools/dev/record-wr-fixtures.ts
import { spawnSync } from 'node:child_process';
import { mkdirSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, '../..');

// Nest needs legacy decorators (apps/queue/tsconfig.json); the repo root has no tsconfig, so re-exec once.
if (!process.env.TSX_TSCONFIG_PATH) {
  const r = spawnSync(process.execPath, [...process.execArgv, fileURLToPath(import.meta.url), ...process.argv.slice(2)], {
    stdio: 'inherit',
    env: { ...process.env, TSX_TSCONFIG_PATH: join(root, 'apps/queue/tsconfig.json') },
  });
  process.exit(r.status ?? 1);
}

const OUT = join(root, 'backend/internal/wr/httpapi/testdata');

/** Keys whose values change run to run; replaced by a placeholder of the same JSON type. */
const VOLATILE = new Set([
  'ticket', 'admission', 'serverTime', 'expiresAt', 'updatedAt', 'seq', 'retryAfterMs', 'x', 'kid', 'opensAt',
]);

function normalise(v: unknown, key?: string): unknown {
  if (v === null) return null;
  if (Array.isArray(v)) return v.map((x) => normalise(x));
  if (typeof v === 'object') {
    const o: Record<string, unknown> = {};
    for (const [k, x] of Object.entries(v as Record<string, unknown>)) o[k] = normalise(x, k);
    return o;
  }
  if (key && VOLATILE.has(key)) {
    if (typeof v === 'string') return `<${key}>`;
    if (typeof v === 'number') return 0;
  }
  return v;
}

/** Cookie value → placeholder; Max-Age → 0. Attributes stay exact. */
function normaliseCookie(c: string): string {
  return c.replace(/^([^=]+)=[^;]*/, '$1=<value>').replace(/Max-Age=\d+/, 'Max-Age=<n>');
}

const KEEP_HEADERS = ['content-type', 'cache-control', 'retry-after', 'set-cookie'];

interface Res { statusCode: number; headers: Record<string, unknown>; body: string }

function record(name: string, r: Res, note: string): void {
  const headers: Record<string, unknown> = {};
  for (const h of KEEP_HEADERS) {
    const v = r.headers[h];
    if (v === undefined) continue;
    if (h === 'set-cookie') headers[h] = (Array.isArray(v) ? v : [String(v)]).map((c) => normaliseCookie(String(c)));
    else if (h === 'retry-after') headers[h] = /^\d+$/.test(String(v)) ? (String(v) === '5' ? '5' : '<n>') : String(v);
    else headers[h] = String(v);
  }
  let body: unknown = null;
  let rawBody: string | null = null;
  if (r.body !== '') {
    try {
      body = normalise(JSON.parse(r.body));
    } catch {
      rawBody = r.body;
    }
  }
  const out = { name, note, status: r.statusCode, headers, body, ...(rawBody !== null ? { rawBody } : {}) };
  writeFileSync(join(OUT, `${name}.json`), `${JSON.stringify(out, null, 2)}\n`);
  console.info(`${name}: ${r.statusCode}`);
}

async function main(): Promise<void> {
  const { makeApp, seed, startHttpEnv, stopHttpEnv, ticketFor, token } = await import('../../apps/queue/test/http/helpers.js');
  const { buildStatus } = await import('../../apps/queue/src/controller/status-builder.js');
  mkdirSync(OUT, { recursive: true });

  const e = await startHttpEnv();
  type App = Awaited<ReturnType<typeof makeApp>>;
  let a: App | undefined;
  const fresh = async (cfg: Parameters<typeof seed>[1] = {}, pgState?: string, over: Parameters<typeof makeApp>[1] = {}) => {
    await a?.app.close();
    await seed(e, cfg, pgState);
    a = await makeApp(e, over);
    return a;
  };
  const inject = (o: Parameters<App['app']['inject']>[0]) => a!.app.inject(o) as unknown as Promise<Res>;
  const join = (auth: string, payload: object = { turnstileToken: 'pass' }) =>
    inject({ method: 'POST', url: '/wr/v1/join', headers: { authorization: auth }, payload });
  const redeem = (auth: string, payload: object) =>
    inject({ method: 'POST', url: '/wr/v1/redeem', headers: { authorization: auth }, payload });
  const me = (auth?: string) => inject({ method: 'GET', url: '/wr/v1/me', headers: auth ? { authorization: auth } : {} });
  const called = async () => {
    const t = await token(e);
    const j = JSON.parse((await join(t.auth)).body);
    await e.h.setServing(j.seq);
    return { ...t, ticket: j.ticket as string, seq: j.seq as number };
  };

  try {
    // ---------- status / jwks ----------
    await fresh();
    {
      const cfg = await e.r.store.readCfg();
      const st = buildStatus(cfg!, { serving: 5, issued: 9, advancePerSec: 1.25 }, [
        { eventId: 'e1', slug: 's', title: 'T', status: 'ON_SALE' } as never,
      ], Date.now());
      await e.r.redis.set(e.h.k.status, JSON.stringify(st));
      record('status_active', await inject({ method: 'GET', url: '/wr/v1/status' }), 'controller-built status JSON served verbatim');
    }
    await fresh();
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'ENDED'`);
    record('status_off', await inject({ method: 'GET', url: '/wr/v1/status' }), 'no live session: buildOffStatus');
    await fresh();
    record('status_recovering', await inject({ method: 'GET', url: '/wr/v1/status' }), 'live session, no status key');
    record('jwks', await inject({ method: 'GET', url: '/wr/v1/.well-known/jwks.json' }), 'admission JWKS');

    // ---------- join / me / redeem / leave ----------
    await fresh();
    {
      const t = await token(e);
      const r = await join(t.auth);
      record('join_waiting', r, 'ACTIVE join');
      record('me_waiting', await me(t.auth), 'me while WAITING');
      record('leave', await inject({ method: 'DELETE', url: '/wr/v1/me', headers: { authorization: t.auth } }), 'DELETE me');
      record('me_abandoned', await me(t.auth), 'me after leave');
    }
    {
      const c = await called();
      record('redeem_ok', await redeem(c.auth, { ticket: c.ticket }), 'first redeem');
      record('redeem_again', await redeem(c.auth, { ticket: c.ticket }), 'ADMITTED_EXISTING');
      record('join_admitted', await join(c.auth, { existingTicket: c.ticket }), 'join while ADMITTED');
      record('me_admitted', await me(c.auth), 'me while ADMITTED');
      await e.r.redis.hset(e.h.k.entry(c.cid), 'admExp', String(Date.now() - 1000));
      record('me_used_up', await me(c.auth), 'me after the admission lapsed');
    }
    await fresh({ state: 'PREQUEUE' }, 'PREQUEUE');
    {
      const t = await token(e);
      record('join_pre', await join(t.auth), 'PREQUEUE join');
      record('me_pre', await me(t.auth), 'me while PRE');
    }

    // ---------- errors ----------
    await fresh();
    record('err_unauthenticated', await me(), 'no bearer token');
    record('err_unauthenticated_join', await inject({ method: 'POST', url: '/wr/v1/join', payload: {} }), 'no bearer token (POST)');
    {
      const t = await token(e);
      record('err_bot_check_failed', await join(t.auth, {}), 'no turnstile token');
      for (let i = 0; i < 4; i++) await join(t.auth, {});
      record('err_rate_limited', await join(t.auth), '6th join in a minute');
    }
    record('err_phone_not_verified', await join((await token(e, { phoneVerified: false })).auth), 'requirePhoneVerified');
    record('err_account_blocked', await join((await token(e, { blocked: true })).auth), 'blocked');
    {
      const t = await token(e);
      await e.h.revokeCid(t.cid);
      record('err_revoked', await join(t.auth), 'rvc set');
      record('err_me_revoked', await me(t.auth), 'me revoked');
    }
    record('err_me_no_entry', await me((await token(e)).auth), 'me with no entry anywhere: 404');
    {
      const u = await token(e);
      record('err_redeem_no_entry', await redeem(u.auth, { ticket: ticketFor(e, u.cid, 1) }), '410 NO_ENTRY');
    }
    {
      const t = await token(e);
      const j = JSON.parse((await join(t.auth)).body);
      record('err_ticket_invalid', await redeem(t.auth, { ticket: 'x.y' }), 'bad ticket');
      record('err_not_yet', await redeem(t.auth, { ticket: j.ticket }), 'serving 0');
      await e.h.setServing(j.seq);
      record('err_ticket_stale', await redeem(t.auth, { ticket: ticketFor(e, t.cid, j.seq + 1000) }), 'stale ticket');
      await e.h.patchCfg({ hardPause: true });
      record('err_paused', await redeem(t.auth, { ticket: j.ticket }), 'hard pause');
      await e.h.patchCfg({ hardPause: false });
      await e.r.redis.hset(e.h.k.bucket1, 'tokens', '0', 'ts', String(Date.now() + 60_000));
      record('err_busy', await redeem(t.auth, { ticket: j.ticket }), 'bucket empty');
      await e.r.redis.del(e.h.k.bucket1);
      await e.h.putEntry(t.cid, { seq: j.seq, status: 'WAITING', firstTryAt: 700_000 });
      await e.h.addPassed(0, j.seq);
      record('err_ticket_expired', await redeem(t.auth, { ticket: j.ticket }), 'redeem window passed');
    }
    {
      const c = await called();
      const orig = e.r.store.redeem.bind(e.r.store);
      e.r.store.redeem = async () => { throw new Error('boom'); };
      try {
        record('err_internal', await redeem(c.auth, { ticket: c.ticket }), 'unexpected error');
      } finally {
        e.r.store.redeem = orig;
      }
    }
    for (const [state, name] of [['OFF', 'err_off'], ['DRAINING', 'err_closed'], ['RECOVERING', 'err_recovering_state']] as const) {
      await fresh({ state });
      record(name, await join((await token(e)).auth), `cfg state ${state}`);
    }
    await fresh();
    await e.r.redis.del(e.h.k.cfg);
    record('err_recovering', await join((await token(e)).auth), 'cfg missing');

    // ---------- framework behaviour ----------
    await fresh();
    const auth = (await token(e)).auth;
    record('err_not_found', await inject({ method: 'GET', url: '/nope' }), 'unknown route');
    record('err_method_not_found', await inject({ method: 'PUT', url: '/wr/v1/join', headers: { authorization: auth } }), 'unknown method');
    record('err_bad_json', await inject({
      method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, 'content-type': 'application/json' }, payload: '{"x":',
    }), 'malformed JSON');
    record('err_empty_json', await inject({
      method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, 'content-type': 'application/json' }, payload: '',
    }), 'content-type json, empty body');
    record('err_unsupported_media', await inject({
      method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, 'content-type': 'application/xml' }, payload: '<x/>',
    }), 'unsupported content-type');
    record('err_body_too_large', await inject({
      method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, 'content-type': 'application/json' },
      payload: JSON.stringify({ pad: 'x'.repeat(17 * 1024) }),
    }), 'body over 16 KiB');
    record('join_text_plain', await inject({
      method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, 'content-type': 'text/plain' }, payload: 'hello',
    }), 'text/plain body is accepted as a string (treated as {})');
    record('join_no_body', await inject({ method: 'POST', url: '/wr/v1/join', headers: { authorization: auth } }), 'no body at all');

    // ---------- internal ----------
    record('internal_health', await inject({
      method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 900, pgCpu: 40, api5xxPct: 0.5 },
    }), 'dev health');
    record('err_internal_health_bad', await inject({ method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 'x' } }), 'zod issues');
    record('internal_events_unauth', await inject({ method: 'POST', url: '/internal/redis-events', payload: { type: 'FAILOVER' } }), 'no token');
    record('internal_events_accepted', await inject({
      method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok' }, payload: { type: 'REBOOT' },
    }), '{type}');
    record('internal_events_sns_text', await inject({
      method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok', 'content-type': 'text/plain; charset=UTF-8' },
      payload: JSON.stringify({ Type: 'Notification', Message: JSON.stringify({ 'ElastiCache:FailoverComplete': 'x' }) }),
    }), 'SNS posts text/plain');
    record('internal_events_ignored', await inject({
      method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok' },
      payload: { Type: 'Notification', Message: JSON.stringify({ 'ElastiCache:SnapshotComplete': 'x' }) },
    }), 'not ours');
    await a.app.close();
    a = await makeApp(e, { nodeEnv: 'production' });
    record('err_dev_health_production', await inject({
      method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 1, pgCpu: 1, api5xxPct: 0 },
    }), 'not registered in production');
  } finally {
    await a?.app.close();
    await stopHttpEnv(e);
  }
}

main().then(() => process.exit(0), (err) => {
  console.error(err);
  process.exit(1);
});
