// Waiting-room chaos suite (e2e/chaos/README.md lists every case). Runs against `pnpm full:up:scale` with
// `pnpm e2e:chaos`. Each case: a fresh ACTIVE session (the seed event's own gate, queue QID), N HTTP bots joined ahead of one real browser buyer,
// one injected fault while the buyer waits, then Chaos.finish(): the buyer must reach checkout with the
// seq it joined with, probes must get through, and the invariants (PG ↔ Redis ↔ clients, no duplicates,
// no HTTP 500) must hold. Every case's teardown restores the stack, also after a failure.
import { expect, test } from '@playwright/test';
import { bookOne, loginVia, patchSession } from '../../apps/waiting-page/e2e/helpers.js';
import {
  CHECKOUT_PATH, Chaos, EDGE_URL, HttpLog, MIN, QID, QUEUE_URL, call, compose, containers, docker, killContainer, leaderContainer, PG_SERVICE, psql,
  redisCli, restoreStack, sleep, startContainer, stopCases, waitHealthy, watchContext,
} from './harness.js';

// one worker, file order (playwright.config.ts); not 'serial', so a failing case does not skip the rest

// the controller's Redis → PG ticket reconcile runs every 5 ticks of 1 s (backend/internal/wr/controller/reconcile.go)
const RECONCILE_PERIOD_MS = 5_000;

test.beforeAll(async () => {
  await restoreStack();
});

test.afterEach(async () => {
  await stopCases();
  await restoreStack();
});

async function auditCount(sid: string, act: string): Promise<number> {
  return Number((await psql(`SELECT count(*) FROM waitingroom.audit_log WHERE action = '${act}' AND target = '${sid}'`, 'waitingroom'))[0]?.[0] ?? 0);
}

async function originStatus(log: HttpLog): Promise<{ status: number; body: any }> {
  return call(log, 'probe', 'status-origin', 'GET', `${QUEUE_URL}/wr/v1/status?q=${QID}`, { timeoutMs: 15_000 });
}

