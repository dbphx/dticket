// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { errorMessage } from '../src/format.js';
import { ApiError } from '../src/api.js';
import {
  EMPTY_SALES_FILTER, type OtherPayments, type SaleRow, type SalesFilter, type SalesSummary, providerLabel, salesCsvPath, salesFilterForm, salesFilterFromParams,
  salesDateHint, salesFilterProblem, salesHash, salesPath, salesSummaryPath, salesView, summaryView, vnDayStart, vnDaysAgo,
} from '../src/sales.js';

function memStorage(): Storage {
  const m = new Map<string, string>();
  return {
    get length() { return m.size; }, clear: () => m.clear(), getItem: (k) => m.get(k) ?? null, key: (i) => [...m.keys()][i] ?? null,
    removeItem: (k) => { m.delete(k); }, setItem: (k, v) => { m.set(k, v); },
  };
}
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
const EVENT = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const SHOW = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const STAFF = '00000000-0000-4000-8000-0000000000a1';
const filter = (f: Partial<SalesFilter> = {}): SalesFilter => ({ ...EMPTY_SALES_FILTER, ...f });

const row = (over: Partial<SaleRow> = {}): SaleRow => ({
  itemId: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc', itemStatus: 'ACTIVE', orderId: 'dddddddd-dddd-4ddd-8ddd-dddddddddddd', orderCode: 'DT261204TFFZQK',
  orderStatus: 'PAID', eventId: EVENT, eventTitle: 'Đêm nhạc <b>Mùa Thu</b>', showId: SHOW, showName: 'Suất tối', showStartsAt: '2026-12-20T12:30:00Z',
  ticketTypeId: 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee', ticketTypeName: 'VIP', seatLabel: 'A-12', unitPrice: 480000, discountAmount: 0,
  serviceFeeAmount: 0, refundedAmount: 0, buyerName: 'Nguyễn An', buyerEmail: 'an@example.com', buyerPhone: '+84912345678',
  customerId: 'ffffffff-ffff-4fff-8fff-ffffffffffff', createdAt: '2026-12-04T02:55:00Z', paidAt: '2026-12-04T03:00:00Z', provider: 'VNPAY',
  method: 'VNPAY', providerRef: 'XU644RTYWRMS', providerTxnId: '15758914', attemptAmount: 480000, paymentFeeAmount: 0,
  orderTotalAmount: 480000, orderRefundedAmount: 0, ...over,
});

const NO_OTHER: OtherPayments = { attempts: 0, amount: 0, mismatchAttempts: 0, mismatchReceivedAmount: 0, refundsCompleted: 0,
  refundsCompletedAmount: 0, refundsOpen: 0, refundsOpenAmount: 0, refundsRejected: 0, refundsRejectedAmount: 0 };
const summary: SalesSummary = {
  totals: { orders: 3, paidOrders: 3, ticketsSold: 5, ticketsRefunded: 1, grossAmount: 2810000, gatewayAmount: 2810000, paymentFeeAmount: 10000,
    providerFeeEstimateAmount: 0, refundedAmount: 500000, netAmount: 2310000 },
  byPayment: [
    { provider: 'MOMO', method: 'MOMO_WALLET', orders: 1, paidOrders: 1, ticketsSold: 2, ticketsRefunded: 1, grossAmount: 1000000, gatewayAmount: 1000000,
      paymentFeeAmount: 0, providerFeeEstimateAmount: 0, refundedAmount: 500000, netAmount: 500000 },
    { provider: 'VNPAY', method: 'VNPAY', orders: 2, paidOrders: 2, ticketsSold: 3, ticketsRefunded: 0, grossAmount: 1810000, gatewayAmount: 1810000,
      paymentFeeAmount: 10000, providerFeeEstimateAmount: 0, refundedAmount: 0, netAmount: 1810000 },
  ],
  byTicketType: [{ ticketTypeId: 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee', ticketTypeName: 'Thường', eventId: EVENT, eventTitle: 'Đêm nhạc', showId: SHOW,
    showName: null, showStartsAt: '2026-12-20T12:30:00Z', tickets: 3, ticketsRefunded: 1, unitPriceAmount: 1500000, discountAmount: 0,
    serviceFeeAmount: 0, refundedAmount: 500000, netAmount: 1000000 }],
  byTicketTypeTruncated: false,
  otherPayments: { totals: { ...NO_OTHER }, byProvider: [] },
  gatewayCollectedAmount: 2810000,
  refundsInPeriod: { completed: { count: 2, amount: 700000 }, open: { count: 0, amount: 0 } },
};
const vnd = (el: Element | null) => (el?.textContent ?? '').replace(/\s/g, ' ');

