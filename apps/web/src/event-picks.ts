// The two rails on /events: "Sự kiện hot" and "Sắp diễn ra", chosen from what the public APIs give today.
//
// Sắp diễn ra (upcoming): every listed event (PUBLISHED, ON_SALE, SOLD_OUT) whose first show is between now and
// UPCOMING_DAYS ahead, nearest first, at most UPCOMING_MAX; the page leaves out the ones already in the hot rail.
//
// Hot: only events on sale (ON_SALE, something to buy). Score, from data the catalog and the waiting room
// already publish:
//   +3  the waiting room's status (GET /wr/v1/status `events[]`) says LOW ("Sắp hết vé"),
//   +2  its sale opened within the last HOT_NEW_DAYS days ("Mới mở bán"),
//   +1  its first show is within HOT_SOON_DAYS days.
// Events scoring 0 are not hot. Ties: nearest show first, then title. At most HOT_MAX.
// A better ranking needs data the public API does not have yet (sales over the last hours, page views, the
// share of capacity left per event): see docs/superpowers/reports/2026-12-03-ui-ux-audit.md.

export interface ListedEvent {
  slug: string;
  title: string;
  status: string;
  saleOpensAt: string | null;
  firstShowAt: string | null;
  minPrice: number | null;
  coverUrl?: string | null;
  coverSrcset?: string | null;
  organizerName?: string;
}

/** Availability as the waiting room's status lists it (by slug). */
export type Availability = 'AVAILABLE' | 'LOW' | 'SOLD_OUT';

export const UPCOMING_DAYS = 30;
export const UPCOMING_MAX = 8;
export const HOT_MAX = 8;
export const HOT_NEW_DAYS = 7;
export const HOT_SOON_DAYS = 14;

const DAY = 86_400_000;
const at = (iso: string | null | undefined): number => (iso ? Date.parse(iso) : Number.NaN);

export type HotReason = 'low' | 'new' | 'soon';
export interface HotPick { event: ListedEvent; score: number; reason: HotReason }

function byShowThenTitle(a: ListedEvent, b: ListedEvent): number {
  const d = (at(a.firstShowAt) || Infinity) - (at(b.firstShowAt) || Infinity);
  return Number.isNaN(d) || d === 0 ? a.title.localeCompare(b.title, 'vi') : d;
}

/** "Sắp diễn ra": first show in [now, now + days], nearest first. */
export function upcoming(items: readonly ListedEvent[], now: number, days = UPCOMING_DAYS, max = UPCOMING_MAX,
  exclude: ReadonlySet<string> = new Set()): ListedEvent[] {
  const end = now + days * DAY;
  return items
    .filter((e) => ['PUBLISHED', 'ON_SALE', 'SOLD_OUT'].includes(e.status) && !exclude.has(e.slug))
    .filter((e) => { const t = at(e.firstShowAt); return Number.isFinite(t) && t >= now && t <= end; })
    .sort(byShowThenTitle)
    .slice(0, max);
}

/** "Sự kiện hot": on-sale events scored as the header says; the reason is the strongest signal. */
export function hot(items: readonly ListedEvent[], availability: ReadonlyMap<string, Availability>, now: number, max = HOT_MAX): HotPick[] {
  const picks: HotPick[] = [];
  for (const e of items) {
    if (e.status !== 'ON_SALE') continue;
    const show = at(e.firstShowAt);
    if (Number.isFinite(show) && show < now) continue; // the first show is over
    const low = availability.get(e.slug) === 'LOW';
    const opened = at(e.saleOpensAt);
    const isNew = Number.isFinite(opened) && opened <= now && now - opened <= HOT_NEW_DAYS * DAY;
    const soon = Number.isFinite(show) && show - now <= HOT_SOON_DAYS * DAY;
    const score = (low ? 3 : 0) + (isNew ? 2 : 0) + (soon ? 1 : 0);
    if (score === 0) continue;
    picks.push({ event: e, score, reason: low ? 'low' : isNew ? 'new' : 'soon' });
  }
  return picks.sort((a, b) => b.score - a.score || byShowThenTitle(a.event, b.event)).slice(0, max);
}

/** The waiting room's `events[]` as slug → availability (unknown shapes are skipped). */
export function availabilityMap(events: unknown): Map<string, Availability> {
  const m = new Map<string, Availability>();
  if (!Array.isArray(events)) return m;
  for (const v of events) {
    const o = v as { slug?: unknown; status?: unknown };
    if (typeof o?.slug === 'string' && (o.status === 'AVAILABLE' || o.status === 'LOW' || o.status === 'SOLD_OUT')) m.set(o.slug, o.status);
  }
  return m;
}
