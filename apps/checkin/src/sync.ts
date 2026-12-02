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

type CallResult =
  | { kind: 'ok'; json: any; t0: number; t1: number }
  | { kind: 'network' }
  | { kind: 'revoked' }
  | { kind: 'http'; status: number; code: string };

/** An HTTP answer that says this very request can never succeed (not auth, timeout or rate limit). */
const refused = (r: CallResult): r is Extract<CallResult, { kind: 'http' }> =>
  r.kind === 'http' && r.status >= 400 && r.status < 500 && r.status !== 401 && r.status !== 408 && r.status !== 429;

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
  /** Scans the server refused or could not take (rejected list + a batch stuck on an error): the banner "Có lượt quét không gửi được". */
  unsent: number;
  /** Revoked / expired, but this many scans could not be handed to the server yet: the device keeps them (blocking screen). */
  revokedUnsent: number;
}

export type SyncEvent = 'state' | 'tickets' | 'gate' | 'keys';

export interface SyncDeps {
  api: ApiLike;
  store: Store;
  index: TicketIndex;
  clock: Clock;
  appVersion: string;
  battery?: () => Promise<number | null>;
  /** Revoked and every scan handed to the server: the device has been wiped. */
  onRevoked: () => void;
  /** Revoked, but `unsent` scans could not be uploaded (no network, a server error): nothing was wiped. */
  onRevokedPending?: (unsent: number) => void;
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
  readonly state: SyncState = { online: true, lastSyncAt: null, syncing: false, pending: 0, conflicts: [], lastError: null, unsent: 0, revokedUnsent: 0 };
  private failures = 0;
  private backoffUntil = 0;
  private busy: Promise<boolean> | null = null;
  private revoking: Promise<void> | null = null;
  /** Set at the first DEVICE_REVOKED: the normal calls stop, only revoke() (the hand-over) runs. */
  private revoked = false;
  /** The hand-over finished and the device was wiped: revoke() is a no-op. */
  private wiped = false;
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

  /** One call, typed: no shared state between calls (a stale status of another call can never be read). A
   *  DEVICE_REVOKED answer is only reported: the caller hands over what it was sending, then calls revoke(). */
  private async callRaw(method: string, target: string, body?: unknown, timeoutMs?: number): Promise<CallResult> {
    const t0 = this.d.clock.rawNow();
    try {
      const r = await this.d.api.request(method, target, body, { timeoutMs });
      const t1 = this.d.clock.rawNow();
      this.state.online = true;
      this.state.lastError = null;
      return { kind: 'ok', json: r.json, t0, t1 };
    } catch (e) {
      if (e instanceof NetworkError) {
        this.state.online = false;
        return { kind: 'network' };
      }
      if (e instanceof ApiError && e.code === 'DEVICE_REVOKED') return { kind: 'revoked' };
      this.state.lastError = e instanceof ApiError ? e.code : String(e);
      this.state.online = true;
      return { kind: 'http', status: e instanceof ApiError ? e.status : 0, code: e instanceof ApiError ? e.code : String(e) };
    }
  }

  /** callRaw for the callers that only want the answer (null: no network, revoked or an error; revoked runs revoke()). */
  private async call(method: string, target: string, body?: unknown, timeoutMs?: number): Promise<{ json: any; t0: number; t1: number } | null> {
    const r = await this.callRaw(method, target, body, timeoutMs);
    if (r.kind === 'revoked') await this.revoke();
    return r.kind === 'ok' ? r : null;
  }

  /** At boot: the rejected scans of before the reload count as unsent at once. */
  async loadUnsent(): Promise<void> {
    await this.refreshUnsent(0);
  }

  /**
   * The server says this device is revoked or expired (any call: upload, delta, heartbeat). The scans it has not
   * uploaded are people already let in, so they go first: the whole outbox, ≤ 200 per call, to /v1/checkin/scans,
   * where the server quarantines a revoked device's signed upload (checkin_scan_rejected) before answering 401.
   * Only when the outbox is empty is the device wiped (onRevoked). If a call fails (no network, a server error)
   * nothing is wiped: the outbox stays, onRevokedPending(n) shows the blocking screen, and calling revoke()
   * again (the app retries) resumes. One revoke at a time.
   */
  revoke(): Promise<void> {
    this.revoked = true;
    if (this.wiped) return Promise.resolve();
    if (!this.revoking) {
      this.revoking = this.drainAndWipe().finally(() => { this.revoking = null; });
    }
    return this.revoking;
  }

  private async drainAndWipe(): Promise<void> {
    this.stop();
    const left = await this.drainRevoked();
    this.state.revokedUnsent = left;
    this.state.pending = left;
    if (left > 0) {
      this.emit('state');
      this.d.onRevokedPending?.(left);
      return;
    }
    await this.d.store.wipe();
    this.d.index.load([]);
    this.wiped = true;
    this.d.onRevoked();
  }

