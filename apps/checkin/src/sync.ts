// Bootstrap, the 5 s delta sync, the scan upload (batches of ≤ 200, idempotent by scan id) and the heartbeat
// (spec 03 §4.4). The device keeps working with no network: scans wait in the outbox, in id (= time) order.
import { ApiError, NetworkError, type ApiLike } from './api.js';
import type { Store } from './store.js';
import type { GateRec, KeyRec, OutScan, ScanResultResponse, TicketRec } from './types.js';

export type { ApiLike };

export const BATCH = 200;
export const SYNC_EVERY_MS = 5_000;
export const HEARTBEAT_EVERY_MS = 30_000;

/** The device clock corrected by the server's (serverTime − local midpoint of the request). */
export class Clock {
  offsetMs = 0;
  constructor(private readonly raw: () => number = () => Date.now()) {}
  now(): number { return this.raw() + this.offsetMs; }
  rawNow(): number { return this.raw(); }
}

/** tickets in memory: by id and by code. */
export class TicketIndex {
  private ids = new Map<string, TicketRec>();
  private codes = new Map<string, string>();
  get size(): number { return this.ids.size; }
  load(ts: TicketRec[]): void {
    this.ids.clear();
    this.codes.clear();
    for (const t of ts) this.put(t);
  }
  put(t: TicketRec): void {
    const old = this.ids.get(t.id);
    if (old && old.code !== t.code) this.codes.delete(old.code);
    this.ids.set(t.id, t);
    this.codes.set(t.code, t.id);
  }
  byId(id: string): TicketRec | null { return this.ids.get(id) ?? null; }
  byCode(code: string): TicketRec | null {
    const id = this.codes.get(code);
    return id ? (this.ids.get(id) ?? null) : null;
  }
  counts(): { valid: number; checkedIn: number } {
    let valid = 0;
    let checkedIn = 0;
    for (const t of this.ids.values()) {
      if (t.status === 'VALID') valid++;
      else if (t.status === 'CHECKED_IN') checkedIn++;
    }
    return { valid, checkedIn };
  }
}

export interface Conflict { ticketId: string; scanId: string }

export interface SyncState {
  online: boolean;
  /** Corrected ms of the last good sync (bootstrap or delta); null before the first. */
  lastSyncAt: number | null;
  syncing: boolean;
  pending: number;
  conflicts: Conflict[];
  /** The last error that is not "no network" (a signature the server refused, …). */
  lastError: string | null;
}

export type SyncEvent = 'state' | 'tickets' | 'gate' | 'keys';

export interface SyncDeps {
  api: ApiLike;
  store: Store;
  index: TicketIndex;
  clock: Clock;
  appVersion: string;
  battery?: () => Promise<number | null>;
  onRevoked: () => void;
  onChange?: (e: SyncEvent) => void;
}

interface TicketsAnswer {
  gate?: GateRec | null;
  gates?: GateRec[];
  keys?: KeyRec[];
  tickets?: TicketRec[];
  deviceRevoked?: boolean;
  syncSeq?: number | string;
  serverTime?: string;
  show?: { id: string };
}

const pick = (t: TicketRec): TicketRec => ({
  id: t.id, code: t.code, status: t.status, version: t.version, ticketTypeId: t.ticketTypeId ?? null, ticketTypeNo: t.ticketTypeNo ?? null,
  ticketTypeName: t.ticketTypeName ?? null, zoneCode: t.zoneCode ?? null, seatLabel: t.seatLabel ?? null,
  checkedInAt: t.checkedInAt ?? null, checkedInGateName: t.checkedInGateName ?? null, checkedInDeviceLabel: t.checkedInDeviceLabel ?? null,
});

export class Syncer {
  readonly state: SyncState = { online: true, lastSyncAt: null, syncing: false, pending: 0, conflicts: [], lastError: null };
  private busy: Promise<boolean> | null = null;
  private again = false;
  private timers: ReturnType<typeof setInterval>[] = [];