/** An api whose fetch answers by path; the calls are kept. */
function fakeApi(answer: (path: string) => Response | Promise<Response>) {
  const calls: { path: string; headers: Record<string, string> }[] = [];
  const fetchMock = vi.fn(async (path: string, init?: RequestInit) => {
    calls.push({ path, headers: (init?.headers ?? {}) as Record<string, string> });
    return answer(path);
  });
  const api = new AdminApi({ storage: memStorage(), fetch: fetchMock as unknown as typeof fetch });
  api.setStaff(STAFF);
  return { api, calls };
}

describe('sales: filter', () => {
  it('turns days into Vietnam-time instants, the end day included', () => {
    expect(vnDayStart('2026-12-04')).toBe('2026-12-04T00:00:00+07:00');
    expect(vnDayStart('2026-12-31', 1)).toBe('2027-01-01T00:00:00+07:00');
    expect(vnDayStart('2026-02-31')).toBeNull();
    expect(vnDayStart('04/12/2026')).toBeNull();
    const q = new URLSearchParams(salesPath(filter({ from: '2026-12-01', to: '2026-12-04' })).split('?')[1]);
    expect(q.get('from')).toBe('2026-12-01T00:00:00+07:00');
    expect(q.get('to')).toBe('2026-12-05T00:00:00+07:00');
  });

  it('builds the three paths from the same filter', () => {
    expect(salesPath(filter())).toBe('/v1/admin/sales');
    expect(salesSummaryPath(filter())).toBe('/v1/admin/sales/summary');
    expect(salesCsvPath(filter())).toBe('/v1/admin/sales/export.csv');
    const f = filter({ eventId: EVENT, showId: SHOW, provider: 'VNPAY', status: 'PAID', q: ' an@example.com ' });
    const qs = `?eventId=${EVENT}&showId=${SHOW}&provider=VNPAY&status=PAID&q=an%40example.com`;
    expect(salesPath(f)).toBe(`/v1/admin/sales${qs}`);
    expect(salesSummaryPath(f)).toBe(`/v1/admin/sales/summary${qs}`);
    expect(salesCsvPath(f)).toBe(`/v1/admin/sales/export.csv${qs}`);
    expect(salesPath(f, 'abc')).toBe(`/v1/admin/sales${qs}&cursor=abc`);
  });

  it('reads the hash, dropping what it does not understand, and writes it back', () => {
    const f = salesFilterFromParams(new URLSearchParams(`eventId=${EVENT.toUpperCase()}&showId=nope&provider=PAYPAL&status=REFUNDED&from=2026-12-01&to=x&q=+DT1234+`));
    expect(f).toEqual(filter({ eventId: EVENT, status: 'REFUNDED', from: '2026-12-01', q: 'DT1234' }));
    expect(salesHash(f)).toBe(`#/sales?eventId=${EVENT}&status=REFUNDED&from=2026-12-01&q=DT1234`);
  });

  it('shows the last 30 days (Vietnam time) when the hash names no dates; range=all lifts it', () => {
    const now = new Date('2026-12-04T18:30:00Z'); // 01:30 on 5 December in Vietnam
    expect(vnDaysAgo(now, 30)).toBe('2026-11-06');
    expect(vnDaysAgo(now, 1)).toBe('2026-12-05');
    expect(salesFilterFromParams(new URLSearchParams(''), now)).toEqual(filter({ from: '2026-11-06', defaultRange: true }));
    expect(salesFilterFromParams(new URLSearchParams(`eventId=${EVENT}`), now)).toEqual(filter({ eventId: EVENT, from: '2026-11-06', defaultRange: true }));
    // the default is not written to the hash, so it is still the default when read back
    expect(salesHash(filter({ from: '2026-11-06', defaultRange: true }))).toBe('#/sales');
    expect(salesHash(filter({ from: '2026-11-06', defaultRange: true, q: 'DT1' }))).toBe('#/sales?q=DT1');
    // dates in the hash are kept as they are; clearing both in the form writes range=all, which stays unbounded
    expect(salesFilterFromParams(new URLSearchParams('to=2026-12-01'), now)).toEqual(filter({ to: '2026-12-01' }));
    expect(salesHash(filter())).toBe('#/sales?range=all');
    expect(salesHash(filter({ eventId: EVENT }))).toBe(`#/sales?eventId=${EVENT}&range=all`);
    expect(salesFilterFromParams(new URLSearchParams('range=all'), now)).toEqual(filter());
    expect(salesFilterFromParams(new URLSearchParams(salesHash(filter({ from: '2026-11-06' })).split('?')[1]), now)).toEqual(filter({ from: '2026-11-06' }));
  });

  it('N3: a search with only the default period is sent without dates; chosen dates are sent', () => {
    const now = new Date('2026-12-04T05:00:00Z');
    const dflt = salesFilterFromParams(new URLSearchParams('q=DT261001OLDCODE'), now);
    expect(dflt.defaultRange).toBe(true);
    expect(dflt.from).toBe('2026-11-05'); // still shown in the form
    expect(salesPath(dflt)).toBe('/v1/admin/sales?q=DT261001OLDCODE');
    expect(salesSummaryPath(dflt)).toBe('/v1/admin/sales/summary?q=DT261001OLDCODE');
    expect(salesCsvPath(dflt)).toBe('/v1/admin/sales/export.csv?q=DT261001OLDCODE');
    // no search: the default period limits the report
    expect(salesPath(salesFilterFromParams(new URLSearchParams(''), now))).toBe('/v1/admin/sales?from=2026-11-05T00%3A00%3A00%2B07%3A00');
    // dates in the URL are the user's: respected with q
    const chosen = salesFilterFromParams(new URLSearchParams('q=DT261001OLDCODE&from=2026-11-05'), now);
    expect(chosen.defaultRange).toBeUndefined();
    expect(salesPath(chosen)).toBe('/v1/admin/sales?from=2026-11-05T00%3A00%3A00%2B07%3A00&q=DT261001OLDCODE');
  });

  it('says what the dates filter: payment time, or creation time for an unpaid status', () => {
    expect(salesDateHint('')).toContain('theo lúc thanh toán');
    expect(salesDateHint('REFUNDED')).toContain('theo lúc thanh toán');
    expect(salesDateHint('EXPIRED')).toContain('theo lúc tạo đơn');
    expect(salesDateHint('EXPIRED')).not.toContain('theo lúc thanh toán');
    expect(salesDateHint('')).toContain('30 ngày gần nhất');
  });

  it('names a problem before asking the api', () => {
    expect(salesFilterProblem(filter())).toBeNull();
    expect(salesFilterProblem(filter({ status: 'EXPIRED' }))).toContain('Chọn một sự kiện');
    expect(salesFilterProblem(filter({ status: 'EXPIRED', eventId: EVENT }))).toBeNull();
    expect(salesFilterProblem(filter({ from: '2026-12-05', to: '2026-12-04' }))).toContain('Đến ngày');
    expect(salesFilterProblem(filter({ q: 'ab' }))).toContain('ít nhất 3 ký tự');
  });

  it('labels a gateway with its method only when they differ', () => {
    expect(providerLabel('VNPAY', 'VNPAY')).toBe('VNPay');
    expect(providerLabel('MOMO', 'MOMO_WALLET')).toBe('MoMo · MOMO_WALLET');
    expect(providerLabel(null, null)).toBe('Không qua cổng');
  });

  it('explains the report errors in Vietnamese', () => {
    expect(errorMessage(new ApiError(422, 'EXPORT_TOO_LARGE', { maxRows: 50000 }))).toContain('50.000');
    expect(errorMessage(new ApiError(503, 'REPORT_TIMEOUT'))).toContain('thu hẹp bộ lọc');
  });
});

