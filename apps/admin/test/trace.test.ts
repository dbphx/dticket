// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { emailsTable } from '../src/emails.js';
import { riskFlagsView } from '../src/risk.js';
import {
  EMPTY_TRACE_FILTER, TRACE_LIMIT, type TraceFilter, type TraceItem, type TraceResponse, describeItem, detectKind, eventLabel, formatMs, formatVnInstant,
  isFailure, limitRuleLabel, payloadText, sourceOf, traceFilterFromParams, traceFilterProblem, traceForm, traceHash, tracePath, traceView,
} from '../src/trace.js';

function memStorage(): Storage {
  const m = new Map<string, string>();
  return {
    get length() { return m.size; }, clear: () => m.clear(), getItem: (k) => m.get(k) ?? null, key: (i) => [...m.keys()][i] ?? null,
    removeItem: (k) => { m.delete(k); }, setItem: (k, v) => { m.set(k, v); },
  };
}
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
const ORDER = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const CUSTOMER = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';
const filter = (f: Partial<TraceFilter> = {}): TraceFilter => ({ ...EMPTY_TRACE_FILTER, ...f });

const item = (over: Partial<TraceItem> = {}): TraceItem => ({
  ts: '2026-12-04T03:02:03.123Z', source: 'domain', service: 'commerce', type: 'order.created', topic: 'dticket.commerce.order.v1', partition: 1,
  offset: 10, status: '', errorCode: '', durationMs: 0, requestId: '', orderId: ORDER, orderCode: '', customerId: CUSTOMER, attemptId: '',
  provider: '', providerTxnId: '', providerRef: '', admissionJti: '', queueId: '', eventId: '', showId: '', seatId: '', ticketId: '', ip: '',
  deviceHash: '', payload: { orderId: ORDER }, ...over,
});
const answer = (items: TraceItem[], over: Partial<TraceResponse> = {}): TraceResponse => ({
  items, truncated: false, from: '2026-11-04T03:00:00Z', to: '2026-12-04T03:00:00Z',
  links: { orderIds: [ORDER], orderCodes: ['DT261204TFFZQK'], customerIds: [CUSTOMER], attemptIds: [], ticketIds: [] }, ...over,
});

function fakeApi(respond: (path: string) => Response | Promise<Response>) {
  const calls: string[] = [];
  const api = new AdminApi({ storage: memStorage(), fetch: (async (path: string) => { calls.push(path); return respond(path); }) as unknown as typeof fetch });
  return { api, calls };
}