  constructor(private readonly d: SyncDeps) {}

  private emit(e: SyncEvent): void { this.d.onChange?.(e); }

  private async refreshPending(): Promise<void> {
    this.state.pending = (await this.d.store.outbox()).length;
  }

  private offsetFrom(serverTime: string | undefined, t0: number, t1: number): void {
    const st = serverTime ? Date.parse(serverTime) : NaN;
    if (Number.isNaN(st)) return;
    this.d.clock.offsetMs = Math.round(st - (t0 + t1) / 2);
    void this.d.store.setMeta('offsetMs', this.d.clock.offsetMs);
  }

  /** A call; a network failure is "offline" (returns null), DEVICE_REVOKED wipes, anything else is an error. */
  private async call(method: string, target: string, body?: unknown, timeoutMs?: number): Promise<{ json: any; t0: number; t1: number } | null> {
    const t0 = this.d.clock.rawNow();
    try {
      const r = await this.d.api.request(method, target, body, { timeoutMs });
      const t1 = this.d.clock.rawNow();
      this.state.online = true;
      this.state.lastError = null;
      return { json: r.json, t0, t1 };
    } catch (e) {
      if (e instanceof NetworkError) {
        this.state.online = false;
        return null;
      }
      if (e instanceof ApiError && e.code === 'DEVICE_REVOKED') {
        await this.revoke();
        return null;
      }
      this.state.lastError = e instanceof ApiError ? e.code : String(e);
      this.state.online = true;
      return null;
    }
  }

  async revoke(): Promise<void> {
    await this.d.store.wipe();
    this.d.index.load([]);
    this.d.onRevoked();
  }

  /** The tickets of an answer into memory and IndexedDB, overwriting by id. */
  private async applyTickets(incoming: TicketRec[]): Promise<void> {
    if (incoming.length === 0) return;
    // a scan of ours the server has not seen yet: an answer still showing VALID must not undo it
    const pending = new Set((await this.d.store.outbox()).filter((s) => s.deviceResult === 'OK' && s.ticketId).map((s) => s.ticketId!));
    const out: TicketRec[] = [];
    for (const raw of incoming) {
      const t = pick(raw);
      const mine = this.d.index.byId(t.id);
      if (mine && pending.has(t.id) && mine.status === 'CHECKED_IN' && t.status === 'VALID') continue;
      out.push(t);
    }
    await this.d.store.putTickets(out);
    for (const t of out) this.d.index.put(t);
    this.emit('tickets');
  }

  private async applyConfig(a: TicketsAnswer): Promise<void> {
    if (a.gates) {
      await this.d.store.setMeta('gates', a.gates);
      this.emit('gate');
    }
    if (a.gate !== undefined) {
      await this.d.store.setMeta('gate', a.gate);
      this.emit('gate');
    }
    if (a.keys && a.keys.length > 0) {
      await this.d.store.setKeys(a.keys);
      this.emit('keys');
    }
  }

  /** The first full download (spec 03 §4.4); must finish before the doors open. */
  async bootstrap(): Promise<boolean> {
    const r = await this.call('GET', '/v1/checkin/bootstrap', undefined, 120_000);
    if (!r) return false;
    const a = r.json as TicketsAnswer;
    const tickets = (a.tickets ?? []).map(pick);
    await this.d.store.replaceTickets(tickets);
    this.d.index.load(tickets);
    await this.applyConfig(a);
    if (a.show) await this.d.store.setMeta('show', a.show);
    await this.d.store.setMeta('syncSeq', a.syncSeq);
    this.offsetFrom(a.serverTime, r.t0, r.t1);
    this.state.lastSyncAt = this.d.clock.now();
    await this.d.store.setMeta('lastSyncAt', this.state.lastSyncAt);
    await this.refreshPending();
    this.emit('tickets');
    this.emit('state');
    return true;
  }