test('CH-01 Redis FLUSHALL while users wait → RECOVERING → restored from PG', async ({ page }) => {
  const c = await Chaos.open('CH-01');
  await c.fill(page);
  const before = await c.live();
  const audits = await auditCount(c.sessionId, 'WR_RECOVERY');
  c.mark(`FLUSHALL (gen ${before.gen}, serving ${before.serving})`);
  await redisCli(['FLUSHALL']);
  // the origin answers 503 WR_RECOVERING until the controller has rebuilt cfg (never WR_OFF)
  const o = await originStatus(c.log);
  expect([200, 503]).toContain(o.status);
  if (o.status === 200) expect(o.body.state).not.toBe('OFF');
  const after = await c.waitRecovered();
  c.mark(`recovered: gen ${before.gen} → ${after.gen}, serving ${after.serving}`);
  expect(after.gen, 'gen bumps on recovery').toBeGreaterThan(before.gen!);
  expect(after.serving, 'serving restored from waiting_room_serving_log').toBeGreaterThanOrEqual(before.serving! - 5);
  await expect.poll(() => auditCount(c.sessionId, 'WR_RECOVERY'), { timeout: 30_000 }).toBeGreaterThan(audits);
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-02 Redis container stop then start', async ({ page }) => {
  const c = await Chaos.open('CH-02');
  await c.fill(page);
  c.mark('redis stop');
  await compose(['stop', 'redis']);
  await sleep(10_000);
  const o = await originStatus(c.log);
  expect(o.status, 'queue-http answers 503 without Redis').toBe(503);
  c.mark('redis start');
  await compose(['start', 'redis']);
  await waitHealthy((await containers('redis'))[0]!);
  await c.waitRecovered();
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-03 Redis paused 10 s: only 503s, no 500, then recovery', async ({ page }) => {
  const c = await Chaos.open('CH-03');
  await c.fill(page);
  const probes = await c.swarm.mint(5);
  c.mark('redis pause');
  await compose(['pause', 'redis']);
  const t0 = Date.now();
  const joins = c.swarm.joinAll(probes); // retried on 503 like the page does
  const o = await originStatus(c.log);
  expect(o.status, 'origin /status with Redis frozen').toBe(503);
  await sleep(Math.max(0, 10_000 - (Date.now() - t0)));
  c.mark('redis unpause');
  await compose(['unpause', 'redis']);
  await joins;
  expect(probes.filter((b) => b.firstSeq !== null), 'probes joined once Redis was back').toHaveLength(5);
  const during = c.log.bad.filter((e) => e.t >= t0 && e.t <= t0 + 12_000 && e.status >= 500);
  expect(during.filter((e) => e.status !== 503), 'only 503 while Redis is frozen').toEqual([]);
  await c.waitRecovered();
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-04 Postgres stopped 30 s: join keeps working, redeem 503, PG gets every ticket back', async ({ page }) => {
  const c = await Chaos.open('CH-04');
  // one bot that never redeems by itself: seq 1, called at the first tick, redeemed by the test during the outage
  const [held] = await c.fill(page, { manual: 1 });
  await expect.poll(async () => (await c.live()).serving ?? 0, { timeout: 30_000 }).toBeGreaterThanOrEqual(held!.seq!);
  const probes = await c.swarm.mint(10); // tokens need the api's PG: mint first
  // the waiting room's own instance (waitingroom, with catalog, on pg-wrcat): identity's (tokens) stays up
  c.mark('postgres stop (pg-wrcat)');
  await compose(['stop', PG_SERVICE.waitingroom]);
  const t0 = Date.now();
  await c.swarm.joinAll(probes, { deadlineMs: 25_000 });
  const joined = probes.filter((b) => b.firstSeq !== null);
  c.mark(`joins during the PG outage: ${joined.length}/10`);
  expect(joined, 'join keeps working without PG (tickets buffered in memory)').toHaveLength(10);
  // The point of the case: a redeem that would be admitted with PG up answers 503, and nobody is admitted while PG
  // is down. Valve 1 (redeem.lua step 11) comes before the PG write, and the called bots keep its bucket empty
  // (the stepper calls a little more than the rate: about one 429 WR_BUSY RATE per admission in a healthy queue),
  // so the bots stop redeeming until the bucket holds a token again (rate ≥ 1/s) and a 429 is retried like the page does.
  await c.swarm.holdRedeems(true);
  await sleep(1_500);
  const admitted = c.swarm.admitted();
  let r = await c.swarm.redeem(held!);
  for (const until = Date.now() + 15_000; r.status === 429 && Date.now() < until; r = await c.swarm.redeem(held!)) {
    c.mark(`redeem during the PG outage → 429 ${r.body?.error?.code ?? ''} ${r.body?.error?.details?.reason ?? ''}: retried`);
    await sleep(Math.min(2_000, Number(r.body?.error?.details?.retryAfterMs) || 500));
  }
  c.mark(`redeem during the PG outage → ${r.status} ${r.body?.error?.code ?? ''} ${r.body?.error?.details?.reason ?? ''}`);
  expect(r.status, 'redeem without PG: 503 (the admission must be written synchronously)').toBe(503);
  // WR_RECOVERING = it passed valve 1 and the admission INSERT failed (not WR_PAUSED: a brake would refuse it with PG up too)
  expect(r.body?.error?.code, 'the 503 comes from the failed PG write').toBe('WR_RECOVERING');
  expect(held!.admission, 'no admission without its PG row').toBeNull();
  await c.swarm.holdRedeems(false); // the bots redeem again: 503 each, until PG is back
  await sleep(Math.max(0, 30_000 - (Date.now() - t0)));
  expect(c.swarm.admitted(), 'nobody is admitted while PG is down').toBe(admitted);
  c.mark('postgres start (pg-wrcat)');
  await compose(['start', PG_SERVICE.waitingroom]);
  await waitHealthy((await containers(PG_SERVICE.waitingroom))[0]!);
  held!.manual = false; // the swarm redeems it from now on
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-05 one queue-http SIGKILLed: traffic continues through the other', async ({ page }) => {
  // Was bug B3 (fixed in infra/compose/nginx.conf): a SIGKILLed container's IP drops packets (no RST), and
  // with the default 60 s proxy_connect_timeout joins/redeems hung until nginx tried the survivor. Now: 1 s
  // connect timeout then the next server, and Docker DNS re-resolved every 2 s drops the dead replica.
  const c = await Chaos.open('CH-05');
  await c.fill(page);
  const probes = await c.swarm.mint(20);
  const [victim] = await containers('queue-http');
  c.mark(`SIGKILL ${victim!.name}`);
  const killAt = Date.now();
  await killContainer(victim!);
  // requests in flight to the killed instance may end in a 502 (nginx cannot replay a sent POST); after
  // that nginx marks the server down and every request goes to the survivor
  c.opts.allowGateway = (e) => e.t <= killAt + 5_000;
  const j0 = Date.now();
  await c.swarm.joinAll(probes, { deadlineMs: 60_000 });
  c.mark(`20 joins after the kill took ${Date.now() - j0} ms`);
  expect(probes.filter((b) => b.firstSeq !== null), 'joins after the kill go through the other instance').toHaveLength(20);
  await sleep(30_000); // bots keep polling and redeeming through the survivor
  const hung = c.log.bad.filter((e) => e.status === 0 && e.t > killAt + 5_000);
  expect(hung.map((e) => `${e.who} ${e.route} ${e.code ?? ''} @+${((e.t - killAt) / 1000).toFixed(1)}s`),
    'after the kill every request is answered by the survivor (none hangs past the 20 s client timeout)').toEqual([]);
  await c.waitServingAdvance(60_000);
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-06 both queue-http killed then started: the page shows reconnecting and keeps its number', async ({ page }) => {
  const c = await Chaos.open('CH-06', { allowGateway: true }); // no upstream at all: the edge answers 502 itself
  await c.fill(page);
  const all = await containers('queue-http');
  c.mark('SIGKILL both queue-http');
  await Promise.all(all.map((x) => killContainer(x)));
  // stale-if-error keeps the last status; the page says "reconnecting" once updatedAt is > 15 s old
  await expect(page.locator('#headline')).toHaveText('Đang kết nối lại…', { timeout: 60_000 });
  await expect(page.locator('body')).toHaveAttribute('data-view', 'RECOVERING');
  await c.expectBuyerSeq();
  await sleep(5_000);
  c.mark('start both queue-http');
  await Promise.all(all.map((x) => startContainer(x)));
  await Promise.all(all.map((x) => waitHealthy(x)));
  await expect(page.locator('body')).not.toHaveAttribute('data-view', 'RECOVERING', { timeout: 60_000 });
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-07 leader controller SIGKILLed: the standby takes over within 5 s, serving keeps advancing', async ({ page }) => {
  const c = await Chaos.open('CH-07');
  await c.fill(page);
  const { value, container } = await leaderContainer();
  expect(container, `leader ${value} maps to a controller container`).not.toBeNull();
  c.mark(`SIGKILL leader ${container!.name} (${value})`);
  await killContainer(container!);
  const killed = Date.now();
  let next = '';
  await expect.poll(async () => {
    next = (await redisCli(['GET', `wr:${QID}:leader`])).trim();
    return next !== '' && next !== value;
  }, { timeout: 15_000, intervals: [100] }).toBe(true);
  const takeoverMs = Date.now() - killed;
  c.mark(`new leader ${next} after ${takeoverMs} ms`);
  expect(takeoverMs, 'standby takes the leader lock within 5 s').toBeLessThanOrEqual(5_000);
  const adv = await c.waitServingAdvance(20_000);
  c.mark(`serving ${adv.from} → ${adv.to} under the new leader`);
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-08 rolling restart of every queue and api container, one at a time', async ({ page }) => {
  const c = await Chaos.open('CH-08');
  await c.fill(page);
  const order = [...await containers('queue-http'), ...await containers('queue-controller'), ...await containers('commerce')];
  for (const x of order) {
    c.mark(`restart ${x.name}`);
    await docker(['restart', '-t', '10', x.id], { timeoutMs: 60_000 });
    await waitHealthy(x);
    await sleep(3_000);
  }
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-09 api (checkout) stopped: the brake stops serving from advancing; restarted, serving resumes', async ({ page }) => {
  // Was gap B2: nothing measured the api. Now each api pod publishes its order-route health every second
  // (wr:main:apiHealth, backend/internal/wr/apihealth); every pod silent for 10 s counts as checkout down
  // (api5xxPct 100), so the brake (evaluated every 5 s) is at 0 within ~15 s. CH-09b feeds the dev route.
  const c = await Chaos.open('CH-09');
  await c.fill(page);
  c.mark('api stop');
  await compose(['stop', 'commerce']);
  await sleep(20_000); // the brake is evaluated every 5 s
  const a = (await c.live()).serving!;
  await sleep(15_000);
  const b = await c.live();
  c.mark(`api down: serving ${a} → ${b.serving}, brakeFactor ${b.brakeFactor}`);
  expect(b.serving, 'serving frozen while checkout is down').toBe(a);
  await compose(['start', 'commerce']);
  await waitHealthy((await containers('commerce'))[0]!);
  await c.finish();
});

