// Device storage (spec 03 §4.3): IndexedDB stores meta, keys, tickets, scans_outbox, scans_local (+ scans_rejected
// for the scans the server refused). No PII: a ticket is a code, a status and where it was scanned. The tickets
// also live in a Map in memory (sync.ts TicketIndex) for O(1) lookups; IndexedDB is the durable copy.
import type { KeyRec, LocalScan, OutScan, RejectedScan, TicketRec } from './types.js';

export interface Store {
  getMeta<T>(key: string): Promise<T | undefined>;
  setMeta(key: string, value: unknown): Promise<void>;
  setKeys(keys: KeyRec[]): Promise<void>;
  getKeys(): Promise<KeyRec[]>;
  putTickets(ts: TicketRec[]): Promise<void>;
  replaceTickets(ts: TicketRec[]): Promise<void>;
  allTickets(): Promise<TicketRec[]>;
  /** One transaction: the scan into the outbox and the local history, the ticket's new state into tickets. */
  recordScan(scan: OutScan, local: LocalScan | null, ticket: TicketRec | null): Promise<void>;
  /** The outbox, oldest first (ids are UUIDv7). */
  outbox(): Promise<OutScan[]>;
  removeOutbox(ids: string[]): Promise<void>;
  local(sinceMs: number): Promise<LocalScan[]>;
  pruneLocal(beforeMs: number): Promise<void>;
  addRejected(r: RejectedScan): Promise<void>;
  rejected(): Promise<RejectedScan[]>;
  /** Everything, the device identity too (meta holds the token and the CryptoKey): the device must enroll again.
   *  Used after a revoke / expiry, once the outbox has been handed to the server (Syncer.revoke). */
  wipe(): Promise<void>;
}

const sortById = <T extends { id: string }>(xs: T[]): T[] => xs.sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));

export function memStore(): Store {
  const meta = new Map<string, unknown>();
  let keys: KeyRec[] = [];
  const tickets = new Map<string, TicketRec>();
  const out = new Map<string, OutScan>();
  const local = new Map<string, LocalScan>();
  const rejected = new Map<string, RejectedScan>();
  return {
    async getMeta<T>(k: string) { return meta.get(k) as T | undefined; },
    async setMeta(k, v) { meta.set(k, v); },
    async setKeys(k) { keys = k.map((x) => ({ ...x })); },
    async getKeys() { return keys.map((x) => ({ ...x })); },
    async putTickets(ts) { for (const t of ts) tickets.set(t.id, { ...t }); },
    async replaceTickets(ts) { tickets.clear(); for (const t of ts) tickets.set(t.id, { ...t }); },
    async allTickets() { return [...tickets.values()].map((t) => ({ ...t })); },
    async recordScan(s, l, t) {
      out.set(s.id, { ...s });
      if (l) local.set(l.id, { ...l });
      if (t) tickets.set(t.id, { ...t });
    },
    async outbox() { return sortById([...out.values()].map((s) => ({ ...s }))); },
    async removeOutbox(ids) { for (const id of ids) out.delete(id); },
    async local(since) { return sortById([...local.values()].filter((l) => l.at >= since)); },
    async pruneLocal(before) { for (const [k, l] of local) if (l.at < before) local.delete(k); },
    async addRejected(r) { rejected.set(r.id, r); },
    async rejected() { return sortById([...rejected.values()]); },
    async wipe() {
      meta.clear(); keys = []; tickets.clear(); out.clear(); local.clear(); rejected.clear();
    },
  };
}

const DB_NAME = 'dticket-checkin';
const DB_VERSION = 1;
const STORES = ['meta', 'keys', 'tickets', 'scans_outbox', 'scans_local', 'scans_rejected'] as const;
type StoreName = (typeof STORES)[number];

function req<T>(r: IDBRequest<T>): Promise<T> {
  return new Promise((res, rej) => {
    r.onsuccess = () => res(r.result);
    r.onerror = () => rej(r.error);
  });
}

function done(tx: IDBTransaction): Promise<void> {
  return new Promise((res, rej) => {
    tx.oncomplete = () => res();
    tx.onerror = () => rej(tx.error);
    tx.onabort = () => rej(tx.error ?? new Error('transaction aborted'));
  });
}

export function openDb(factory: IDBFactory = indexedDB): Promise<IDBDatabase> {
  return new Promise((res, rej) => {
    const o = factory.open(DB_NAME, DB_VERSION);
    o.onupgradeneeded = () => {
      const db = o.result;
      db.createObjectStore('meta'); // key = name (the device's CryptoKey lives here, structured-cloned)
      db.createObjectStore('keys', { keyPath: 'kid' });
      db.createObjectStore('tickets', { keyPath: 'id' });
      db.createObjectStore('scans_outbox', { keyPath: 'id' });
      db.createObjectStore('scans_local', { keyPath: 'id' });
      db.createObjectStore('scans_rejected', { keyPath: 'id' });
    };
    o.onsuccess = () => res(o.result);
    o.onerror = () => rej(o.error);
  });
}

/** The IndexedDB store. Keys of an object store come back sorted, so a UUIDv7 keyPath reads oldest first. */
export function idbStore(db: IDBDatabase): Store {
  const all = async <T>(name: StoreName): Promise<T[]> => req(db.transaction(name).objectStore(name).getAll() as IDBRequest<T[]>);
  const putAll = async (name: StoreName, rows: unknown[], clear = false): Promise<void> => {
    const tx = db.transaction(name, 'readwrite');
    const os = tx.objectStore(name);
    if (clear) os.clear();
    for (const r of rows) os.put(r);
    await done(tx);
  };
  return {
    getMeta: async <T>(k: string) => req(db.transaction('meta').objectStore('meta').get(k) as IDBRequest<T | undefined>),
    async setMeta(k, v) {
      const tx = db.transaction('meta', 'readwrite');
      tx.objectStore('meta').put(v, k);
      await done(tx);
    },
    setKeys: (k) => putAll('keys', k, true),
    getKeys: () => all<KeyRec>('keys'),
    putTickets: (ts) => putAll('tickets', ts),
    replaceTickets: (ts) => putAll('tickets', ts, true),
    allTickets: () => all<TicketRec>('tickets'),
    async recordScan(s, l, t) {
      const tx = db.transaction(['scans_outbox', 'scans_local', 'tickets'], 'readwrite');
      tx.objectStore('scans_outbox').put(s);
      if (l) tx.objectStore('scans_local').put(l);
      if (t) tx.objectStore('tickets').put(t);
      await done(tx);
    },
    outbox: () => all<OutScan>('scans_outbox'),
    async removeOutbox(ids) {
      const tx = db.transaction('scans_outbox', 'readwrite');
      for (const id of ids) tx.objectStore('scans_outbox').delete(id);
      await done(tx);
    },
    async local(since) { return (await all<LocalScan>('scans_local')).filter((l) => l.at >= since); },
    async pruneLocal(before) {
      const tx = db.transaction('scans_local', 'readwrite');
      const os = tx.objectStore('scans_local');
      for (const l of await req(os.getAll() as IDBRequest<LocalScan[]>)) if (l.at < before) os.delete(l.id);
      await done(tx);
    },
    addRejected: (r) => putAll('scans_rejected', [r]),
    rejected: () => all<RejectedScan>('scans_rejected'),
    async wipe() {
      const tx = db.transaction([...STORES], 'readwrite');
      for (const n of STORES) tx.objectStore(n).clear();
      await done(tx);
    },
  };
}
