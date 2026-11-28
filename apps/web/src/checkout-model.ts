// What the checkout buys: the catalog shapes it reads (GET /v1/events/{slug}), the POST /v1/me/orders body built
// from the buyer's choice (GA quantities per ticket type, seats from the seat map) and the shown total.
export interface CatalogTicketType {
  id: string; code: string; name: string; mode: string; onSale: boolean; price: number; available: number | null;
  maxPerOrder?: number;
  /** A zone ticket (GA sold per area of the map): the zone section's code; null/absent = plain GA or seats. */
  zoneCode?: string | null;
}
export interface CatalogShow { id: string; name: string | null; startsAt: string; venueName: string; ticketTypes: CatalogTicketType[] }
export interface CatalogEvent { id?: string; slug: string; title: string; status: string; shows: CatalogShow[] }
export interface OrderBody { showId: string; items?: { ticketTypeId: string; qty: number }[]; seats?: string[]; turnstileToken?: string }

/** Per order (spec 04: min(perOrderLimit, 10)); the api enforces the real limits (QUANTITY_LIMIT_EXCEEDED). */
export const MAX_PER_ORDER = 10;

export function orderBody(showId: string, qty: ReadonlyMap<string, number>, seats: readonly string[]): OrderBody | null {
  const items = [...qty].filter(([, n]) => n > 0).map(([ticketTypeId, n]) => ({ ticketTypeId, qty: n }));
  if (items.length === 0 && seats.length === 0) return null;
  const b: OrderBody = { showId };
  if (items.length) b.items = items;
  if (seats.length) b.seats = [...seats];
  return b;
}

export function selectionTotal(show: CatalogShow, qty: ReadonlyMap<string, number>, seats: readonly { ticketTypeId: string | null }[]): number {
  const price = new Map(show.ticketTypes.map((t) => [t.id, t.price]));
  let sum = 0;
  for (const [id, n] of qty) sum += (price.get(id) ?? 0) * n;
  for (const s of seats) sum += s.ticketTypeId ? price.get(s.ticketTypeId) ?? 0 : 0;
  return sum;
}

/** Most of one GA type the buyer may pick: the per-order cap, what is left, the type's own limit. */
export function maxQty(tt: CatalogTicketType): number {
  if (!tt.onSale) return 0;
  return Math.max(0, Math.min(MAX_PER_ORDER, tt.maxPerOrder ?? MAX_PER_ORDER, tt.available ?? MAX_PER_ORDER));
}

/** Where the ticket mail goes: the same rule as the api (one "@", a dot in the domain, ASCII printable only, none of <>,;"()\, ≤ 254). */
export function validBuyerEmail(raw: string): string | null {
  const s = raw.replace(/^ +| +$/g, '');
  if (!s || s.length > 254 || /[^\u0021-\u007e]|[<>,;"()\\]/.test(s)) return null;
  const at = s.indexOf('@');
  if (at < 1 || at !== s.lastIndexOf('@') || at > 64) return null;
  const d = s.slice(at + 1);
  if (d.length < 3 || !d.includes('.') || d.startsWith('.') || d.endsWith('.') || d.includes('..')) return null;
  return s;
}