test('CH-09b api stopped, health fed by the test as the metrics pipeline: brake to 0, then serving resumes', async ({ page }) => {
  const c = await Chaos.open('CH-09b');
  await c.fill(page);
  // the test plays CloudWatch: probe the api every 2 s and post the result as /internal/dev/health
  let feeding = true;
  const feeder = (async () => {
    while (feeding) {
      // commerce (the checkout) answers: an unauthenticated order read is its 401. Not :4020/healthz, which is
      // identity's since GO-API-85 and stayed up while commerce was stopped (the brake never moved)
      const up = await fetch(`${EDGE_URL}/v1/me/orders/00000000-0000-4000-8000-000000000001`, { signal: AbortSignal.timeout(2_000) })
        .then((r) => r.status === 401, () => false);
      await call(c.log, 'probe', 'dev-health', 'POST', `${QUEUE_URL}/internal/dev/health?q=${QID}`, { body: { holdP95Ms: 0, pgCpu: 0, api5xxPct: up ? 0 : 100 } });
      await sleep(2_000);
    }
  })();
  try {
    c.mark('api stop');
    await compose(['stop', 'commerce']);
    await expect.poll(async () => (await c.live()).brakeFactor, { timeout: 45_000, intervals: [1_000] }).toBe(0);
    const a = (await c.live()).serving!;
    await sleep(15_000);
    const b = await c.live();
    c.mark(`brake 0: serving ${a} → ${b.serving}`);
    expect(b.serving, 'serving frozen while the brake is 0').toBe(a);
    await c.expectBuyerSeq();
    c.mark('api start');
    await compose(['start', 'commerce']);
    await waitHealthy((await containers('commerce'))[0]!);
    // §6.4: 60 s of api5xx < 1 % → 0.2, then +0.1 every 30 s
    await expect.poll(async () => (await c.live()).brakeFactor, { timeout: 3 * MIN, intervals: [2_000] }).toBeGreaterThan(0);
    c.mark(`brake released: ${(await c.live()).brakeFactor}`);
    await c.finish();
  } finally {
    feeding = false;
    await feeder;
  }
});

