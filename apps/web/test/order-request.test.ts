import { describe, expect, it } from 'vitest';
import { pickOrderBody } from '../src/order-request.js';

const tt = (id: string, o: Partial<{ mode: string; onSale: boolean; available: number | null }> = {}) =>
  ({ id, mode: 'GA', onSale: true, available: 10, ...o });

describe('checkout stopgap: the order body', () => {
  it('takes one ticket of the first on-sale GA type with tickets left', () => {
    expect(pickOrderBody([
      { id: 's1', ticketTypes: [tt('seated', { mode: 'SEATED', available: null }), tt('later', { onSale: false }), tt('gone', { available: 0 })] },
      { id: 's2', ticketTypes: [tt('vip', { mode: 'SEATED', available: null }), tt('ga')] },
    ])).toEqual({ showId: 's2', items: [{ ticketTypeId: 'ga', qty: 1 }] });
  });
  it('null when nothing can be bought', () => {
    expect(pickOrderBody([{ id: 's1', ticketTypes: [tt('gone', { available: 0 })] }])).toBeNull();
    expect(pickOrderBody([])).toBeNull();
    expect(pickOrderBody(undefined)).toBeNull();
  });
});
