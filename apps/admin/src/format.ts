// Display and input helpers. Times are entered and shown in Asia/Ho_Chi_Minh (UTC+7, no DST), whatever the
// browser's zone; the api stores instants.
import { ApiError } from './api.js';
import { lang, locale, t, tKey } from './i18n.js';

const OFFSET_MS = 7 * 3600_000;
const p2 = (n: number) => String(n).padStart(2, '0');

/** ISO instant → `YYYY-MM-DDTHH:mm` (a datetime-local value) in Vietnam time; '' for null. */
export function toVnInput(iso: string | null | undefined): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const d = new Date(t + OFFSET_MS);
  return `${d.getUTCFullYear()}-${p2(d.getUTCMonth() + 1)}-${p2(d.getUTCDate())}T${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}`;
}

/** A datetime-local value read as Vietnam time → RFC 3339 with +07:00; null when empty or invalid. */
export function fromVnInput(v: string): string | null {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(v)) return null;
  const iso = `${v}:00+07:00`;
  return Number.isNaN(Date.parse(iso)) ? null : iso;
}

/** "19:30 · 01/12/2026" in Vietnam time (VI); "Dec 1, 2026, 19:30" (EN). */
export function formatVnTime(iso: string | null | undefined): string {
  const v = toVnInput(iso);
  if (!v) return '—';
  if (lang() === 'en') return vnDateTimeEn.format(Date.parse(iso!));
  const [date, time] = v.split('T');
  const [y, m, d] = date!.split('-');
  return `${time} · ${d}/${m}/${y}`;
}

const vnDateTimeEn = new Intl.DateTimeFormat('en-US', {
  timeZone: 'Asia/Ho_Chi_Minh', month: 'short', day: 'numeric', year: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23',
});

const vnd: Record<string, Intl.NumberFormat> = {};

/** VND in the page's language: "1.500.000 ₫" (VI), "₫1,500,000" (EN). */
export function formatVnd(n: number): string {
  const l = locale();
  vnd[l] ??= new Intl.NumberFormat(l, { style: 'currency', currency: 'VND', maximumFractionDigits: 0 });
  return vnd[l]!.format(n);
}

/** A plain number in the page's language (1.500.000 / 1,500,000). */
export function formatNumber(n: number): string {
  return n.toLocaleString(locale());
}

/** "1.500.000 ₫" / "300000" → 1500000; null when there is no number. */
export function parseVnd(s: string): number | null {
  const digits = s.replace(/[^\d]/g, '');
  return digits ? Number(digits) : null;
}

export function statusLabel(s: string): string {
  return tKey(`status.${s}`) ?? s;
}

/** An explanation of an API (or network) error in the page's language, with the details that matter. */
export function errorMessage(e: unknown): string {
  if (!(e instanceof ApiError)) return t('err.network');
  const d = e.details ?? {};
  switch (e.code) {
    case 'CAPACITY_BELOW_COMMITTED':
      return t('err.capacity', String(d.committed));
    case 'PUBLISH_PRECONDITION': {
      const missing = Array.isArray(d.missing) ? (d.missing as string[]).map((m) => tKey(`missing.${m}`) ?? m) : [];
      return t('err.publish', missing.join(', '));
    }
    case 'SEATMAP_INVALID': {
      const issues = Array.isArray(d.issues) ? (d.issues as string[]) : [];
      return t('err.seatmapInvalid', issues.length, `${issues.slice(0, 5).join('; ')}${issues.length > 5 ? '; …' : ''}`);
    }
    case 'EXPORT_TOO_LARGE':
      return t('err.export', formatNumber(Number(d.maxRows ?? 50000)));
    case 'VALIDATION_FAILED': {
      const issues = Array.isArray(d.issues) ? (d.issues as string[]) : [];
      return issues.length ? t('err.validation', issues.join('; ')) : t('err.validationPlain');
    }
  }
  const known = tKey(`err.${e.code}`);
  if (known) return known;
  // 429 / 503 (rate limit, overload, failover): say how long to wait when the server named it
  const wait = e.retryAfterS ?? (typeof d.retryAfter === 'number' ? d.retryAfter : null);
  const after = wait ? t('err.waitSeconds', Math.ceil(wait)) : t('err.waitMinutes');
  if (e.status === 429 || e.code === 'RATE_LIMITED') return t('err.tooFast', after);
  if (e.status === 503 || e.code === 'SERVICE_UNAVAILABLE') return t('err.overloaded', after);
  // no JSON error body: an nginx page (413 above its body limit, 502/504 while the api restarts)
  if (e.code === `HTTP_${e.status}`) {
    if (e.status === 413) return t('err.http413');
    if (e.status >= 500) return t('err.http5xx', e.status);
    return t('err.httpRefused', e.status);
  }
  return t('err.other', e.status, e.code);
}