describe('trace: the filter', () => {
  it('detects the kind of an identifier', () => {
    expect(detectKind('DT261204TFFZQK')).toBe('orderCode');
    expect(detectKind(' dt261204tffzqk ')).toBe('orderCode');
    expect(detectKind(ORDER)).toBe('id'); // a bare UUID: order, customer, ticket or attempt
    expect(detectKind(ORDER.toUpperCase())).toBe('id');
    expect(detectKind('203.0.113.9')).toBe('ip');
    expect(detectKind('2001:db8::1')).toBe('ip');
    expect(detectKind('15758914')).toBe('txn');
    expect(detectKind('XU644RTYWRMS')).toBe('txn');
  });

  it('reads and writes the hash', () => {
    expect(traceHash({})).toBe('#/trace');
    expect(traceHash({ kind: 'auto', q: 'DT261204TFFZQK' })).toBe('#/trace?q=DT261204TFFZQK');
    expect(traceHash({ kind: 'orderId', q: ORDER })).toBe(`#/trace?kind=orderId&q=${ORDER}`);
    const f = traceFilterFromParams(new URLSearchParams(`kind=customerId&q=${CUSTOMER}&from=2026-12-01&to=2026-02-31`));
    expect(f).toEqual({ kind: 'customerId', q: CUSTOMER, from: '2026-12-01', to: '' }); // a day that does not exist is dropped
    expect(traceFilterFromParams(new URLSearchParams('kind=nope&q=x')).kind).toBe('auto');
  });

  it('builds the api path: the detected kind, the code in upper case, the days as Vietnam instants', () => {
    expect(tracePath(filter({ q: 'dt261204tffzqk' }))).toBe(`/v1/admin/trace?orderCode=DT261204TFFZQK&limit=${TRACE_LIMIT}`);
    expect(tracePath(filter({ q: ORDER }))).toBe(`/v1/admin/trace?id=${ORDER}&limit=${TRACE_LIMIT}`);
    expect(tracePath(filter({ kind: 'orderId', q: ORDER }))).toBe(`/v1/admin/trace?orderId=${ORDER}&limit=${TRACE_LIMIT}`);
    expect(tracePath(filter({ kind: 'customerId', q: CUSTOMER, from: '2026-12-01', to: '2026-12-04' })))
      .toBe(`/v1/admin/trace?customerId=${CUSTOMER}&from=2026-12-01T00%3A00%3A00%2B07%3A00&to=2026-12-05T00%3A00%3A00%2B07%3A00&limit=${TRACE_LIMIT}`);
  });

  it('names what is wrong before anything is sent', () => {
    expect(traceFilterProblem(filter())).toBe(''); // nothing to search yet
    expect(traceFilterProblem(filter({ q: 'DT261204TFFZQK' }))).toBeNull();
    expect(traceFilterProblem(filter({ kind: 'customerId', q: 'abc' }))).toContain('UUID');
    expect(traceFilterProblem(filter({ kind: 'id', q: 'abc' }))).toContain('UUID');
    expect(traceFilterProblem(filter({ kind: 'txn', q: "a' OR 1=1" }))).toContain('chữ, số');
    expect(traceFilterProblem(filter({ q: '203.0.113.9' }))).toContain('Từ ngày');
    expect(traceFilterProblem(filter({ q: '203.0.113.9', from: '2026-12-01' }))).toBeNull();
    expect(traceFilterProblem(filter({ kind: 'deviceHash', q: 'abc123' }))).toContain('Từ ngày');
    expect(traceFilterProblem(filter({ q: ORDER, from: '2026-12-04', to: '2026-12-01' }))).toContain('Đến ngày');
  });

  it('formats an instant in Vietnam time with seconds, and labels event types', () => {
    expect(formatVnInstant('2026-12-04T03:02:03.123Z')).toBe('10:02:03.123 · 04/12/2026');
    expect(formatVnInstant('2026-12-31T17:00:00Z')).toBe('00:00:00.000 · 01/01/2027');
    expect(formatVnInstant('nope')).toBe('—');
    expect(eventLabel('order.paid')).toBe('Đơn đã thanh toán');
    expect(eventLabel('tickets.issued')).toBe('Xuất vé');
    expect(eventLabel('something.new')).toBe('something.new');
    expect(payloadText({ a: 1 })).toBe('{\n  "a": 1\n}');
    expect(payloadText('raw')).toBe('raw');
  });
});

describe('trace: the form', () => {
  it('shows what auto would pick and submits the fields', () => {
    const onSubmit = vi.fn();
    const form = traceForm(filter({ q: 'DT261204TFFZQK' }), onSubmit);
    document.body.replaceChildren(form);
    expect(form.querySelector('[data-fact="detected"]')!.textContent).toBe('Nhận diện: Mã đơn (DT…)');
    const q = form.querySelector<HTMLInputElement>('[name="q"]')!;
    q.value = ORDER;
    q.dispatchEvent(new Event('input'));
    expect(form.querySelector('[data-fact="detected"]')!.textContent).toBe('Nhận diện: UUID bất kỳ (đơn, khách, vé, lần thanh toán)');
    const kind = form.querySelector<HTMLSelectElement>('[name="kind"]')!;
    kind.value = 'customerId';
    kind.dispatchEvent(new Event('change'));
    expect(form.querySelector('[data-fact="detected"]')!.textContent).toBe('');
    form.querySelector<HTMLInputElement>('[name="from"]')!.value = '2026-12-01';
    form.dispatchEvent(new Event('submit', { cancelable: true }));
    expect(onSubmit).toHaveBeenCalledWith({ kind: 'customerId', q: ORDER, from: '2026-12-01', to: '' });
  });
});

