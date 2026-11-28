import { describe, expect, it } from 'vitest';
import { ADMISSION_WARN_MS, admissionDeadline, requeueUrl, soldOut } from '../src/admission-timer.js';
import type { CatalogEvent } from '../src/checkout-model.js';

const tt = (onSale: boolean, available: number | null) => ({ id: 't', code: 'GA', name: 'GA', mode: 'GA', onSale, price: 1, available });
const ev = (status: string, ...types: ReturnType<typeof tt>[]): CatalogEvent =>
  ({ slug: 's', title: 'x', status, shows: [{ id: 'sh', name: null, startsAt: '', venueName: '', ticketTypes: types }] });

describe('admission time on the checkout', () => {
  it('the deadline is the admission expiry; none without an admission', () => {
    expect(admissionDeadline({ admission: 'a', expiresAt: '2026-11-28T10:15:00.000Z' })).toBe(Date.parse('2026-11-28T10:15:00.000Z'));
    expect(admissionDeadline(null)).toBeNull();
    expect(admissionDeadline({ admission: 'a', expiresAt: 'nope' })).toBeNull();
    expect(ADMISSION_WARN_MS).toBe(60_000);
  });
  it('sold out: the status says so, or no ticket type has tickets on sale', () => {
    expect(soldOut(ev('SOLD_OUT', tt(true, 5)))).toBe(true);
    expect(soldOut(ev('ON_SALE', tt(true, 0), tt(false, 9)))).toBe(true);
    expect(soldOut(ev('ON_SALE', tt(true, 0), tt(true, 1)))).toBe(false);
    expect(soldOut(ev('ON_SALE', tt(true, null)))).toBe(false); // seated: counted on the seat map
  });
  it('back to the queue for this event, flagged as a lapsed time', () => {
    expect(requeueUrl('hoa-nhac-mua-dong')).toBe('/waiting?return=/checkout/hoa-nhac-mua-dong&expired=1');
    expect(requeueUrl('hoa-nhac-mua-dong', 'abc-1')).toBe('/waiting?return=/checkout/hoa-nhac-mua-dong&event=abc-1&expired=1');
  });
});