test('CH-10 browser offline 30 s while waiting: keeps its number on reconnect', async ({ page, context }) => {
  const c = await Chaos.open('CH-10');
  await c.fill(page);
  c.mark('browser offline');
  await context.setOffline(true);
  await expect(page.locator('#headline')).toHaveText('Đang kết nối lại…', { timeout: 30_000 });
  await sleep(30_000);
  await c.expectBuyerSeq();
  c.mark('browser online');
  await context.setOffline(false);
  await expect(page.locator('body')).toHaveAttribute('data-view', /^(WAITING|CALLED|PAUSED)$/, { timeout: 60_000 });
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-11 browser offline while being called, back within the redeem window: still reaches checkout', async ({ page, context }) => {
  const c = await Chaos.open('CH-11');
  await c.fill(page);
  c.mark('browser offline');
  await context.setOffline(true);
  await patchSession(c.sessionId, { rate: 40, confirm: true });
  await expect.poll(async () => (await c.live()).serving ?? 0, { timeout: 4 * MIN, intervals: [2_000] }).toBeGreaterThanOrEqual(c.buyer.seq!);
  c.mark('buyer called while offline');
  await sleep(20_000);
  expect(new URL(page.url()).pathname, 'offline: still on the waiting page').toBe('/waiting');
  c.mark('browser online');
  await context.setOffline(false);
  await c.finish();
});