describe('trace: the timeline', () => {
  it('asks for nothing without an identifier, and names an invalid one', async () => {
    const { api, calls } = fakeApi(() => json(200, answer([])));
    const idle = traceView(api, filter());
    await idle.ready;
    expect(idle.el.querySelector('[data-state="idle"]')).not.toBeNull();
    const bad = traceView(api, filter({ kind: 'orderId', q: 'abc' }));
    await bad.ready;
    expect(bad.el.querySelector('[data-state="invalid"]')!.textContent).toContain('UUID');
    expect(calls).toEqual([]);
  });

  it('paints "loading", then the events in the order given, with Vietnam time, labels, status and the payload as text', async () => {
    let release!: (r: Response) => void;
    const { api, calls } = fakeApi(() => new Promise<Response>((res) => { release = res; }));
    const v = traceView(api, filter({ q: 'DT261204TFFZQK' }));
    expect(v.el.querySelector('[data-state="loading"]')!.textContent).toContain('Đang tải');
    release(json(200, answer([
      item(),
      item({ ts: '2026-12-04T03:02:05Z', type: 'order.paid', offset: 11, orderCode: 'DT261204TFFZQK', attemptId: 'att-1',
        payload: { snapshot: { buyerEmail: 'a***@example.com', note: '<img src=x onerror=alert(1)>' } } }),
      item({ ts: '2026-12-04T03:02:06Z', service: 'ticketing', type: 'tickets.issued', topic: 'dticket.ticketing.ticket.v1', ticketId: 't-1' }),
      item({ ts: '2026-12-04T03:02:07Z', service: 'notification', type: 'email.sent', topic: 'dticket.notification.email.v1', status: 'SENT' }),
      item({ ts: '2026-12-04T03:02:08Z', type: 'payment.attempt_failed', status: 'FAILED', errorCode: '24' }),
      item({ ts: '2026-12-04T03:02:09Z', type: 'order.something_new', payload: 'not json' }),
    ])));
    await v.ready;
    expect(calls).toEqual([`/v1/admin/trace?orderCode=DT261204TFFZQK&limit=${TRACE_LIMIT}`]);
    const rows = [...v.el.querySelectorAll('tr[data-trace]')];
    expect(rows.map((r) => r.getAttribute('data-type'))).toEqual(['order.created', 'order.paid', 'tickets.issued', 'email.sent', 'payment.attempt_failed', 'order.something_new']);
    expect(rows[0]!.textContent).toContain('10:02:03.123 · 04/12/2026');
    expect(rows[0]!.textContent).toContain('Tạo đơn hàng');
    expect(rows[0]!.textContent).toContain('commerce');
    expect(rows[1]!.textContent).toContain('Đơn đã thanh toán');
    expect(rows[2]!.textContent).toContain('Xuất vé');
    expect(rows[3]!.querySelector('[data-status="SENT"]')!.className).toBe('badge');
    expect(rows[4]!.querySelector('[data-status="FAILED"]')!.className).toContain('badge-cancelled');
    expect(rows[4]!.querySelector('[data-fact="error-code"]')!.textContent).toBe('Mã lỗi: 24');
    expect(rows[5]!.textContent).toContain('order.something_new'); // an unknown type is shown as it is

    // the payload is collapsed, and is text: markup inside it is never parsed
    const detail = rows[1]!.querySelector('details')!;
    expect(detail.open).toBe(false);
    const pre = detail.querySelector('pre[data-payload]')!;
    expect(pre.textContent).toContain('"buyerEmail": "a***@example.com"');
    expect(pre.textContent).toContain('<img src=x onerror=alert(1)>');
    expect(pre.querySelector('img')).toBeNull();
    expect(pre.children.length).toBe(0);
    expect(detail.querySelector('dl')!.textContent).toContain('att-1');
    expect(detail.querySelector('dl')!.textContent).toContain('dticket.commerce.order.v1 / 1 @ 11');
    expect(rows[5]!.querySelector('pre')!.textContent).toBe('not json');

    expect(v.el.querySelector('[data-fact="count"]')!.textContent).toContain('6 sự kiện');
    // what to trace next: the customer (the order itself is what was searched by code, so it is offered too)
    const links = [...v.el.querySelectorAll('[data-fact="links"] a')].map((a) => a.getAttribute('href'));
    expect(links).toEqual([`#/trace?kind=orderId&q=${ORDER}`, `#/trace?kind=customerId&q=${CUSTOMER}`]);
  });

  it('says so when nothing is found, and when the list is cut', async () => {
    const none = traceView(fakeApi(() => json(200, answer([], { links: { orderIds: [], orderCodes: [], customerIds: [], attemptIds: [], ticketIds: [] } }))).api, filter({ q: ORDER }));
    await none.ready;
    expect(none.el.querySelector('[data-state="empty"]')!.textContent).toContain('Không có sự kiện nào');
    expect(none.el.querySelector('table')).toBeNull();
    const cut = traceView(fakeApi(() => json(200, answer([item()], { truncated: true }))).api, filter({ kind: 'orderId', q: ORDER }));
    await cut.ready;
    expect(cut.el.querySelector('[data-fact="count"]')!.textContent).toContain('Chỉ hiện 1 sự kiện đầu tiên');
    // searched by the order id: the same order is not offered again
    expect([...cut.el.querySelectorAll('[data-fact="links"] a')].map((a) => a.getAttribute('data-link'))).toEqual(['customerId']);
    expect(cut.el.querySelector('[data-fact="matched"]')).toBeNull();
  });

  it('a bare UUID is looked up as any id, and the page says what it matched', async () => {
    const { api, calls } = fakeApi(() => json(200, answer([item()], { matched: ['customerId'] })));
    const v = traceView(api, filter({ q: CUSTOMER }));
    await v.ready;
    expect(calls).toEqual([`/v1/admin/trace?id=${CUSTOMER}&limit=${TRACE_LIMIT}`]);
    expect(v.el.querySelector('[data-fact="matched"]')!.textContent).toBe('Mã này khớp theo: ID khách hàng.');
    // the id itself is not offered again, whatever it was
    expect([...v.el.querySelectorAll('[data-fact="links"] a')].map((a) => a.getAttribute('href'))).toEqual([`#/trace?kind=orderId&q=${ORDER}`]);
    const both = traceView(fakeApi(() => json(200, answer([item()], { matched: ['orderId', 'ticketId'] }))).api, filter({ kind: 'id', q: ORDER }));
    await both.ready;
    expect(both.el.querySelector('[data-fact="matched"]')!.textContent).toBe('Mã này khớp theo: ID đơn hàng, ID vé.');
  });

  it('shows the store being down with "Thử lại", which loads again; 401 goes to the login', async () => {
    let n = 0;
    const { api, calls } = fakeApi(() => (++n === 1
      ? json(503, { error: { code: 'EVENTLOG_UNAVAILABLE', message: 'x', details: {} } })
      : json(200, answer([item()]))));
    const v = traceView(api, filter({ q: ORDER }));
    await v.ready;
    const err = v.el.querySelector('[data-state="error"]')!;
    expect(err.textContent).toContain('Kho nhật ký sự kiện đang không truy cập được');
    expect(err.textContent).toContain('Việc bán vé không bị ảnh hưởng');
    err.querySelector<HTMLButtonElement>('[data-act="retry"]')!.click();
    await vi.waitFor(() => expect(v.el.querySelector('tr[data-trace]')).not.toBeNull());
    expect(calls).toHaveLength(2);

    const onUnauthenticated = vi.fn();
    const out = traceView(fakeApi(() => json(401, { error: { code: 'UNAUTHENTICATED', message: 'x', details: {} } })).api, filter({ q: ORDER }), { onUnauthenticated });
    await out.ready;
    expect(onUnauthenticated).toHaveBeenCalled();
  });
});

