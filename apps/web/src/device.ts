// X-Device-Hash (07 §8.1): a random id kept in this browser's localStorage, sent with POST /v1/me/orders so the
// api can link accounts ordering from one device (DEVICE_FANOUT_ORDER). Client supplied, so it can be forged:
// the api only uses it to join accounts, never to clear one. The waiting page sends none yet; this is the one helper.
import { sget, sset } from './storage.js';

export const DEVICE_KEY = 'dt_device';
const RE = /^[0-9a-f]{32}$/;

function fresh(): string {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
}

let memo: string | null = null;

/** The device id (32 hex chars): stored, or a new one (kept for this page when storage is blocked). */
export function deviceHash(local: Storage): string {
  const v = sget(local, DEVICE_KEY);
  if (v && RE.test(v)) return v;
  const id = memo && !v ? memo : fresh();
  sset(local, DEVICE_KEY, id);
  if (sget(local, DEVICE_KEY) !== id) memo = id; // not persisted: same value for the rest of this page
  return id;
}
