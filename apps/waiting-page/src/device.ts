// X-Device-Hash on the waiting room's calls (GO-API-124 review round 1, item 7): the edge limits join and redeem
// per device (client IP + this id), so the many buyers behind one carrier NAT IP do not share one bucket. Same
// key and format as apps/web/src/device.ts: one id per browser for the queue and the checkout. Client supplied,
// so it can be forged; the edge still caps each IP on its own, and the queue only uses it to link accounts.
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
  let v: string | null = null;
  try {
    v = local.getItem(DEVICE_KEY);
  } catch {
    v = null;
  }
  if (v && RE.test(v)) return v;
  if (memo) return memo;
  const id = fresh();
  try {
    local.setItem(DEVICE_KEY, id);
  } catch {
    // storage blocked: this page keeps its own id
  }
  memo = id;
  return id;
}