describe('sales: filter form', () => {
  const events = [{ id: EVENT, title: 'Đêm nhạc' }];
  const shows = [{ id: SHOW, name: null, startsAt: '2026-12-20T12:30:00Z' }];
  const set = (form: HTMLFormElement, name: string, value: string) => { (form.elements.namedItem(name) as HTMLInputElement).value = value; };

  it('shows the current filter and submits what is typed', () => {
    const onSubmit = vi.fn();
    const form = salesFilterForm(filter({ eventId: EVENT, showId: SHOW, provider: 'MOMO' }), { events, shows, onSubmit });
    expect((form.elements.namedItem('eventId') as HTMLSelectElement).value).toBe(EVENT);
    expect((form.elements.namedItem('showId') as HTMLSelectElement).selectedOptions[0]!.textContent).toBe('Suất 1 · 19:30 · 20/12/2026');
    expect((form.elements.namedItem('provider') as HTMLSelectElement).value).toBe('MOMO');
    expect([...form.querySelectorAll('.field-label')].map((x) => x.textContent)).toEqual(
      ['Sự kiện', 'Suất diễn', 'Cổng thanh toán', 'Trạng thái', 'Từ ngày', 'Đến ngày', 'Tìm']);
    set(form, 'status', 'REFUNDED');
    set(form, 'from', '2026-12-01');
    set(form, 'to', '2026-12-04');
    set(form, 'q', '  0912345678 ');
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(onSubmit).toHaveBeenCalledWith({ eventId: EVENT, showId: SHOW, provider: 'MOMO', status: 'REFUNDED', from: '2026-12-01', to: '2026-12-04', q: '0912345678' });
  });

  it('another event submits at once, without the show of the previous one', () => {
    const onSubmit = vi.fn();
    const form = salesFilterForm(filter({ eventId: EVENT, showId: SHOW }), { events, shows, onSubmit });
    set(form, 'eventId', '');
    form.querySelector('[name="eventId"]')!.dispatchEvent(new Event('change'));
    expect(onSubmit).toHaveBeenCalledWith(filter());
  });

  it('N3: the default period left alone stays the default on submit; a changed date is a choice', () => {
    const onSubmit = vi.fn();
    const dflt = filter({ from: '2026-11-05', defaultRange: true });
    const form = salesFilterForm(dflt, { events, shows: [], onSubmit });
    expect((form.elements.namedItem('from') as HTMLInputElement).value).toBe('2026-11-05');
    set(form, 'q', 'DT261001OLDCODE');
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    const sent = onSubmit.mock.calls[0]![0];
    expect(sent).toEqual(filter({ from: '2026-11-05', q: 'DT261001OLDCODE', defaultRange: true }));
    expect(salesHash(sent)).toBe('#/sales?q=DT261001OLDCODE');
    set(form, 'from', '2026-10-01');
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(onSubmit.mock.calls[1]![0]).toEqual(filter({ from: '2026-10-01', q: 'DT261001OLDCODE' }));
    expect(salesHash(onSubmit.mock.calls[1]![0])).toBe('#/sales?from=2026-10-01&q=DT261001OLDCODE');
    set(form, 'from', '');
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(salesHash(onSubmit.mock.calls[2]![0])).toBe('#/sales?q=DT261001OLDCODE&range=all');
  });

  it('the date hint follows the chosen status', () => {
    const form = salesFilterForm(filter({ eventId: EVENT }), { events, shows, onSubmit: vi.fn() });
    const hint = form.querySelector('[data-fact="date-hint"]')!;
    expect(hint.textContent).toContain('theo lúc thanh toán');
    set(form, 'status', 'PENDING_PAYMENT');
    form.querySelector('[name="status"]')!.dispatchEvent(new Event('change'));
    expect(hint.textContent).toContain('theo lúc tạo đơn');
    expect(salesFilterForm(filter({ eventId: EVENT, status: 'CANCELLED' }), { events, shows, onSubmit: vi.fn() })
      .querySelector('[data-fact="date-hint"]')!.textContent).toContain('theo lúc tạo đơn');
  });

  it('keeps an event or show it could not load as an option', () => {
    const form = salesFilterForm(filter({ eventId: EVENT, showId: SHOW }), { events: [], shows: [], onSubmit: vi.fn() });
    expect((form.elements.namedItem('eventId') as HTMLSelectElement).value).toBe(EVENT);
    expect((form.elements.namedItem('showId') as HTMLSelectElement).value).toBe(SHOW);
  });
});