  private async delta(): Promise<boolean> {
    const since = await this.d.store.getMeta<number | string>('syncSeq');
    const r = await this.call('GET', `/v1/checkin/sync?since=${encodeURIComponent(String(since ?? 0))}`);
    if (!r) return false;
    const a = r.json as TicketsAnswer;
    if (a.deviceRevoked) {
      await this.revoke();
      return false;
    }
    await this.applyTickets(a.tickets ?? []);
    await this.applyConfig(a);
    if (a.syncSeq !== undefined) await this.d.store.setMeta('syncSeq', a.syncSeq);
    this.offsetFrom(a.serverTime, r.t0, r.t1);
    this.state.lastSyncAt = this.d.clock.now();
    await this.d.store.setMeta('lastSyncAt', this.state.lastSyncAt);
    return true;
  }

  /** Uploads the whole outbox, ≤ 200 per call, oldest first; stops at the first failed call. */
  async upload(): Promise<void> {
    for (;;) {
      const all = await this.d.store.outbox();
      this.state.pending = all.length;
      if (all.length === 0) return;
      const batch = all.slice(0, BATCH);
      const r = await this.call('POST', '/v1/checkin/scans', { scans: batch });
      if (!r) return;
      const results = ((r.json as { results?: ScanResultResponse[] }).results ?? []);
      const byId = new Map(batch.map((s) => [s.id, s]));
      const clear: string[] = [];
      for (const res of results) {
        const s = byId.get(res.id);
        if (!s) continue;
        clear.push(res.id);
        if (res.serverResult === 'REJECTED') {
          await this.d.store.addRejected({ id: s.id, at: this.d.clock.now(), reason: res.reason ?? 'REJECTED', code: this.d.index.byId(s.ticketId ?? '')?.code ?? null, scan: s });
        } else if (res.conflict && s.ticketId) {
          this.state.conflicts.push({ ticketId: s.ticketId, scanId: s.id });
        }
      }
      if (clear.length === 0) return; // an answer that names none of ours: do not spin
      await this.d.store.removeOutbox(clear);
      await this.refreshPending();
      this.emit('state');
      if (batch.length < BATCH) {
        if ((await this.d.store.outbox()).length === 0) return;
      }
    }
  }

  /** One round: the outbox first (so a conflict's winner is in the next delta), then the delta. */
  syncOnce(): Promise<boolean> {
    if (this.busy) return this.busy;
    this.state.syncing = true;
    this.emit('state');
    this.busy = (async () => {
      try {
        await this.upload();
        const ok = await this.delta();
        await this.refreshPending();
        return ok;
      } finally {
        this.state.syncing = false;
        this.busy = null;
        this.emit('state');
        if (this.again) {
          this.again = false;
          setTimeout(() => { void this.syncOnce(); }, 0);
        }
      }
    })();
    return this.busy;
  }

  /** A scan was just written: send it now (or right after the round in progress), not at the next 5 s tick. */
  kick(): void {
    if (this.busy) this.again = true;
    else void this.syncOnce();
  }

  async heartbeat(): Promise<void> {
    await this.refreshPending();
    const battery = (await this.d.battery?.()) ?? null;
    const r = await this.call('POST', '/v1/checkin/heartbeat', { battery, pendingScans: this.state.pending, appVersion: this.d.appVersion });
    if (r) {
      this.offsetFrom((r.json as { serverTime?: string })?.serverTime, r.t0, r.t1);
      if ((r.json as { deviceRevoked?: boolean })?.deviceRevoked) await this.revoke();
    }
    this.emit('state');
  }

  /** The 5 s sync loop and the 30 s heartbeat. */
  start(): void {
    this.stop();
    this.timers.push(setInterval(() => { void this.syncOnce(); }, SYNC_EVERY_MS));
    this.timers.push(setInterval(() => { void this.heartbeat(); }, HEARTBEAT_EVERY_MS));
    void this.syncOnce();
    void this.heartbeat();
  }

  stop(): void {
    for (const t of this.timers) clearInterval(t);
    this.timers = [];
  }
}
