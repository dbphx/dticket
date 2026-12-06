// Same-origin navigation targets (no open redirect) and the app's URL shapes.

export const DEFAULT_NEXT = '/events';
/** "Vé của tôi" (tickets.html; the ticket e-mail links here too). */
export const TICKETS_URL = '/tickets';
/** "Quản lý vé" (GO-API-144): the same page (tickets.html) with its three tabs: Vé sắp tới, Đã qua, Đơn hàng. */
export const MANAGE_TICKETS_URL = '/me/tickets';
export type TicketsTab = 'upcoming' | 'past' | 'orders';

/** A link into "Quản lý vé": a tab, and for the ticket tabs optionally one show's tickets only. */
export function manageTicketsUrl(tab: TicketsTab, show?: string): string {
  const q = new URLSearchParams({ tab });
  if (show && tab !== 'orders') q.set('show', show);
  return `${MANAGE_TICKETS_URL}?${q.toString()}`;
}
const SLUG_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;

/** True for an event slug (lower-case words joined by '-'): safe to put in a path. */
export function isSlug(s: unknown): s is string {
  return typeof s === 'string' && s.length <= 120 && SLUG_RE.test(s);
}

/**
 * `next` as a same-origin path (path + query + hash). The input is resolved and normalised by URL first,
 * so dot segments, backslashes and encoded dots ("/.//evil.com", "/%2e//evil.com") are judged by what
 * they become (the waiting page's safeReturn rules). A target that is /login itself falls back too.
 */
export function safeNext(raw: string | null | undefined, origin: string): string {
  if (!raw) return DEFAULT_NEXT;
  if (raw.includes('\\')) return DEFAULT_NEXT;
  let u: URL;
  try {
    u = new URL(raw, origin + '/');
  } catch {
    return DEFAULT_NEXT;
  }
  if (u.origin !== origin || (u.protocol !== 'http:' && u.protocol !== 'https:')) return DEFAULT_NEXT;
  if (u.pathname.startsWith('//') || u.pathname.includes('\\')) return DEFAULT_NEXT;
  if (isAuthPath(u.pathname)) return DEFAULT_NEXT;
  return u.pathname + u.search + u.hash;
}

export function loginUrl(next: string): string {
  return `/login?next=${encodeURIComponent(next)}`;
}

/** The account-creation form (the login page in signup mode, nginx /signup), returning to `next`. */
export function signupUrl(next: string): string {
  return `/signup?next=${encodeURIComponent(next)}`;
}

/** /login and /signup (and anything under them): never a `next` target, it would loop. */
export function isAuthPath(pathname: string): boolean {
  return ['/login', '/signup'].some((p) => pathname === p || pathname.startsWith(p + '/'));
}

/** Which form the login page shows: `/signup` (optional trailing slash) creates an account. */
export function authMode(pathname: string): 'login' | 'signup' {
  return pathname.replace(/\/$/, '') === '/signup' ? 'signup' : 'login';
}

/** "Mua vé": through the waiting room, back to this event's checkout (a no-op pass-through when it is off). */
export function waitingUrl(slug: string, eventId?: string): string {
  const base = `/waiting?return=/checkout/${slug}`;
  return eventId ? `${base}&event=${encodeURIComponent(eventId)}` : base;
}

/**
 * GET /v1/events/{requested} answers 301 for an old slug (the event was renamed) and fetch follows it: the body
 * is the event under its current slug. Returns the page URL to put in the address bar (history.replaceState),
 * or null when nothing changed or the answer is not a slug.
 */
export function movedEventPath(requested: string, current: string, search = '', hash = ''): string | null {
  if (current === requested || !SLUG_RE.test(current)) return null;
  return `/events/${current}${search}${hash}`;
}

/** The slug in `/events/{slug}` or `/checkout/{slug}` (one segment, optional trailing slash), else null. */
export function slugFrom(pathname: string, prefix: string): string | null {
  if (!pathname.startsWith(prefix)) return null;
  const s = pathname.slice(prefix.length).replace(/\/$/, '');
  return SLUG_RE.test(s) ? s : null;
}

/**
 * The gateway's pay page to send the buyer to: this origin (the dev mock page), or https on one of `hosts`
 * (config.ts PAYMENT_HOSTS, VITE_PAYMENT_HOSTS); else null.
 */
export function safePayUrl(raw: string | null | undefined, origin: string, hosts: readonly string[]): string | null {
  if (!raw) return null;
  let u: URL;
  try {
    u = new URL(raw, origin + '/');
  } catch {
    return null;
  }
  if ((u.protocol === 'http:' || u.protocol === 'https:') && u.origin === origin) return u.href;
  if (u.protocol === 'https:' && !u.username && !u.password && hosts.includes(u.host.toLowerCase())) return u.href;
  return null;
}

/** Where the gateway's return URL lands (the api redirects to it, 02 §5) and where the checkout sends finished orders. */
export function paymentResultUrl(orderId: string): string {
  return `/payment-result?orderId=${encodeURIComponent(orderId)}`;
}