describe('sales: summary', () => {
  it('shows the totals and the two breakdowns, money in VND', () => {
    const v = summaryView(summary);
    const total = (k: string) => vnd(v.querySelector(`[data-total="${k}"] strong`));
    expect(total('paidOrders')).toBe('3');
    expect(total('ticketsSold')).toBe('5');
    expect(total('grossAmount')).toBe('2.810.000 ₫');
    expect(total('paymentFeeAmount')).toBe('10.000 ₫');
    expect(total('refundedAmount')).toBe('500.000 ₫');
    expect(total('netAmount')).toBe('2.310.000 ₫');
    expect([...v.querySelectorAll('.tile-label')].map((x) => x.textContent)).toEqual(
      ['Đơn đã thanh toán', 'Vé đã bán', 'Tổng thu', 'Phí thanh toán (khách trả)', 'Đã hoàn (của các đơn thanh toán trong kỳ)',
        'Hoàn tiền trong kỳ (theo ngày hoàn)', 'Doanh thu sau hoàn']);
    // refunds by their own date are a figure of their own, not the per-order one
    expect(total('refundsInPeriod')).toBe('700.000 ₫');
    expect(v.querySelector('[data-total="refundsInPeriod"]')!.textContent).toContain('2 lần hoàn xong');
    expect(v.querySelector('[data-total="providerFeeEstimateAmount"]')).toBeNull(); // 0: not shown
    expect(v.querySelector('[data-other-payments]')).toBeNull(); // nothing outside the orders: no section
    expect([...v.querySelectorAll('[data-by="payment"] th')].map((x) => x.textContent)).toContain('Giao dịch ghi nhận cho đơn');
    expect(v.querySelector('[data-total="ticketsSold"]')!.textContent).toContain('1 vé đã hoàn');
    const pay = v.querySelectorAll('[data-by="payment"] tbody tr');
    expect(pay).toHaveLength(2);
    expect(vnd(pay[0]!)).toContain('MoMo · MOMO_WALLET');
    expect(vnd(pay[1]!)).toContain('1.810.000 ₫');
    const type = v.querySelector('[data-by="ticket-type"] tbody tr')!;
    expect(vnd(type)).toContain('Thường');
    expect(vnd(type)).toContain('1.500.000 ₫');
    expect(v.querySelector('[data-fact="gateway-mismatch"]')).toBeNull();
  });

  it('shows the gateway fee estimate and the open refunds only when there are some', () => {
    const v = summaryView({ ...summary, totals: { ...summary.totals, providerFeeEstimateAmount: 30910 },
      refundsInPeriod: { completed: { count: 1, amount: 100000 }, open: { count: 2, amount: 190000 } } });
    expect(vnd(v.querySelector('[data-total="providerFeeEstimateAmount"] strong'))).toBe('30.910 ₫');
    expect(v.querySelector('[data-total="providerFeeEstimateAmount"] .tile-label')!.textContent).toBe('Phí cổng (ước tính)');
    expect(vnd(v.querySelector('[data-total="refundsInPeriod"]'))).toContain('Còn 2 lần chưa xong (190.000 ₫)');
  });

  it('lists the money taken outside the orders and adds it up to what the gateway collected', () => {
    const momo = { ...NO_OTHER, attempts: 1, amount: 100000, refundsCompleted: 1, refundsCompletedAmount: 100000 };
    const vnpay = { ...NO_OTHER, attempts: 1, amount: 100000, mismatchAttempts: 1, mismatchReceivedAmount: 90000, refundsOpen: 2, refundsOpenAmount: 190000 };
    const v = summaryView({ ...summary, gatewayCollectedAmount: 3100000,
      otherPayments: { byProvider: [{ provider: 'MOMO', ...momo }, { provider: 'VNPAY', ...vnpay }],
        totals: { ...NO_OTHER, attempts: 2, amount: 200000, mismatchAttempts: 1, mismatchReceivedAmount: 90000, refundsCompleted: 1,
          refundsCompletedAmount: 100000, refundsOpen: 2, refundsOpenAmount: 190000 } } });
    const sec = v.querySelector('[data-other-payments]')!;
    expect(sec.querySelector('h3')!.textContent).toBe('Giao dịch ngoài đơn (trả trùng / trả muộn)');
    const rows = sec.querySelectorAll('tbody tr');
    expect(rows).toHaveLength(2);
    expect(vnd(rows[0]!)).toContain('MoMo');
    expect(vnd(rows[0]!)).toContain('100.000 ₫ (1)');
    expect(vnd(rows[1]!)).toContain('190.000 ₫ (2)');
    expect(vnd(sec.querySelector('[data-fact="gateway-collected"]'))).toBe(
      'Tổng cổng đã thu = thu theo đơn + giao dịch ngoài đơn: 3.100.000 ₫ = 2.810.000 ₫ + 290.000 ₫');
  });

  it('N4: a group without a paid order is not a payment row, and the tile counts paid orders', () => {
    // q found one paid order and one never-paid order (a late payment): the api groups the second under no gateway
    const none = { provider: null, method: null, orders: 1, paidOrders: 0, ticketsSold: 0, ticketsRefunded: 0, grossAmount: 0, gatewayAmount: 0,
      paymentFeeAmount: 0, providerFeeEstimateAmount: 0, refundedAmount: 0, netAmount: 0 };
    const v = summaryView({ ...summary, totals: { ...summary.totals, orders: 4 }, byPayment: [...summary.byPayment, none] });
    expect(v.querySelectorAll('[data-by="payment"] tbody tr')).toHaveLength(2);
    expect(v.querySelector('[data-by="payment"]')!.textContent).not.toContain('Không qua cổng');
    const tileText = v.querySelector('[data-total="paidOrders"]')!.textContent!;
    expect(tileText).toContain('3');
    expect(tileText).not.toContain('đơn khớp bộ lọc');
    // a paid order without a gateway attempt is still a row
    const offline = summaryView({ ...summary, byPayment: [{ ...none, paidOrders: 1, grossAmount: 100000, netAmount: 100000 }] });
    expect(offline.querySelector('[data-by="payment"] tbody tr')!.textContent).toContain('Không qua cổng');
    // only never-paid orders: no payment table, and the tile says so
    const unpaid = summaryView({ ...summary, totals: { ...summary.totals, orders: 2, paidOrders: 0 }, byPayment: [{ ...none, orders: 2 }] });
    expect(unpaid.querySelector('[data-by="payment"]')).toBeNull();
    expect(unpaid.querySelector('[data-total="paidOrders"]')!.textContent).toContain('2 đơn khớp bộ lọc, chưa đơn nào thanh toán.');
  });

  it('N6: the refunds of the period say they include the payments outside the orders', () => {
    expect(summaryView(summary).querySelector('[data-total="refundsInPeriod"]')!.textContent).toContain('gồm cả hoàn tiền của giao dịch ngoài đơn');
  });

  it('warns when the gateway amount differs from the orders total', () => {
    const v = summaryView({ ...summary, totals: { ...summary.totals, gatewayAmount: 2800000 } });
    expect(vnd(v.querySelector('[data-fact="gateway-mismatch"]'))).toContain('2.800.000 ₫');
  });
});

