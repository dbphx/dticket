// "Vé của tôi"'s offline copy (localStorage MY_TICKETS_KEY = {owner, data, savedAt}): the last upcoming answer of
// GET /v1/me/tickets, shown at the gate when the api cannot be reached. It holds QR codes (worth a ticket each),
// so it is bound to its owner, the `sub` of the access token it was fetched with: a copy of another account
// is deleted, never shown. It is also dropped at every sign-in (login.ts) and sign-out (shell.ts), so in a
// fresh tab with no token (offline: the owner cannot be checked) a copy can only be the last signed-in
// buyer's of this browser.
import { sdel, sget, sset } from './storage.js';

export const MY_TICKETS_KEY = 'dt_my_tickets_v1';

/** The `sub` of a JWT access token, or null (no token, not a JWT, no sub). */
export function tokenSubject(token: string | null | undefined): string | null {
  const part = token?.split('.')[1];
  if (!part) return null;
  try {
    const b64 = part.replace(/-/g, '+').replace(/_/g, '/');
    const v = JSON.parse(atob(b64.padEnd(Math.ceil(b64.length / 4) * 4, '='))) as { sub?: unknown } | null;
    return typeof v?.sub === 'string' && v.sub ? v.sub : null;
  } catch {
    return null;
  }
}

export interface SavedMine<T> { owner: string; data: T; savedAt: string }

/** Saves `data` for `owner`; nothing without an owner (a copy nobody can be checked against). */
export function saveMine<T>(s: Storage, owner: string | null, data: T, now = new Date()): void {
  if (!owner) {
    sdel(s, MY_TICKETS_KEY);
    return;
  }
  sset(s, MY_TICKETS_KEY, JSON.stringify({ owner, data, savedAt: now.toISOString() }));
}

/**
 * The copy for `owner` (null: no token in this tab, the owner is unknown), checked by `valid`; a copy of another
 * owner, without an owner or damaged is deleted and null returned.
 */
export function readMine<T>(s: Storage, owner: string | null, valid: (d: unknown) => d is T): SavedMine<T> | null {
  const raw = sget(s, MY_TICKETS_KEY);
  if (!raw) return null;
  try {
    const v = JSON.parse(raw) as { owner?: unknown; data?: unknown; savedAt?: unknown };
    if (typeof v.owner === 'string' && v.owner && (owner === null || v.owner === owner) && valid(v.data) &&
      typeof v.savedAt === 'string' && !Number.isNaN(Date.parse(v.savedAt))) {
      return { owner: v.owner, data: v.data, savedAt: v.savedAt };
    }
  } catch {
    // damaged: dropped below
  }
  sdel(s, MY_TICKETS_KEY);
  return null;
}

export function forgetMine(s: Storage): void {
  sdel(s, MY_TICKETS_KEY);
}
