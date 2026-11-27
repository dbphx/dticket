// Display helpers. Dates are always shown in Asia/Ho_Chi_Minh (UTC+7, no DST), spec 04 §1.3.
export type Lang = 'vi' | 'en';

const VN_OFFSET_MIN = 7 * 60;
const WD_VI = ['CN', 'T2', 'T3', 'T4', 'T5', 'T6', 'T7'];
const WD_EN = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
const MON_EN = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
const p2 = (n: number) => String(n).padStart(2, '0');

const vnd = new Intl.NumberFormat('vi-VN', { style: 'currency', currency: 'VND', maximumFractionDigits: 0 });

/** "500.000 ₫" in both languages (VND is always written the Vietnamese way). */
export function formatPrice(amount: number, _lang: Lang): string {
  return vnd.format(amount);
}

/** Vietnam wall-clock parts of an instant. */
export function vnParts(iso: string): { y: number; m: number; d: number; wd: number; hh: number; mm: number } {
  const t = new Date(Date.parse(iso) + VN_OFFSET_MIN * 60_000);
  return { y: t.getUTCFullYear(), m: t.getUTCMonth(), d: t.getUTCDate(), wd: t.getUTCDay(), hh: t.getUTCHours(), mm: t.getUTCMinutes() };
}

/**
 * "T7, 20/12/2026 · 19:30" (vi) / "Sat, 20 Dec 2026 · 19:30" (en), with " (GMT+7)" when the browser is in
 * another zone. `browserOffsetMin` is Date#getTimezoneOffset() (-420 in Vietnam).
 */
export function formatDateTime(iso: string, lang: Lang, browserOffsetMin = new Date().getTimezoneOffset()): string {
  const v = vnParts(iso);
  const time = `${p2(v.hh)}:${p2(v.mm)}`;
  const s = lang === 'vi'
    ? `${WD_VI[v.wd]}, ${p2(v.d)}/${p2(v.m + 1)}/${v.y} · ${time}`
    : `${WD_EN[v.wd]}, ${v.d} ${MON_EN[v.m]} ${v.y} · ${time}`;
  return browserOffsetMin === -VN_OFFSET_MIN ? s : `${s} (GMT+7)`;
}

/** Short date for the event card stub: day number and month label. */
export function stubDate(iso: string, lang: Lang): { day: string; month: string; weekday: string } {
  const v = vnParts(iso);
  return {
    day: p2(v.d),
    month: lang === 'vi' ? `Th${v.m + 1}` : MON_EN[v.m]!,
    weekday: (lang === 'vi' ? WD_VI : WD_EN)[v.wd]!,
  };
}

/** OTP channel from what the buyer typed (spec 04 §1.3: one field, detected). */
export function channelOf(destination: string): 'email' | 'sms' {
  return destination.includes('@') ? 'email' : 'sms';
}

/** The digits of a typed or pasted code, at most 6. */
export function codeDigits(raw: string): string {
  return raw.replace(/\D/g, '').slice(0, 6);
}

export function mmss(seconds: number): string {
  return String(Math.max(0, Math.ceil(seconds)));
}

/** Time left until a hold expires: "mm:ss" (rounded up, never negative), "h:mm:ss" from an hour. */
export function countdown(ms: number): string {
  const s = Number.isFinite(ms) && ms > 0 ? Math.ceil(ms / 1000) : 0;
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  return h > 0 ? `${h}:${p2(m)}:${p2(s % 60)}` : `${p2(m)}:${p2(s % 60)}`;
}

/** Money as the api sends it in an OrderView (a JSON string of digits, 01 §3.2) or a catalog number. */
export function formatMoney(amount: string | number): string {
  const n = typeof amount === 'number' ? amount : /^-?\d+$/.test(amount) ? Number(amount) : Number.NaN;
  return Number.isFinite(n) ? vnd.format(n) : '—';
}

/**
 * A full name as the api stores it (PATCH /v1/me): trimmed, whitespace runs folded to one space; null
 * unless it is 2..100 characters.
 */
export function cleanFullName(raw: string): string | null {
  const name = raw.trim().split(/\s+/).join(' ');
  const n = [...name].length;
  return n >= 2 && n <= 100 ? name : null;
}
