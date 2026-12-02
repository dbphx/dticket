// Writing a scan before the screen says anything (spec 03 §4 "Không lưu = không cho vào"): the scan goes to the outbox,
// the local history and the ticket's new state in ONE IndexedDB transaction, and only when that has committed does the
// OK appear. If the write fails (storage full, tab dying) staff see a red error and the ticket is not admitted, so a
// rescan after a reload can never show OK for a scan that has no outbox entry.
import { sha256Hex } from './api.js';
import type { Result } from './scan.js';
import type { Store } from './store.js';
import type { GateRec, LocalScan, OutScan, TicketRec } from './types.js';
import type { TicketIndex } from './sync.js';

export const SAVE_FAILED: Result = {
  kind: 'INVALID', title: 'KHÔNG LƯU ĐƯỢC', detail: 'Không lưu được lượt quét — thử lại', tone: 'red',
  deviceResult: 'UNKNOWN_TICKET', ticketId: null, ticketVersion: null, ticket: null,
};

export interface CommitIn {
  r: Result;
  method: 'QR' | 'MANUAL_CODE';
  rawText: string | null;
  nowMs: number;
  scanId: string;
  gate: GateRec | null;
  deviceLabel: string;
  offsetMs: number;
  wasOffline: boolean;
  store: Store;
  index: TicketIndex;
}

/** true: written (memory updated after the commit). false: the write failed, nothing changed. */
export async function commitScan(c: CommitIn): Promise<{ ok: true; scan: OutScan } | { ok: false }> {
  const { r } = c;
  try {
    const rawHash = c.rawText === null ? null : await sha256Hex(new TextEncoder().encode(c.rawText));
    let updated: TicketRec | null = null;
    if (r.kind === 'OK' && r.ticket) {
      updated = { ...r.ticket, status: 'CHECKED_IN', checkedInAt: new Date(c.nowMs).toISOString(), checkedInGateName: c.gate?.name ?? null, checkedInDeviceLabel: c.deviceLabel };
    }
    const scan: OutScan = {
      id: c.scanId, ticketId: r.ticketId, ticketVersion: r.ticketVersion, rawHash, method: c.method, direction: 'IN',
      deviceResult: r.deviceResult, scannedAt: new Date(c.nowMs).toISOString(), clockOffsetMs: Math.round(c.offsetMs),
      wasOffline: c.wasOffline, operatorLabel: null, gateId: c.gate?.id ?? null,
    };
    const local: LocalScan = { id: scan.id, at: c.nowMs, ticketId: r.ticketId, code: r.ticket?.code ?? null, result: r.deviceResult, method: c.method };
    await c.store.recordScan(scan, local, updated ?? (r.fetched ? r.ticket : null));
    if (r.fetched && r.ticket) c.index.put(r.ticket);
    if (updated) c.index.put(updated);
    return { ok: true, scan };
  } catch (e) {
    console.error('scan not saved', e);
    return { ok: false };
  }
}