describe('sales: view', () => {
  const answers = (list: (path: string) => unknown) => (path: string) =>
    path.startsWith('/v1/admin/sales/summary') ? json(200, summary) : json(200, list(path));

  it('paints loading first, then the summary and one row per ticket (text, never html)', async () => {
    const { api, calls } = fakeApi(answers(() => ({ items: [row()], nextCursor: null })));
    const v = salesView(api, filter({ eventId: EVENT }));
    expect(v.el.querySelectorAll('[data-state="loading"]')).toHaveLength(2);
    await v.ready;
    expect(calls.map((c) => c.path).sort()).toEqual([`/v1/admin/sales/summary?eventId=${EVENT}`, `/v1/admin/sales?eventId=${EVENT}`]);
    expect(v.el.querySelector('[data-state="loading"]')).toBeNull();
    expect(v.el.querySelector('[data-sales-summary]')).not.toBeNull();
    expect([...v.el.querySelectorAll('[data-sales] th')].map((x) => x.textContent)).toEqual(['Thời gian thanh toán', 'Mã đơn', 'Người mua',
      'Sự kiện / suất', 'Loại vé / ghế', 'Đơn giá', 'Cổng · phương thức', 'Mã giao dịch cổng', 'Trạng thái']);
    const tr = v.el.querySelector('[data-sales] tbody tr')!;
    const cells = [...tr.querySelectorAll('td')].map((td) => vnd(td));
    expect(cells[0]).toBe('10:00 · 04/12/2026'); // Asia/Ho_Chi_Minh
    expect(tr.querySelector('td:nth-child(2) code')!.textContent).toBe('DT261204TFFZQK');
    // GO-API-131: the order's event trace, by order id
    expect(tr.querySelector('a[data-link="trace"]')!.getAttribute('href')).toBe('#/trace?kind=orderId&q=dddddddd-dddd-4ddd-8ddd-dddddddddddd');
    expect(cells[2]).toContain('Nguyễn An');
    expect(cells[2]).toContain('an@example.com');
    expect(cells[2]).toContain('+84912345678');
    expect(cells[3]).toContain('Đêm nhạc <b>Mùa Thu</b>');
    expect(tr.querySelector('b')).toBeNull();
    expect(cells[3]).toContain('Suất tối · 19:30 · 20/12/2026');
    expect(cells[4]).toBe('VIPGhế A-12');
    expect(cells[5]).toBe('480.000 ₫');
    expect(cells[6]).toBe('VNPay');
    expect(cells[7]).toContain('15758914');
    expect(cells[8]).toBe('Đã thanh toán');
    expect(v.el.querySelector('[data-act="more"]')).toBeNull();
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toBe('Đã hiện hết: 1 vé.');
  });

  it('marks a row found through an attempt that is not the order\'s payment', async () => {
    const other = row({ matchedAttempt: { provider: 'MOMO', providerRef: 'REF2', providerTxnId: 'DUP-TXN', status: 'SUCCEEDED', amount: 480000, isPaidAttempt: false } });
    const { api } = fakeApi(answers(() => ({ items: [other, row({ itemId: '22222222-2222-4222-8222-222222222222' })], nextCursor: null })));
    const v = salesView(api, filter({ q: 'DUP-TXN' }));
    await v.ready;
    const trs = v.el.querySelectorAll('[data-sales] tbody tr');
    const note = trs[0]!.querySelector('[data-fact="matched-attempt"]')!;
    expect(vnd(note)).toContain('Mã tìm thấy thuộc giao dịch khác của đơn (trả trùng/trả muộn)');
    expect(vnd(note)).toContain('MoMo DUP-TXN · 480.000 ₫ · đã thu tiền');
    expect(trs[0]!.textContent).toContain('15758914'); // the order's own transaction stays the row's
    expect(trs[1]!.querySelector('[data-fact="matched-attempt"]')).toBeNull();
  });

  it('"Tải thêm" appends the next page with the cursor', async () => {
    const second = row({ itemId: '11111111-1111-4111-8111-111111111111', orderCode: 'DT2', orderStatus: 'PARTIALLY_REFUNDED', itemStatus: 'REFUNDED', refundedAmount: 480000 });
    const { api, calls } = fakeApi(answers((p) => p.includes('cursor=CUR1') ? { items: [second], nextCursor: null } : { items: [row()], nextCursor: 'CUR1' }));
    const v = salesView(api, filter());
    await v.ready;
    const more = v.el.querySelector<HTMLButtonElement>('[data-act="more"]')!;
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toBe('Đang hiện 1 vé.');
    more.click();
    await vi.waitFor(() => expect(v.el.querySelectorAll('[data-sales] tbody tr')).toHaveLength(2));
    expect(calls.at(-1)!.path).toBe('/v1/admin/sales?cursor=CUR1');
    const last = v.el.querySelectorAll('[data-sales] tbody tr')[1]!;
    expect(last.textContent).toContain('Hoàn một phần');
    expect(last.textContent).toContain('Vé đã hoàn');
    expect(v.el.querySelector('[data-act="more"]')).toBeNull();
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toBe('Đã hiện hết: 2 vé.');
  });

  it('says so when nothing matches', async () => {
    const { api } = fakeApi(answers(() => ({ items: [], nextCursor: null })));
    const v = salesView(api, filter({ q: 'DT000000' }));
    await v.ready;
    expect(v.el.querySelector('[data-state="empty"]')!.textContent).toBe('Không có vé nào khớp bộ lọc.');
    expect(v.el.querySelector('[data-sales]')).toBeNull();
  });

  it('N3: a search with the default period says it looks at all time, and asks the api without dates', async () => {
    const { api, calls } = fakeApi(answers(() => ({ items: [row()], nextCursor: null })));
    const v = salesView(api, filter({ q: 'DT261001OLDCODE', from: '2026-11-05', defaultRange: true }));
    await v.ready;
    expect(calls.map((c) => c.path).sort()).toEqual(['/v1/admin/sales/summary?q=DT261001OLDCODE', '/v1/admin/sales?q=DT261001OLDCODE']);
    expect(v.el.querySelector('[data-fact="all-time-search"]')!.textContent).toContain('Đang tìm trong mọi thời gian');
    // without a search the default period applies and nothing is said
    const plain = salesView(fakeApi(answers(() => ({ items: [], nextCursor: null }))).api, filter({ from: '2026-11-05', defaultRange: true }));
    await plain.ready;
    expect(plain.el.querySelector('[data-fact="all-time-search"]')).toBeNull();
    expect(plain.el.querySelector('[data-fact="try-without-dates"]')).toBeNull();
  });

  it('N3: an empty search inside chosen dates suggests dropping them', async () => {
    const { api, calls } = fakeApi(answers(() => ({ items: [], nextCursor: null })));
    const v = salesView(api, filter({ q: 'DT261001OLDCODE', from: '2026-11-05' }));
    await v.ready;
    expect(calls.some((c) => c.path === '/v1/admin/sales?from=2026-11-05T00%3A00%3A00%2B07%3A00&q=DT261001OLDCODE')).toBe(true);
    expect(v.el.querySelector('[data-state="empty"]')!.textContent).toBe('Không có vé nào khớp bộ lọc. Không thấy? Thử bỏ khoảng ngày.');
    expect(v.el.querySelector('[data-fact="all-time-search"]')).toBeNull();
    // an empty all-time search has no dates to drop
    const all = salesView(fakeApi(answers(() => ({ items: [], nextCursor: null }))).api, filter({ q: 'DT261001OLDCODE', from: '2026-11-05', defaultRange: true }));
    await all.ready;
    expect(all.el.querySelector('[data-state="empty"]')!.textContent).toBe('Không có vé nào khớp bộ lọc.');
  });

  it('shows the error with "Thử lại", which loads again', async () => {
    let fail = true;
    const { api } = fakeApi((path) => {
      if (path.startsWith('/v1/admin/sales/summary')) return json(200, summary);
      return fail ? json(503, { error: { code: 'REPORT_TIMEOUT', message: 'x', details: {} } }) : json(200, { items: [row()], nextCursor: null });
    });
    const v = salesView(api, filter());
    await v.ready;
    const err = v.el.querySelector('[data-state="error"]')!;
    expect(err.textContent).toContain('thu hẹp bộ lọc');
    expect(v.el.querySelector('[data-sales-summary]')).not.toBeNull(); // the summary answered: it stays
    fail = false;
    err.querySelector<HTMLButtonElement>('[data-act="retry"]')!.click();
    await vi.waitFor(() => expect(v.el.querySelectorAll('[data-sales] tbody tr')).toHaveLength(1));
    expect(v.el.querySelector('[data-state="error"]')).toBeNull();
  });

  it('signs out on UNAUTHENTICATED', async () => {
    const { api } = fakeApi(() => json(401, { error: { code: 'UNAUTHENTICATED', message: 'x', details: {} } }));
    const onUnauthenticated = vi.fn();
    await salesView(api, filter(), { onUnauthenticated }).ready;
    expect(onUnauthenticated).toHaveBeenCalled();
  });

  it('does not ask the api for a filter it would refuse', async () => {
    const { api, calls } = fakeApi(() => json(200, {}));
    const v = salesView(api, filter({ status: 'EXPIRED' }));
    await v.ready;
    expect(calls).toHaveLength(0);
    expect(v.el.querySelector('[data-state="invalid"]')!.textContent).toContain('Chọn một sự kiện');
  });

  it('"Tải CSV" fetches the export with the staff header and saves the blob', async () => {
    const csv = '﻿paid_at,order_code\n';
    const { api, calls } = fakeApi((path) => path.startsWith('/v1/admin/sales/export.csv')
      ? new Response(csv, { status: 200, headers: { 'content-type': 'text/csv; charset=utf-8' } })
      : path.startsWith('/v1/admin/sales/summary') ? json(200, summary) : json(200, { items: [row()], nextCursor: null }));
    const save = vi.fn();
    const v = salesView(api, filter({ eventId: EVENT, from: '2026-12-01' }), { save, now: () => new Date('2026-12-04T05:00:00Z') });
    await v.ready;
    const btn = v.el.querySelector<HTMLButtonElement>('[data-act="csv"]')!;
    expect(btn.textContent).toBe('Tải CSV');
    btn.click();
    expect(btn.disabled).toBe(true);
    await vi.waitFor(() => expect(save).toHaveBeenCalled());
    const call = calls.find((c) => c.path.startsWith('/v1/admin/sales/export.csv'))!;
    expect(call.path).toBe(`/v1/admin/sales/export.csv?eventId=${EVENT}&from=2026-12-01T00%3A00%3A00%2B07%3A00`);
    expect(call.headers['x-dev-staff']).toBe(STAFF);
    expect(save.mock.calls[0]![0]).toBe('doi-soat-ban-ve-20261204.csv');
    expect(save.mock.calls[0]![1]).toBeInstanceOf(Blob);
    await vi.waitFor(() => expect(btn.disabled).toBe(false));
  });

  it('shows why an export was refused, and saves nothing', async () => {
    const { api } = fakeApi((path) => path.startsWith('/v1/admin/sales/export.csv')
      ? json(422, { error: { code: 'EXPORT_TOO_LARGE', message: 'x', details: { maxRows: 50000 } } })
      : path.startsWith('/v1/admin/sales/summary') ? json(200, summary) : json(200, { items: [], nextCursor: null }));
    const save = vi.fn();
    const v = salesView(api, filter(), { save });
    await v.ready;
    const btn = v.el.querySelector<HTMLButtonElement>('[data-act="csv"]')!;
    btn.click();
    await vi.waitFor(() => expect(btn.disabled).toBe(false));
    expect(save).not.toHaveBeenCalled();
    expect(v.el.querySelector('.err-text')!.textContent).toContain('50.000');
  });
});