describe('trace: the audit records (http, gateway, limit)', () => {
  const AUDIT = { topic: 'dticket.log.audit.v1', orderCode: '' };
  const http = (over: Partial<TraceItem> = {}) => item({ ...AUDIT, source: 'http', type: 'POST /v1/me/orders', status: '201', durationMs: 34,
    requestId: 'commerce-1/AbCdEf-000042', ip: '203.0.113.9', deviceHash: 'dev-1', payload: { kind: 'http', method: 'POST', route: '/v1/me/orders' }, ...over });
  const gateway = (over: Partial<TraceItem> = {}) => item({ ...AUDIT, source: 'gateway', type: 'vnpay.ipn', status: 'APPLIED', errorCode: '00', durationMs: 40,
    provider: 'VNPAY', providerRef: 'DT1-1', providerTxnId: '14012345', attemptId: 'att-1',
    payload: { kind: 'gateway', operation: 'ipn', signatureValid: true, request: { vnp_TxnRef: 'DT1-1' } }, ...over });
  const limit = (over: Partial<TraceItem> = {}) => item({ ...AUDIT, source: 'limit', service: 'queue-http', type: 'wr.account_limit', status: 'REFUSED',
    errorCode: 'RATE_LIMITED', orderId: '', payload: { kind: 'limit', rule: 'wr.account_limit', attrs: { route: 'redeem' } }, ...over });

  it('says what each record is: method, route, status and time; provider, operation and result; the rule', () => {
    expect(describeItem(http())).toEqual({ title: 'POST /v1/me/orders', sub: 'HTTP 201 · 34 ms', code: '' });
    expect(describeItem(http({ status: '429', errorCode: 'RATE_LIMITED', durationMs: 1234 })).sub).toBe('HTTP 429 · RATE_LIMITED · 1,2 s');
    expect(describeItem(gateway())).toEqual({ title: 'Cổng báo kết quả (IPN)', sub: 'VNPAY · APPLIED · mã 00 · chữ ký hợp lệ · 40 ms', code: 'vnpay.ipn' });
    expect(describeItem(gateway({ type: 'momo.create', status: 'SUCCESS', errorCode: '', provider: 'MOMO', durationMs: 0, payload: { operation: 'create' } })))
      .toEqual({ title: 'Tạo giao dịch tại cổng', sub: 'MOMO · SUCCESS', code: 'momo.create' });
    expect(describeItem(gateway({ status: 'REJECTED_SIGNATURE', errorCode: '', payload: { operation: 'ipn', signatureValid: false } })).sub)
      .toBe('VNPAY · REJECTED_SIGNATURE · CHỮ KÝ SAI · 40 ms');
    expect(describeItem(gateway({ type: 'vnpay.refund_query', payload: 'not an object' })).title).toBe('Hỏi cổng kết quả hoàn tiền'); // from the type
    expect(describeItem(limit())).toEqual({ title: 'Vượt giới hạn theo tài khoản ở phòng chờ', sub: 'wr.account_limit · từ chối · RATE_LIMITED', code: '' });
    expect(limitRuleLabel('wr.flag.DEVICE_FANOUT')).toBe('Gắn cờ ở phòng chờ: DEVICE_FANOUT');
    expect(limitRuleLabel('risk.flag.PAYMENT_FANOUT')).toBe('Gắn cờ rủi ro khi đặt vé: PAYMENT_FANOUT');
    expect(limitRuleLabel('guard')).toContain('đặt vé');
    expect(limitRuleLabel('turnstile')).toContain('Turnstile');
    expect(limitRuleLabel('something.new')).toBe('something.new');
    expect(describeItem(item())).toEqual({ title: 'Tạo đơn hàng', sub: '', code: 'order.created' }); // a domain event as before
    expect(formatMs(999)).toBe('999 ms');
    expect(sourceOf(item({ source: 'inventory' }))).toBe('domain'); // a source the page does not know yet
  });

  it('tells a failure from a result: HTTP from 400, a bad gateway outcome, a refusal; "00" from a gateway is not an error', () => {
    expect(isFailure(http())).toBe(false);
    expect(isFailure(http({ status: '409', errorCode: 'ORDER_NOT_PAYABLE' }))).toBe(true);
    expect(isFailure(http({ status: '500' }))).toBe(true);
    expect(isFailure(gateway())).toBe(false);
    expect(isFailure(gateway({ status: 'ERROR', errorCode: '' }))).toBe(true);
    expect(isFailure(gateway({ status: 'REJECTED_SIGNATURE' }))).toBe(true);
    expect(isFailure(limit())).toBe(true);
    expect(isFailure(limit({ type: 'turnstile', status: 'PASS', errorCode: '' }))).toBe(false);
    expect(isFailure(limit({ type: 'wr.flag.DEVICE_FANOUT', status: 'FLAGGED', errorCode: '' }))).toBe(true);
  });

  it('paints an order trace with the requests and the gateway between the domain events, and filters by source', async () => {
    const { api } = fakeApi(() => json(200, answer([
      http({ ts: '2026-12-04T03:02:03.000Z', offset: 1 }),
      item({ ts: '2026-12-04T03:02:03.020Z' }),
      http({ ts: '2026-12-04T03:02:10.000Z', offset: 2, type: 'POST /v1/me/orders/{id}/payments', status: '200', durationMs: 310, attemptId: 'att-1' }),
      gateway({ ts: '2026-12-04T03:02:10.300Z', offset: 3, type: 'vnpay.create', status: 'SUCCESS', errorCode: '', durationMs: 290,
        payload: { operation: 'create', response: { payUrl: 'https://pay.example/vpcpay.html' } } }),
      gateway({ ts: '2026-12-04T03:03:00.000Z', offset: 4 }),
      item({ ts: '2026-12-04T03:03:00.050Z', type: 'order.paid', offset: 11 }),
      limit({ ts: '2026-12-04T03:03:05.000Z', offset: 5, payload: { rule: 'wr.account_limit', note: '<b>x</b>' } }),
      http({ ts: '2026-12-04T03:03:05.001Z', offset: 6, service: 'queue-http', type: 'POST /wr/v1/redeem', status: '429', errorCode: 'RATE_LIMITED', durationMs: 2 }),
    ])));
    const v = traceView(api, filter({ kind: 'orderId', q: ORDER }));
    await v.ready;
    const rows = [...v.el.querySelectorAll<HTMLElement>('tr[data-trace]')];
    expect(rows.map((r) => r.getAttribute('data-source'))).toEqual(['http', 'domain', 'http', 'gateway', 'gateway', 'domain', 'limit', 'http']);
    const what = (i: number) => rows[i]!.querySelector('[data-fact="what"]')!.textContent;
    expect(what(0)).toBe('POST /v1/me/ordersHTTP 201 · 34 ms');
    expect(rows[0]!.querySelector('[data-fact="source"]')!.textContent).toBe('Yêu cầu HTTP');
    expect(rows[0]!.querySelector('[data-status="201"]')!.textContent).toBe('HTTP 201');
    expect(rows[0]!.querySelector('[data-status="201"]')!.className).toBe('badge');
    expect(rows[1]!.querySelector('[data-fact="source"]')).toBeNull(); // a domain event carries no source line
    expect(what(1)).toContain('Tạo đơn hàng');
    expect(what(3)).toContain('Tạo giao dịch tại cổng');
    expect(what(3)).toContain('VNPAY · SUCCESS · 290 ms');
    expect(what(4)).toContain('Cổng báo kết quả (IPN)');
    expect(rows[4]!.querySelector('[data-fact="error-code"]')!.textContent).toBe('Mã kết quả cổng: 00');
    expect(rows[4]!.querySelector('[data-fact="error-code"]')!.className).not.toContain('err-text');
    expect(rows[4]!.querySelector('[data-status="APPLIED"]')!.className).toBe('badge');
    expect(what(6)).toContain('Vượt giới hạn theo tài khoản ở phòng chờ');
    expect(rows[6]!.querySelector('[data-status="REFUSED"]')!.className).toContain('badge-cancelled');
    expect(rows[6]!.querySelector('pre[data-payload]')!.children.length).toBe(0); // text, never markup
    expect(rows[7]!.querySelector('[data-status="429"]')!.className).toContain('badge-cancelled');
    expect(rows[7]!.querySelector('[data-fact="duration"]')!.textContent).toBe('2 ms');
    expect(rows[2]!.querySelector('dl')!.textContent).toContain('commerce-1/AbCdEf-000042'); // the request id, to trace the request

    // the filter: one toggle per source present, with its count; rows are hidden, nothing is asked again
    const toggle = (src: string) => v.el.querySelector<HTMLButtonElement>(`[data-source-toggle="${src}"]`)!;
    expect([...v.el.querySelectorAll('[data-source-toggle]')].map((b) => b.textContent)).toEqual(
      ['Sự kiện nghiệp vụ (2)', 'Yêu cầu HTTP (3)', 'Cổng thanh toán (2)', 'Chặn / gắn cờ (1)', 'Hiện tất cả']);
    const visible = () => rows.filter((r) => !r.hidden).map((r) => r.getAttribute('data-source'));
    toggle('http').click();
    expect(toggle('http').getAttribute('aria-pressed')).toBe('false');
    expect(visible()).toEqual(['domain', 'gateway', 'gateway', 'domain', 'limit']);
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toBe('Đang hiện 5 / 8 dòng.');
    toggle('domain').click();
    toggle('limit').click();
    expect(visible()).toEqual(['gateway', 'gateway']);
    toggle('gateway').click();
    expect(visible()).toEqual([]);
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toContain('bật lại');
    toggle('all').click();
    expect(visible()).toHaveLength(8);
    expect(v.el.querySelector('[data-fact="shown"]')!.textContent).toBe('');
    expect(toggle('http').getAttribute('aria-pressed')).toBe('true');
  });

  it('shows no source filter when every row has the same source', async () => {
    const { api } = fakeApi(() => json(200, answer([item(), item({ offset: 11 })])));
    const v = traceView(api, filter({ q: 'DT261204TFFZQK' }));
    await v.ready;
    expect(v.el.querySelector('[data-source-toggle]')).toBeNull();
  });

  it('looks a request id up: detected by its shape, a slash allowed', async () => {
    expect(detectKind('commerce-7d9f/AbCdEf12-000123')).toBe('requestId');
    expect(detectKind('dMac.local/jE3l68cRbL-000001')).toBe('requestId');
    expect(detectKind('a/b')).toBe('txn');
    expect(traceFilterProblem(filter({ kind: 'requestId', q: 'commerce-7d9f/AbCdEf12-000123' }))).toBeNull();
    expect(traceFilterProblem(filter({ kind: 'requestId', q: 'has space' }))).toContain('Request ID');
    expect(traceFilterProblem(filter({ kind: 'txn', q: 'a/b' }))).toContain('Mã chỉ gồm');
    expect(tracePath(filter({ q: 'commerce-7d9f/AbCdEf12-000123' }))).toBe(`/v1/admin/trace?requestId=commerce-7d9f%2FAbCdEf12-000123&limit=${TRACE_LIMIT}`);
  });
});

