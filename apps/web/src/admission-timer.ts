// How long a buyer the waiting room let in may stay on the checkout (spec 06 §5.2: the admission's exp), and
// what happens when that time is up: back to the event page (never straight back into the queue: the buyer
// chooses to queue again with "Mua vé").
import type { StoredAdmission } from './admission.js';
import type { CatalogEvent } from './checkout-model.js';

/** When the admission lapses (ms since epoch), or null without one (no queue running: no time limit). */
export function admissionDeadline(a: StoredAdmission | null): number | null {
  if (!a) return null;
  const t = Date.parse(a.expiresAt);
  return Number.isFinite(t) ? t : null;
}

/** Nothing left to buy: the event says SOLD_OUT, or no ticket type of any show is on sale with tickets left. */
export function soldOut(e: CatalogEvent): boolean {
  if (e.status === 'SOLD_OUT') return true;
  return !e.shows.some((s) => s.ticketTypes.some((tt) => tt.onSale && (tt.available === null || tt.available > 0)));
}

/** The event page, telling it why (it shows "your time to buy ran out"); the buyer rejoins by choice. */
export function lapsedUrl(slug: string): string {
  return `/events/${slug}?expired=1`;
}

/** The last minute: the timer turns to a warning. */
export const ADMISSION_WARN_MS = 60_000;
