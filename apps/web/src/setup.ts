// Where a buyer goes right after signing in (spec 04 §1.3, plan "Password login and one-time profile"):
// an account without username / password / name is asked once for them (/account?setup=1&next=…), unless
// the buyer is on the way to paying: never away from a checkout, the waiting room in front of it or a payment
// result, and never while this tab holds an admission or the memo of an order (Review Focus 2). Then the top
// bar's "Hoàn tất tài khoản" link is the only reminder. "Quên mật khẩu" lands on the password section.
import { hasOrderMemo, readAdmission } from './admission.js';

export interface SignedInMe { profileComplete?: boolean }

export function setupUrl(next: string): string {
  return `/account?setup=1&next=${encodeURIComponent(next)}`;
}

/** The password section of the account page after a "Quên mật khẩu" phone sign-in. */
export function resetUrl(next: string): string {
  return `/account?reset=1&next=${encodeURIComponent(next)}#password`;
}

/** A path on the way to paying: /checkout/*, /waiting (it leads to a checkout), /payment-result. */
export function purchasePath(path: string): boolean {
  let p: string;
  try {
    p = new URL(path, 'http://x').pathname.replace(/\/$/, '');
  } catch {
    return false;
  }
  return p === '/waiting' || p === '/payment-result' || p === '/checkout' || p.startsWith('/checkout/');
}

/** This tab is in the middle of a purchase: a live admission or an order memo. */
export function holdsPurchase(storage: Storage, nowMs: number): boolean {
  return readAdmission(storage, nowMs) !== null || hasOrderMemo(storage);
}

/** True when the one-time setup page may be shown now (incomplete account, not mid-purchase). */
export function maySendToSetup(me: SignedInMe | null, next: string, storage: Storage, nowMs: number): boolean {
  if (!me || me.profileComplete !== false) return false;
  return !purchasePath(next) && !holdsPurchase(storage, nowMs);
}

/**
 * The page after a sign-in. `reset`: the buyer came through "Quên mật khẩu" (a phone sign-in to set a new
 * password): the password section, or the setup form when the account has no password yet.
 */
export function afterSignIn(o: { me: SignedInMe | null; next: string; storage: Storage; now: number; reset?: boolean }): string {
  if (o.reset && o.me) return o.me.profileComplete === false ? setupUrl(o.next) : resetUrl(o.next);
  return maySendToSetup(o.me, o.next, o.storage, o.now) ? setupUrl(o.next) : o.next;
}
