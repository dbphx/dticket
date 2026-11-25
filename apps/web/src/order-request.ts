// Stopgap until the real checkout (Task 12): what POST /v1/me/orders buys from /checkout/{slug} — one
// ticket of the first on-sale GA ticket type with tickets left, on the event's first show that has one.
export interface CatalogTicketType { id: string; mode: string; onSale: boolean; available: number | null }
export interface CatalogShow { id: string; ticketTypes: CatalogTicketType[] }
export interface OrderBody { showId: string; items: { ticketTypeId: string; qty: number }[] }

export function pickOrderBody(shows: readonly CatalogShow[] | null | undefined): OrderBody | null {
  for (const s of shows ?? []) {
    const tt = s.ticketTypes.find((x) => x.mode === 'GA' && x.onSale && (x.available ?? 0) > 0);
    if (tt) return { showId: s.id, items: [{ ticketTypeId: tt.id, qty: 1 }] };
  }
  return null;
}
