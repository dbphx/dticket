import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildOffStatus, buildStatus, toVnIso } from '../../src/controller/status-builder.js';
import { FileEventAvailability, type EventAvailability } from '../../src/adapters/event-availability.js';
import { defaultCfg } from '../redis/helpers.js';
import { T0, insertSession, makeController, reset, startEnv, stopEnv, ticks, type Env } from './helpers.js';

const ev = (i: number): EventAvailability => ({ eventId: `e${i}`, slug: `s${i}`, title: `T${i}`, status: 'AVAILABLE' });

describe('buildStatus (§7.1)', () => {
  it('has exactly the §7.1 shape incl. gen', () => {
    const cfg = defaultCfg({
      state: 'ACTIVE', epoch: 7, gen: 3, opensAt: T0, redeemWindowS: 600,
      messageVi: 'Hạng GA đã hết vé.', messageEn: 'GA is sold out.',
    });
    const s = buildStatus(cfg, { serving: 18240, issued: 52311, advancePerSec: 88.43 }, [ev(1)], T0 + 751_000);
    expect(s).toEqual({
      qid: 'main', ep: 7, gen: 3, state: 'ACTIVE', hardPause: false,
      serving: 18240, issued: 52311, advancePerSec: 88.4,
      opensAt: '2026-12-01T10:00:00+07:00', redeemWindowSec: 600,
      message: { vi: 'Hạng GA đã hết vé.', en: 'GA is sold out.' },
      events: [ev(1)],
      updatedAt: '2026-12-01T10:12:31.000+07:00',
    });
    expect(Object.keys(s)).toEqual(['qid', 'ep', 'gen', 'state', 'hardPause', 'serving', 'issued', 'advancePerSec',
      'opensAt', 'redeemWindowSec', 'message', 'events', 'updatedAt']);
  });

  it('caps events at 20 and formats +07:00 with ms', () => {
    const s = buildStatus(defaultCfg(), { serving: 0, issued: 0, advancePerSec: 0 }, Array.from({ length: 25 }, (_, i) => ev(i)), T0 + 7);
    expect(s.events).toHaveLength(20);
    expect(s.updatedAt).toBe('2026-12-01T10:00:00.007+07:00');
    expect(toVnIso(Date.UTC(2026, 11, 31, 20, 0, 0))).toBe('2027-01-01T03:00:00+07:00');
  });

  it('OFF when no session (Review#4)', () => {
    expect(buildOffStatus(T0)).toEqual({
      qid: 'main', ep: null, gen: null, state: 'OFF', hardPause: false,
      serving: 0, issued: 0, advancePerSec: 0, opensAt: null, redeemWindowSec: null,
      message: { vi: null, en: null }, events: [], updatedAt: '2026-12-01T10:00:00.000+07:00',
    });
  });
});

describe('FileEventAvailability', () => {
  it('reads tools/dev/events.json (2 example events)', async () => {
    const path = new URL('../../../../tools/dev/events.json', import.meta.url).pathname;
    const list = await new FileEventAvailability(path).list();
    expect(list).toHaveLength(2);
    for (const x of list) expect(['AVAILABLE', 'LOW', 'SOLD_OUT']).toContain(x.status);
    expect(JSON.parse(readFileSync(path, 'utf8'))).toEqual(list);
  });

  it('caches for 5 s; a broken file keeps the last good list', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'wr-events-'));
    const path = join(dir, 'events.json');
    writeFileSync(path, JSON.stringify([ev(1)]));
    let now = 1_000_000;
    const src = new FileEventAvailability(path, () => now);
    expect(await src.list()).toEqual([ev(1)]);
    writeFileSync(path, JSON.stringify([ev(2)]));
    now += 4_999;
    expect(await src.list()).toEqual([ev(1)]);
    now += 1;
    expect(await src.list()).toEqual([ev(2)]);
    writeFileSync(path, '{not json');
    now += 5_000;
    expect(await src.list()).toEqual([ev(2)]);
    expect(await new FileEventAvailability(join(dir, 'missing.json')).list()).toEqual([]);
  });
});

describe('controller status (§6.1 step 9)', () => {
  let e: Env;
  beforeAll(async () => { e = await startEnv(); }, 180_000);
  afterAll(() => stopEnv(e));
  beforeEach(async () => {
    vi.restoreAllMocks();
    await reset(e);
  });
  const status = async () => JSON.parse((await e.r.redis.get(e.h.k.status))!);

  it('writes the status JSON each tick, incl. gen, events and advancePerSec', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE', messageVi: 'chào', messageEn: 'hi' });
    await e.h.setIssued(1_000);
    const events = { list: async () => [ev(1), ev(2)] };
    const hn = makeController(e, { t: T0 + 10_000, events });
    await hn.c.tickOnce();
    await e.h.patchCfg({ gen: 5 });
    await ticks(hn, 1);
    expect(await status()).toEqual({
      qid: 'main', ep: 7, gen: 5, state: 'ACTIVE', hardPause: false, serving: 176, issued: 1_000,
      advancePerSec: 88, opensAt: '2026-12-01T10:00:00+07:00', redeemWindowSec: 600,
      message: { vi: 'chào', en: 'hi' }, events: [ev(1), ev(2)], updatedAt: '2026-12-01T10:00:11.000+07:00',
    });
  });

  it('SCHEDULED session shows OFF with its opensAt; no live session → OFF status', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'SCHEDULED' });
    const hn = makeController(e, { t: T0 - 60 * 60_000 });
    await hn.c.tickOnce();
    expect(await status()).toMatchObject({ state: 'OFF', ep: 7, opensAt: '2026-12-01T10:00:00+07:00' });

    await e.repo.updateSessionState(sid, 'ENDED', ['SCHEDULED', 'PREQUEUE', 'OPENING', 'ACTIVE', 'PAUSED', 'DRAINING']);
    await ticks(hn, 1);
    expect(await status()).toEqual(buildOffStatus(hn.clock.t));
  });

  it('an events source failure does not break the tick', async () => {
    await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const hn = makeController(e, { t: T0 + 10_000, events: { list: async () => { throw new Error('x'); } } });
    const r = await hn.c.tickOnce();
    expect(r.leader).toBe(true);
    expect((await status()).events).toEqual([]);
  });
});