describe('trace: links from other pages', () => {
  it('a risk-flag customer links to the trace of that customer', async () => {
    const f = { id: 'f1', customerId: CUSTOMER, customerName: 'Khách', customerEmail: 'k@x.vn', customerStatus: 'active', showId: ORDER, orderId: null,
      rule: 'TYPE_SWEEP', score: 40, details: {}, status: 'OPEN', createdAt: '2026-12-04T03:00:00Z', resolvedAt: null, resolvedBy: null, customerScore: 40, blocked: false };
    const el = await riskFlagsView(fakeApi(() => json(200, { items: [f], blockScore: 100 })).api, { showId: '', status: '' },
      { onChange: () => {}, confirm: () => true, onError: () => {} });
    expect(el.querySelector(`[data-customer="${CUSTOMER}"] a[data-link="trace"]`)!.getAttribute('href')).toBe(`#/trace?kind=customerId&q=${CUSTOMER}`);
  });

  it('an e-mail row links to the trace of its order', async () => {
    const mail = { id: 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee', orderId: ORDER, eventId: '', to: 'a@b.vn', subject: 'Vé', status: 'SENT', attempts: 1,
      lastError: null, createdAt: '2026-12-04T03:00:00Z', sentAt: null, ticketCodes: [] };
    const t = await emailsTable(fakeApi(() => json(200, { items: [mail, { ...mail, id: 'ffffffff-ffff-4fff-8fff-ffffffffffff', orderId: '' }] })).api, {}, (id) => `#/emails/${id}`);
    const rows = t.querySelectorAll('tr[data-email]');
    expect(rows[0]!.querySelector('a[data-link="trace"]')!.getAttribute('href')).toBe(`#/trace?kind=orderId&q=${ORDER}`);
    expect(rows[1]!.querySelector('a[data-link="trace"]')).toBeNull();
  });
});