test('CH-12 two tabs for one user: exactly one goes to checkout, the other offers "Mở ở tab này"', async ({ page, context }) => {
  const c = await Chaos.open('CH-12');
  await c.fill(page);
  const tabB = await context.newPage();
  await tabB.goto(`/waiting?return=${encodeURIComponent(CHECKOUT_PATH)}&event=${QID}`);
  await loginVia(tabB, c.buyer.cid); // the access token is per tab (sessionStorage)
  await expect(tabB.locator('body')).toHaveAttribute('data-seq', String(c.buyer.seq), { timeout: 30_000 });
  await expect(tabB.locator('#join')).toBeHidden();
  await c.finish({
    checkout: async () => {
      const tabs = [page, tabB];
      const onCheckoutNow = () => tabs.filter((p) => new URL(p.url()).pathname === CHECKOUT_PATH);
      await expect.poll(() => onCheckoutNow().length, { timeout: 8 * MIN, intervals: [1_000] }).toBe(1);
      await bookOne(onCheckoutNow()[0]!, 'GA', 60_000); // the checkout orders on "Đặt vé" (GO-API-31)
      await expect.poll(() => c.buyer.orders.filter((o) => o.status === 201).length, { timeout: 60_000, intervals: [1_000] }).toBe(1);
      const onCheckout = onCheckoutNow();
      expect(onCheckout, 'exactly one tab on checkout').toHaveLength(1);
      const other = tabs.find((p) => p !== onCheckout[0])!;
      await expect(onCheckout[0]!.locator('body')).toHaveAttribute('data-result', '201');
      await expect(other.locator('#open-here')).toBeVisible({ timeout: 30_000 });
      await expect(other.locator('#open-here')).toHaveText('Mở ở tab này');
      await sleep(8_000);
      expect(new URL(other.url()).pathname).toBe('/waiting');
      expect(c.buyer.orders, 'one order for the account').toHaveLength(1);
      return c.buyer.orders[0]!.admission;
    },
  });
});

