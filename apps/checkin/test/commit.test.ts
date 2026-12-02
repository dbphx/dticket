import { describe, expect, it, vi } from 'vitest';
import { SAVE_FAILED, commitScan, type CommitIn } from '../src/commit.js';
import type { Result } from '../src/scan.js';
import { memStore, type Store } from '../src/store.js';
import { TicketIndex } from '../src/sync.js';
import { gateA, ticket } from './fixture.js';

const okResult = (t = ticket(1)): Result => ({ kind: 'OK', title: 'OK', detail: 'Vé thường', tone: 'green', deviceResult: 'OK', ticketId: t.id, ticketVersion: 1, ticket: t });

function input(over: Partial<CommitIn> = {}): CommitIn {
  const index = new TicketIndex();
  index.put(ticket(1));
  return { r: okResult(), method: 'QR', rawText: 'DT1:X', nowMs: 1_700_000_000_000, scanId: '0192a000-0000-7000-8000-000000000001', gate: gateA, deviceLabel: 'A-01', offsetMs: 0, wasOffline: false, store: memStore(), index, ...over };
}

describe('commitScan: the write comes before the OK', () => {
  it('writes outbox, history and the checked-in ticket, then updates memory', async () => {
    const c = input();
    const r = await commitScan(c);
    expect(r.ok).toBe(true);
    expect((await c.store.outbox()).map((s) => s.id)).toEqual([c.scanId]);
    expect((await c.store.outbox())[0]!.rawHash).toMatch(/^[0-9a-f]{64}$/);
    expect((await c.store.local(0))).toHaveLength(1);
    expect((await c.store.allTickets())[0]).toMatchObject({ status: 'CHECKED_IN', checkedInGateName: 'Cổng A', checkedInDeviceLabel: 'A-01' });
    expect(c.index.byId(ticket(1).id)?.status).toBe('CHECKED_IN');
  });

  it('a failing write is reported, nothing is admitted in memory, and a rescan decides on the old state', async () => {
    const store: Store = { ...memStore(), recordScan: vi.fn().mockRejectedValue(new Error('QuotaExceededError')) };
    const spy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const c = input({ store });
    expect(await commitScan(c)).toEqual({ ok: false });
    expect(c.index.byId(ticket(1).id)?.status).toBe('VALID');
    spy.mockRestore();
    expect(SAVE_FAILED).toMatchObject({ tone: 'red', detail: 'Không lưu được lượt quét — thử lại' });
    expect(SAVE_FAILED.kind).not.toBe('OK');
  });

  it('is cheap: well under the 300 ms budget per scan (memory store; IndexedDB adds one small transaction)', async () => {
    const c = input();
    const t0 = performance.now();
    for (let i = 0; i < 50; i++) await commitScan({ ...c, scanId: `0192a000-0000-7000-8000-${String(i).padStart(12, '0')}`, r: { ...okResult(), kind: 'ALREADY', tone: 'red', deviceResult: 'DUPLICATE' } });
    expect((performance.now() - t0) / 50).toBeLessThan(20);
  });
});