  /** Hands the outbox to the server after a revoke; returns how many scans are left (0 = all handed over). */
  private async drainRevoked(): Promise<number> {
    for (;;) {
      const all = await this.d.store.outbox();
      if (all.length === 0) return 0;
      const batch = all.slice(0, BATCH);
      const r = await this.callRaw('POST', '/v1/checkin/scans', { scans: batch });
      if (r.kind === 'revoked') {
        await this.d.store.removeOutbox(batch.map((s) => s.id)); // quarantined by the server
        continue;
      }
      if (r.kind === 'ok') {
        // not revoked for this call after all (a race with a re-activation): the answers apply as usual
        const n = await this.applyResults(batch, (r.json as { results?: ScanResultResponse[] }).results ?? []);
        if (n === 0) return all.length;
        continue;
      }
      return all.length; // no network or an error: keep everything, try again later
    }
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

  /** Reads one answer of /scans: clears what the server answered, files REJECTED, notes conflicts. */
  private async applyResults(batch: OutScan[], results: ScanResultResponse[]): Promise<number> {
    const byId = new Map(batch.map((s) => [s.id, s]));
    const clear: string[] = [];
    for (const res of results) {
      const s = byId.get(res.id);
      if (!s) continue;
      clear.push(res.id);
      if (res.serverResult === 'REJECTED') {
        await this.reject(s, res.reason ?? 'REJECTED');
      } else if (res.conflict && s.ticketId) {
        this.state.conflicts.push({ ticketId: s.ticketId, scanId: s.id });
      }
    }
    await this.d.store.removeOutbox(clear);
    return clear.length;
  }

  private async reject(s: OutScan, reason: string): Promise<void> {
    await this.d.store.addRejected({ id: s.id, at: this.d.clock.now(), reason, code: this.d.index.byId(s.ticketId ?? '')?.code ?? null, scan: s });
  }

  private async refreshUnsent(stuck: number): Promise<void> {
    this.state.unsent = (await this.d.store.rejected()).length + stuck;
  }

  /** A batch the server answered with an HTTP error: 4xx → one scan at a time so a bad scan blocks no other; else back off. */
  private async failedBatch(batch: OutScan[], first: Extract<CallResult, { kind: 'http' }>): Promise<void> {
    if (refused(first)) {
      let offline = false;
      let revoked = false;
      for (const s of batch) {
        if (batch.length === 1) {
          await this.reject(s, first.code);
          await this.d.store.removeOutbox([s.id]);
          break;
        }
        const one = await this.callRaw('POST', '/v1/checkin/scans', { scans: [s] });
        if (one.kind === 'ok') await this.applyResults([s], (one.json as { results?: ScanResultResponse[] }).results ?? []);
        else if (refused(one)) {
          // this scan alone is refused: it will never go through, keep it for staff in the rejected list
          await this.reject(s, one.code);
          await this.d.store.removeOutbox([s.id]);
        } else if (one.kind === 'revoked') {
          await this.d.store.removeOutbox([s.id]); // quarantined by the server; revoke() hands over the rest
          revoked = true;
          break;
        } else {
          offline = (one as CallResult).kind !== 'http'; // no network: not a failure of the scans, no backoff
          break; // the rest stays in the outbox
        }
      }
      if (revoked) {
        await this.revoke();
        return;
      }
      await this.refreshPending();
      if (offline) return;
      if ((await this.d.store.outbox()).length === 0) {
        this.failures = 0;
        await this.refreshUnsent(0);
        return;
      }
    }
    this.failures++;
    this.backoffUntil = this.d.clock.rawNow() + Math.min(SYNC_EVERY_MS * 2 ** this.failures, 60_000);
    await this.refreshUnsent((await this.d.store.outbox()).length);
  }

  /** Uploads the whole outbox, ≤ 200 per call, oldest first; stops at the first failed call. */
  async upload(): Promise<void> {
    if (this.revoked || this.d.clock.rawNow() < this.backoffUntil) return;
    for (;;) {
      const all = await this.d.store.outbox();
      this.state.pending = all.length;
      if (all.length === 0) return;
      const batch = all.slice(0, BATCH);
      const r = await this.callRaw('POST', '/v1/checkin/scans', { scans: batch });
      if (r.kind === 'network') return;
      if (r.kind === 'revoked') {
        await this.d.store.removeOutbox(batch.map((s) => s.id)); // quarantined by the server
        await this.revoke();
        return;
      }
      if (r.kind === 'http') {
        await this.failedBatch(batch, r);
        await this.refreshPending();
        this.emit('state');
        return;
      }
      this.failures = 0;
      this.backoffUntil = 0;
      const n = await this.applyResults(batch, (r.json as { results?: ScanResultResponse[] }).results ?? []);
      await this.refreshUnsent(0);
      if (n === 0) return; // an answer that names none of ours: do not spin
      await this.refreshPending();
      this.emit('state');
      if (batch.length < BATCH && (await this.d.store.outbox()).length === 0) return;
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
        if (this.revoked) return false;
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
    if (this.revoked) return;
    await this.refreshPending();
    const battery = (await this.d.battery?.()) ?? null;
    const r = await this.call('POST', '/v1/checkin/heartbeat', { battery, pendingScans: this.state.pending, appVersion: this.d.appVersion });
    if (r) {
      this.offsetFrom((r.json as { serverTime?: string })?.serverTime, r.t0, r.t1);
      if ((r.json as { deviceRevoked?: boolean })?.deviceRevoked) await this.revoke();
    }
    this.emit('state');
  }

  /** The 5 s sync loop and the 30 s heartbeat (stopped by a revoke). */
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