test('CH-13 Redis maxmemory exhausted: 503, never 500; recovery after the limit is reset', async ({ page }) => {
  // Was bug B1 (fixed in backend/internal/wr/httpapi/errors.go isRedisOutage): the OOM reply ("OOM command
  // not allowed when used memory > 'maxmemory'") and the "EXECABORT Transaction discarded" it causes in
  // MULTI pipelines answered 500 INTERNAL; they are a Redis outage → 503 WR_RECOVERING.
  const c = await Chaos.open('CH-13');
  await c.fill(page);
  const probes = await c.swarm.mint(5);
  const used = Number(/used_memory:(\d+)/.exec(await redisCli(['INFO', 'memory']))?.[1]);
  const limit = Math.max(1_048_576, used - 256 * 1024);
  c.mark(`CONFIG SET maxmemory ${limit} (used ${used})`);
  await redisCli(['CONFIG', 'SET', 'maxmemory', String(limit)]);
  const t0 = Date.now();
  for (const b of probes) {
    const r = await call(c.log, 'bot', 'join', 'POST', `${EDGE_URL}/wr/v1/join?q=${QID}`, { bearer: b.token, body: { turnstileToken: 'pass' } });
    c.mark(`join under OOM → ${r.status} ${r.body?.error?.code ?? ''}`);
  }
  await sleep(15_000);
  c.mark('CONFIG SET maxmemory 0');
  await redisCli(['CONFIG', 'SET', 'maxmemory', '0']);
  const during = c.log.bad.filter((e) => e.t >= t0 && e.status >= 500);
  expect(during.filter((e) => e.status !== 503).map((e) => `${e.who} ${e.route} ${e.status} ${e.code ?? ''}`), 'Redis OOM → 503, never 500').toEqual([]);
  await c.swarm.joinAll(probes);
  await c.waitRecovered();
  await c.expectBuyerSeq();
  await c.finish();
});

test('CH-14 double failure: queue-http SIGKILL right after a join burst, then FLUSHALL one reconcile period later', async ({ page }) => {
  // waiting_room_ticket is written by each queue-http's TicketWriter every 1 s from memory; rows still in
  // the buffer of a SIGKILLed instance are gone. Redis still has those entries, and the leader controller
  // reconciles Redis → PG from the change feed (wr:<qid>:touched) every 5 s
  // (backend/internal/wr/controller/reconcile.go), so PG catches up within one period. The realistic
  // double failure is Redis lost after that. REMAINING WINDOW: a Redis loss within one reconcile period
  // (~5 s) of the kill can still lose the killed instance's newest rows (spec 06 §9.1).
  const c = await Chaos.open('CH-14');
  await c.fill(page);
  const burst = await c.swarm.mint(200);
  const [victim] = await containers('queue-http');
  c.opts.allowGateway = true; // the killed instance's in-flight joins end in 502
  let joined = 0;
  const joins = c.swarm.joinAll(burst, { concurrency: 24, onJoined: () => { joined++; } });
  await expect.poll(() => joined, { timeout: 2 * MIN, intervals: [50] }).toBeGreaterThanOrEqual(80);
  c.mark(`SIGKILL ${victim!.name} mid-burst (${joined} joined)`);
  await killContainer(victim!);
  await sleep(2 * RECONCILE_PERIOD_MS); // at least one reconcile pass after the kill (one period + slack)
  c.mark('FLUSHALL');
  await redisCli(['FLUSHALL']);
  await joins;
  await startContainer(victim!);
  await waitHealthy(victim!);
  await c.waitRecovered();
  await c.finish();
});

test('CH-15 KNOWN GAP: a large opening (assign_open Lua) outlives the 3 s Redis read timeout', async () => {
  // KNOWN GAP, not reproducible here: the opening job assigns the whole pre-queue in batches inside one Lua
  // call (assign_open). With ~200k pre-queue entries a batch can run longer than go-redis's 3 s read timeout:
  // the client gives up while Redis finishes the script, so the job sees an error for a batch that was in
  // fact applied (§6.2 relies on re-running batches idempotently). Triggering it needs a pre-queue of
  // ~10^5 customers, i.e. ~10^5 /dev/token mints and joins; at the local stack's speed (tens of joins/s on
  // a loaded laptop) that is over an hour, and the timing still depends on Redis CPU. Covered by the load
  // test plan (tools/loadtest/wr open.js) instead.
  test.fixme(true, 'needs a ~10^5 pre-queue to push assign_open past the 3 s read timeout; see comment');
});
