// Sales reconciliation ("Đối soát bán vé", GO-API-129): GET /v1/admin/sales (one row per sold ticket, keyset
// paged), /v1/admin/sales/summary (totals, by gateway + method, by ticket type) and /v1/admin/sales/export.csv.
// Read-only. Staff compare it with the payment gateway's statement: every row carries the gateway's transaction
// id. Buyer names, e-mails and phones are shown on purpose (the CSV export is audited by the api).
import { type AdminApi } from './api.js';
import { saveBlob } from './checkin.js';
import { h } from './dom.js';
import { errorMessage, formatVnTime, formatVnd } from './format.js';
import { traceHash } from './trace.js';

export interface SaleRow {
  itemId: string; itemStatus: string; orderId: string; orderCode: string; orderStatus: string;
  eventId: string; eventTitle: string | null; showId: string; showName: string | null; showStartsAt: string | null;
  ticketTypeId: string; ticketTypeName: string; seatLabel: string | null;
  unitPrice: number; discountAmount: number; serviceFeeAmount: number; refundedAmount: number;
  buyerName: string | null; buyerEmail: string | null; buyerPhone: string | null; customerId: string;
  createdAt: string; paidAt: string | null;
  provider: string | null; method: string | null; providerRef: string | null; providerTxnId: string | null;
  attemptAmount: number | null; paymentFeeAmount: number | null; providerFeeEstimate?: number | null;
  orderTotalAmount: number; orderRefundedAmount: number;
  /** `q` named another attempt of the order than the paid one (a duplicate / late payment): its money is not the order's. */
  matchedAttempt?: MatchedAttempt | null;
}
export interface MatchedAttempt {
  provider: string; providerRef: string; providerTxnId: string | null; status: string; amount: number; isPaidAttempt: boolean;
}

export interface SalesTotals {
  orders: number; paidOrders: number; ticketsSold: number; ticketsRefunded: number; grossAmount: number; gatewayAmount: number;
  paymentFeeAmount: number; providerFeeEstimateAmount: number; refundedAmount: number; netAmount: number;
}
export interface SalesByPayment extends SalesTotals { provider: string | null; method: string | null }
export interface SalesByTicketType {
  ticketTypeId: string; ticketTypeName: string; eventId: string; eventTitle: string | null; showId: string; showName: string | null;
  showStartsAt: string | null; tickets: number; ticketsRefunded: number; unitPriceAmount: number; discountAmount: number;
  serviceFeeAmount: number; refundedAmount: number; netAmount: number;
}
/** Money a gateway took through attempts that are not their order's paid attempt (duplicate / late / mismatch). */
export interface OtherPayments {
  attempts: number; amount: number; mismatchAttempts: number; mismatchReceivedAmount: number;
  refundsCompleted: number; refundsCompletedAmount: number; refundsOpen: number; refundsOpenAmount: number;
  refundsRejected: number; refundsRejectedAmount: number;
}
export interface RefundCount { count: number; amount: number }
export interface SalesSummary {
  totals: SalesTotals; byPayment: SalesByPayment[]; byTicketType: SalesByTicketType[]; byTicketTypeTruncated: boolean;
  otherPayments: { totals: OtherPayments; byProvider: (OtherPayments & { provider: string })[] };
  /** totals.gatewayAmount + otherPayments (amount + mismatchReceivedAmount). */
  gatewayCollectedAmount: number;
  /** Refunds by their own date (completed in the period / requested in the period and still open). */
  refundsInPeriod: { completed: RefundCount; open: RefundCount };
}

/** The page's filter, as it is in the hash: `from` / `to` are days (YYYY-MM-DD, Vietnam time, both included). */
export interface SalesFilter {
  eventId: string; showId: string; provider: string; status: string; from: string; to: string; q: string;
  /**
   * `from` is the default period (the hash named no dates and the user chose none): shown in the form, but a
   * search (`q`) is then sent without dates, so an old order code is found.
   */
  defaultRange?: boolean;
}

/** A search over all time: `q` with only the default period. */
export const searchesAllTime = (f: Partial<SalesFilter>): boolean => !!f.defaultRange && !!f.q?.trim();

export const EMPTY_SALES_FILTER: SalesFilter = { eventId: '', showId: '', provider: '', status: '', from: '', to: '', q: '' };

export const SALES_PROVIDERS: [string, string][] = [['', 'Mọi cổng'], ['VNPAY', 'VNPay'], ['MOMO', 'MoMo'], ['ZALOPAY', 'ZaloPay'],
  ['OFFLINE', 'Thu trực tiếp'], ['FREE', 'Miễn phí'], ['MOCK', 'Giả lập (dev)']];

export const ORDER_STATUS: Record<string, string> = {
  PENDING_PAYMENT: 'Chờ thanh toán', PAID: 'Đã thanh toán', FULFILLED: 'Đã xuất vé', EXPIRED: 'Hết hạn', CANCELLED: 'Đã huỷ',
  PARTIALLY_REFUNDED: 'Hoàn một phần', REFUNDED: 'Đã hoàn tiền',
};

/** The statuses of an order that was never paid: the api lists them only for one event or show. */
export const UNPAID_STATUSES = ['PENDING_PAYMENT', 'EXPIRED', 'CANCELLED'];

export const SALES_STATUSES: [string, string][] = [['', 'Mọi đơn đã thanh toán'],
  ...['PAID', 'FULFILLED', 'PARTIALLY_REFUNDED', 'REFUNDED', ...UNPAID_STATUSES].map((s): [string, string] => [s, ORDER_STATUS[s]!])];

const DAY_RE = /^\d{4}-\d{2}-\d{2}$/;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** 00:00 Vietnam time of `day` plus `addDays`, as RFC 3339 (+07:00); null for a day that does not exist. */
export function vnDayStart(day: string, addDays = 0): string | null {
  if (!DAY_RE.test(day)) return null;
  const t = Date.parse(`${day}T00:00:00Z`);
  if (Number.isNaN(t)) return null;
  const d = new Date(t + addDays * 86_400_000);
  if (addDays === 0 && d.toISOString().slice(0, 10) !== day) return null; // 2026-02-31
  return `${d.toISOString().slice(0, 10)}T00:00:00+07:00`;
}

/** The days the page shows when the hash names no dates. */
export const SALES_DEFAULT_DAYS = 30;

/** `days` days ending today, in Vietnam time: the first of them as YYYY-MM-DD. */
export function vnDaysAgo(now: Date, days: number): string {
  return new Date(now.getTime() + 7 * 3600_000 - (days - 1) * 86_400_000).toISOString().slice(0, 10);
}

/**
 * The filter out of a hash query: anything not understood is dropped. Without `from` / `to` the last
 * SALES_DEFAULT_DAYS days are shown (an unbounded report reads every order ever paid); `range=all` asks for that.
 */
export function salesFilterFromParams(p: URLSearchParams, now: Date = new Date()): SalesFilter {
  const get = (k: string) => (p.get(k) ?? '').trim();
  const id = (k: string) => { const v = get(k).toLowerCase(); return UUID_RE.test(v) ? v : ''; };
  const day = (k: string) => (vnDayStart(get(k)) ? get(k) : '');
  const oneOf = (k: string, list: [string, string][]) => (list.some(([v]) => v === get(k)) ? get(k) : '');
  const dated = p.has('from') || p.has('to') || get('range') === 'all';
  const f: SalesFilter = { eventId: id('eventId'), showId: id('showId'), provider: oneOf('provider', SALES_PROVIDERS),
    status: oneOf('status', SALES_STATUSES), from: dated ? day('from') : vnDaysAgo(now, SALES_DEFAULT_DAYS), to: day('to'), q: get('q').slice(0, 100) };
  if (!dated) f.defaultRange = true;
  return f;
}

/** `#/sales?…` for a filter (empty fields left out); no dates at all is `range=all` (a bare #/sales is the default period). */
export function salesHash(f: Partial<SalesFilter>): string {
  const q = new URLSearchParams();
  // the default period is not written: the hash stays without dates, so it is still the default when read back
  const keys = f.defaultRange ? ['eventId', 'showId', 'provider', 'status', 'q'] as const : ['eventId', 'showId', 'provider', 'status', 'from', 'to', 'q'] as const;
  for (const k of keys) if (f[k]) q.set(k, f[k]!);
  if (!f.defaultRange && !f.from && !f.to) q.set('range', 'all');
  const qs = q.toString();
  return qs ? `#/sales?${qs}` : '#/sales';
}

/** The api's query string of a filter: the days become instants (`to` is the end of that day, excluded). */
export function salesQuery(f: Partial<SalesFilter>, extra: Record<string, string> = {}): string {
  const q = new URLSearchParams();
  for (const k of ['eventId', 'showId', 'provider', 'status'] as const) if (f[k]) q.set(k, f[k]!);
  const allTime = searchesAllTime(f); // a search with only the default period looks at every date
  const from = f.from && !allTime ? vnDayStart(f.from) : null;
  const to = f.to && !allTime ? vnDayStart(f.to, 1) : null;
  if (from) q.set('from', from);
  if (to) q.set('to', to);
  if (f.q?.trim()) q.set('q', f.q.trim());
  for (const [k, v] of Object.entries(extra)) if (v) q.set(k, v);
  const s = q.toString();
  return s ? `?${s}` : '';
}

export const salesPath = (f: Partial<SalesFilter>, cursor = '') => `/v1/admin/sales${salesQuery(f, { cursor })}`;
export const salesSummaryPath = (f: Partial<SalesFilter>) => `/v1/admin/sales/summary${salesQuery(f)}`;
export const salesCsvPath = (f: Partial<SalesFilter>) => `/v1/admin/sales/export.csv${salesQuery(f)}`;

/** What is wrong with a filter before it is sent (the api would answer 400); null when it is fine. */
export function salesFilterProblem(f: SalesFilter): string | null {
  if (UNPAID_STATUSES.includes(f.status) && !f.eventId && !f.showId) {
    return `Chọn một sự kiện để xem đơn "${ORDER_STATUS[f.status]}" (đơn chưa thanh toán chỉ xem được theo từng sự kiện).`;
  }
  if (f.from && f.to && f.from > f.to) return '"Đến ngày" phải từ "Từ ngày" trở đi.';
  if (f.q && f.q.length < 3) return 'Ô tìm cần ít nhất 3 ký tự (nhập đủ mã đơn, email, số điện thoại hoặc mã giao dịch).';
  return null;
}

const PROVIDER_NAME: Record<string, string> = Object.fromEntries(SALES_PROVIDERS.filter(([v]) => v));

export function providerLabel(provider: string | null, method: string | null): string {
  if (!provider) return 'Không qua cổng';
  const name = PROVIDER_NAME[provider] ?? provider;
  return method && method !== provider ? `${name} · ${method}` : name;
}

function statusBadge(status: string): HTMLElement {
  const kind = status === 'PAID' || status === 'FULFILLED' ? 'badge-active'
    : status === 'REFUNDED' || status === 'CANCELLED' || status === 'EXPIRED' ? 'badge-cancelled' : '';
  return h('span', { class: `badge ${kind}`.trim(), 'data-status': status }, ORDER_STATUS[status] ?? status);
}

const showLine = (name: string | null, startsAt: string | null) => [name?.trim(), startsAt ? formatVnTime(startsAt) : null].filter(Boolean).join(' · ');

function saleRow(s: SaleRow): HTMLElement {
  const fees = [s.discountAmount ? `giảm ${formatVnd(s.discountAmount)}` : '', s.serviceFeeAmount ? `phí dịch vụ ${formatVnd(s.serviceFeeAmount)}` : '',
    s.refundedAmount ? `đã hoàn ${formatVnd(s.refundedAmount)}` : ''].filter(Boolean).join(' · ');
  return h('tr', { 'data-sale': s.itemId, 'data-order': s.orderId },
    h('td', { class: 'small' }, formatVnTime(s.paidAt), s.paidAt ? null : h('div', { class: 'muted' }, `tạo ${formatVnTime(s.createdAt)}`)),
    h('td', {}, h('code', {}, s.orderCode), h('div', { class: 'small' }, h('a', { href: traceHash({ kind: 'orderId', q: s.orderId }), 'data-link': 'trace' }, 'Truy vết'))),
    h('td', {}, s.buyerName ?? '—', h('div', { class: 'muted small' }, s.buyerEmail ?? ''), h('div', { class: 'muted small' }, s.buyerPhone ?? '')),
    h('td', {}, s.eventTitle ?? s.eventId.slice(0, 8), h('div', { class: 'muted small' }, showLine(s.showName, s.showStartsAt))),
    h('td', {}, s.ticketTypeName, s.seatLabel ? h('div', { class: 'muted small' }, `Ghế ${s.seatLabel}`) : null,
      s.itemStatus === 'REFUNDED' ? h('div', { class: 'small err-text' }, 'Vé đã hoàn') : null),
    h('td', { class: 'num' }, formatVnd(s.unitPrice), fees ? h('div', { class: 'muted small' }, fees) : null),
    h('td', {}, providerLabel(s.provider, s.method)),
    h('td', { class: 'small' }, s.providerTxnId ? h('code', {}, s.providerTxnId) : '—',
      s.providerRef ? h('div', { class: 'muted' }, `Mã gửi cổng: ${s.providerRef}`) : null,
      s.matchedAttempt ? matchedNote(s.matchedAttempt) : null),
    h('td', {}, statusBadge(s.orderStatus)));
}

export const ATTEMPT_STATUS: Record<string, string> = {
  CREATED: 'mới tạo', PENDING: 'đang chờ', SUCCEEDED: 'đã thu tiền', FAILED: 'thất bại', EXPIRED: 'hết hạn', AMOUNT_MISMATCH: 'sai số tiền',
};

/** The warning under a row found through an attempt that did not pay its order. */
function matchedNote(a: MatchedAttempt): HTMLElement {
  return h('div', { class: 'flash flash-warn sales-other-attempt', role: 'note', 'data-fact': 'matched-attempt' },
    h('strong', {}, 'Mã tìm thấy thuộc giao dịch khác của đơn (trả trùng/trả muộn)'), ': ',
    `${providerLabel(a.provider, null)} `, h('code', {}, a.providerTxnId ?? a.providerRef),
    ` · ${formatVnd(a.amount)} · ${ATTEMPT_STATUS[a.status] ?? a.status}. Tiền của giao dịch này không tính vào đơn.`);
}

const tile = (key: string, label: string, value: string, hint: string) => h('div', { class: 'tile', 'data-total': key },
  h('span', { class: 'tile-label' }, label), h('strong', {}, value), h('small', { class: 'muted' }, hint));

/** The six totals and the two breakdown tables. */
export function summaryView(s: SalesSummary): HTMLElement {
  const t = s.totals;
  const mismatch = t.gatewayAmount !== t.grossAmount;
  const rp = s.refundsInPeriod;
  const op = s.otherPayments;
  const hasOther = op.totals.attempts > 0 || op.totals.mismatchAttempts > 0;
  // a group without a paid order (a never-paid order found by q) has no sale to show: its money is in "Giao dịch ngoài đơn"
  const byPayment = s.byPayment.filter((g) => g.paidOrders > 0);
  return h('div', { 'data-sales-summary': true },
    h('section', { class: 'card', 'aria-label': 'Tổng hợp' },
      h('div', { class: 'tiles' },
        tile('paidOrders', 'Đơn đã thanh toán', String(t.paidOrders), !t.paidOrders && t.orders ? `${t.orders} đơn khớp bộ lọc, chưa đơn nào thanh toán.` : 'Tính theo đơn, không theo vé.'),
        tile('ticketsSold', 'Vé đã bán', String(t.ticketsSold), t.ticketsRefunded ? `Trong đó ${t.ticketsRefunded} vé đã hoàn.` : 'Vé của các đơn đã thanh toán.'),
        tile('grossAmount', 'Tổng thu', formatVnd(t.grossAmount), 'Tổng tiền khách đã trả (gồm cả phí).'),
        tile('paymentFeeAmount', 'Phí thanh toán (khách trả)', formatVnd(t.paymentFeeAmount), 'Đã nằm trong tổng thu.'),
        t.providerFeeEstimateAmount ? tile('providerFeeEstimateAmount', 'Phí cổng (ước tính)', formatVnd(t.providerFeeEstimateAmount),
          'Ước tính phí cổng thu của ban tổ chức, theo cấu hình phương thức; số thật xem sao kê.') : null,
        tile('refundedAmount', 'Đã hoàn (của các đơn thanh toán trong kỳ)', formatVnd(t.refundedAmount), 'Tính theo đơn, dù hoàn vào ngày nào.'),
        tile('refundsInPeriod', 'Hoàn tiền trong kỳ (theo ngày hoàn)', formatVnd(rp.completed.amount),
          `${rp.completed.count} lần hoàn xong trong kỳ, của đơn thanh toán bất kỳ lúc nào, gồm cả hoàn tiền của giao dịch ngoài đơn.`
          + (rp.open.count ? ` Còn ${rp.open.count} lần chưa xong (${formatVnd(rp.open.amount)}).` : '')),
        tile('netAmount', 'Doanh thu sau hoàn', formatVnd(t.netAmount), 'Tổng thu trừ "Đã hoàn" của các đơn này.')),
      mismatch ? h('p', { class: 'flash flash-warn', 'data-fact': 'gateway-mismatch' },
        `Tổng số tiền của các giao dịch thanh toán được ghi nhận cho đơn (${formatVnd(t.gatewayAmount)}) khác tổng tiền các đơn (${formatVnd(t.grossAmount)}): cần kiểm tra.`) : null),
    h('section', { class: 'card', 'aria-label': 'Theo cổng thanh toán' },
      h('h3', {}, 'Theo cổng thanh toán'),
      byPayment.length ? h('table', { class: 'grid', 'data-by': 'payment' },
        h('thead', {}, h('tr', {}, ...['Cổng · phương thức', 'Đơn', 'Vé', 'Tổng thu', 'Giao dịch ghi nhận cho đơn', 'Phí thanh toán (khách trả)', 'Đã hoàn', 'Doanh thu sau hoàn'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...byPayment.map((g) => h('tr', { 'data-provider': g.provider ?? '' },
          h('td', {}, providerLabel(g.provider, g.method)),
          h('td', { class: 'num' }, g.paidOrders),
          h('td', { class: 'num' }, g.ticketsSold),
          h('td', { class: 'num' }, formatVnd(g.grossAmount)),
          h('td', { class: 'num' }, formatVnd(g.gatewayAmount)),
          h('td', { class: 'num' }, formatVnd(g.paymentFeeAmount)),
          h('td', { class: 'num' }, formatVnd(g.refundedAmount)),
          h('td', { class: 'num' }, formatVnd(g.netAmount))))))
        : h('p', { class: 'muted small' }, 'Chưa có đơn nào.'),
      h('p', { class: 'muted small' }, '"Giao dịch ghi nhận cho đơn" là tổng số tiền của giao dịch thanh toán được ghi nhận cho từng đơn, chưa gồm giao dịch ngoài đơn.')),
    hasOther ? h('section', { class: 'card', 'aria-label': 'Giao dịch ngoài đơn', 'data-other-payments': true },
      h('h3', {}, 'Giao dịch ngoài đơn (trả trùng / trả muộn)'),
      h('p', { class: 'muted small' }, 'Tiền cổng đã thu nhưng không phải là thanh toán của đơn nào: khách trả hai lần, trả sau khi đơn hết hạn / bị huỷ, hoặc trả sai số tiền. Hệ thống hoàn lại các khoản này; chúng có trên sao kê của cổng nhưng không nằm trong tổng thu.'),
      h('table', { class: 'grid', 'data-by': 'other-payments' },
        h('thead', {}, h('tr', {}, ...['Cổng', 'Giao dịch', 'Số tiền', 'Sai số tiền', 'Tiền nhận (sai số)', 'Đã hoàn xong', 'Đang chờ hoàn', 'Từ chối hoàn'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...op.byProvider.map((g) => h('tr', { 'data-provider': g.provider },
          h('td', {}, providerLabel(g.provider, null)),
          h('td', { class: 'num' }, g.attempts),
          h('td', { class: 'num' }, formatVnd(g.amount)),
          h('td', { class: 'num' }, g.mismatchAttempts),
          h('td', { class: 'num' }, formatVnd(g.mismatchReceivedAmount)),
          h('td', { class: 'num' }, `${formatVnd(g.refundsCompletedAmount)} (${g.refundsCompleted})`),
          h('td', { class: 'num' }, `${formatVnd(g.refundsOpenAmount)} (${g.refundsOpen})`),
          h('td', { class: 'num' }, `${formatVnd(g.refundsRejectedAmount)} (${g.refundsRejected})`))))),
      h('p', { 'data-fact': 'gateway-collected' }, 'Tổng cổng đã thu = thu theo đơn + giao dịch ngoài đơn: ',
        h('strong', {}, formatVnd(s.gatewayCollectedAmount)),
        ` = ${formatVnd(t.gatewayAmount)} + ${formatVnd(op.totals.amount + op.totals.mismatchReceivedAmount)}`)) : null,
    h('section', { class: 'card', 'aria-label': 'Theo loại vé' },
      h('h3', {}, 'Theo loại vé'),
      s.byTicketType.length ? h('table', { class: 'grid', 'data-by': 'ticket-type' },
        h('thead', {}, h('tr', {}, ...['Loại vé', 'Sự kiện / suất', 'Vé', 'Vé đã hoàn', 'Tiền vé', 'Giảm giá', 'Phí dịch vụ', 'Đã hoàn', 'Còn lại'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...s.byTicketType.map((g) => h('tr', { 'data-type': g.ticketTypeId },
          h('td', {}, g.ticketTypeName),
          h('td', {}, g.eventTitle ?? g.eventId.slice(0, 8), h('div', { class: 'muted small' }, showLine(g.showName, g.showStartsAt))),
          h('td', { class: 'num' }, g.tickets),
          h('td', { class: 'num' }, g.ticketsRefunded),
          h('td', { class: 'num' }, formatVnd(g.unitPriceAmount)),
          h('td', { class: 'num' }, formatVnd(g.discountAmount)),
          h('td', { class: 'num' }, formatVnd(g.serviceFeeAmount)),
          h('td', { class: 'num' }, formatVnd(g.refundedAmount)),
          h('td', { class: 'num' }, formatVnd(g.netAmount))))))
        : h('p', { class: 'muted small' }, 'Chưa có vé nào.'),
      s.byTicketTypeTruncated ? h('p', { class: 'muted small' }, 'Chỉ hiện 500 loại vé bán nhiều nhất: lọc theo sự kiện để xem đủ.') : null,
      h('p', { class: 'muted small' }, 'Tiền theo loại vé là tiền của từng vé; phí thanh toán tính theo đơn nên chỉ có ở bảng theo cổng.')));
}

export interface SalesViewHooks {
  /** Saves the CSV (default: a download link made in script). */
  save?: (name: string, blob: Blob) => void;
  /** The api answered UNAUTHENTICATED: the page signs the staff out. */
  onUnauthenticated?: () => void;
  now?: () => Date;
}

const COLUMNS = ['Thời gian thanh toán', 'Mã đơn', 'Người mua', 'Sự kiện / suất', 'Loại vé / ghế', 'Đơn giá', 'Cổng · phương thức', 'Mã giao dịch cổng', 'Trạng thái'];

function isUnauthenticated(e: unknown): boolean {
  return (e as { code?: string } | null)?.code === 'UNAUTHENTICATED';
}

/**
 * The report for one filter: summary, "Tải CSV", the ticket table and "Tải thêm". It paints "Đang tải…" at
 * once; `ready` resolves when the first answers are painted (data, "no rows" or the error).
 */
export function salesView(api: AdminApi, filter: SalesFilter, hooks: SalesViewHooks = {}): { el: HTMLElement; ready: Promise<void> } {
  const problem = salesFilterProblem(filter);
  if (problem) {
    return { el: h('div', { class: 'sales' }, h('p', { class: 'flash flash-warn', role: 'alert', 'data-state': 'invalid' }, problem)), ready: Promise.resolve() };
  }
  const fail = (box: HTMLElement, e: unknown, retry: () => void) => {
    if (isUnauthenticated(e)) hooks.onUnauthenticated?.();
    box.replaceChildren(h('div', { class: 'flash flash-err', role: 'alert', 'data-state': 'error' }, errorMessage(e), ' ',
      h('button', { type: 'button', class: 'secondary', 'data-act': 'retry', onclick: retry }, 'Thử lại')));
  };
  const loading = (text: string) => h('p', { class: 'muted', 'data-state': 'loading', role: 'status' }, text);

  // ----- summary -----
  const summaryBox = h('div', { 'aria-live': 'polite' });
  const loadSummary = async (): Promise<void> => {
    summaryBox.replaceChildren(loading('Đang tính tổng…'));
    try {
      summaryBox.replaceChildren(summaryView(await api.call<SalesSummary>('GET', salesSummaryPath(filter))));
    } catch (e) {
      fail(summaryBox, e, () => void loadSummary());
    }
  };

  // ----- csv -----
  const csvNote = h('span', { class: 'small', role: 'status' });
  const csvBtn = h('button', { type: 'button', class: 'secondary', 'data-act': 'csv', onclick: async () => {
    csvBtn.disabled = true;
    csvNote.className = 'small muted';
    csvNote.textContent = 'Đang tạo tệp…';
    try {
      const blob = await api.blob(salesCsvPath(filter));
      const d = (hooks.now?.() ?? new Date()).toISOString().slice(0, 10).replaceAll('-', '');
      (hooks.save ?? saveBlob)(`doi-soat-ban-ve-${d}.csv`, blob);
      csvNote.textContent = 'Đã tải tệp CSV (lần tải này được ghi nhật ký).';
    } catch (e) {
      if (isUnauthenticated(e)) hooks.onUnauthenticated?.();
      csvNote.className = 'small err-text';
      csvNote.textContent = errorMessage(e);
    } finally {
      csvBtn.disabled = false;
    }
  } }, 'Tải CSV');

  // ----- rows -----
  const tbody = h('tbody', {});
  const table = h('table', { class: 'grid', 'data-sales': true }, h('thead', {}, h('tr', {}, ...COLUMNS.map((x) => h('th', {}, x)))), tbody);
  const listBox = h('div', { class: 'sales-scroll', 'aria-live': 'polite' });
  const moreBox = h('div', { class: 'row' });
  let shown = 0;
  const loadPage = async (cursor: string): Promise<void> => {
    if (cursor) moreBox.replaceChildren(loading('Đang tải thêm…'));
    else listBox.replaceChildren(loading('Đang tải danh sách vé…'));
    try {
      const page = await api.call<{ items: SaleRow[]; nextCursor: string | null }>('GET', salesPath(filter, cursor));
      if (!cursor) {
        tbody.replaceChildren();
        shown = 0;
        listBox.replaceChildren(page.items.length ? table
          : h('p', { class: 'empty', 'data-state': 'empty' }, 'Không có vé nào khớp bộ lọc.',
            // a search inside dates the user chose: the order may be outside them
            filter.q && !filter.defaultRange && (filter.from || filter.to) ? h('span', { 'data-fact': 'try-without-dates' }, ' Không thấy? Thử bỏ khoảng ngày.') : null));
      }
      tbody.append(...page.items.map(saleRow));
      shown += page.items.length;
      const next = page.nextCursor;
      moreBox.replaceChildren();
      if (shown) moreBox.append(h('span', { class: 'muted small', 'data-fact': 'shown' }, next ? `Đang hiện ${shown} vé.` : `Đã hiện hết: ${shown} vé.`));
      if (next) moreBox.append(h('button', { type: 'button', class: 'secondary', 'data-act': 'more', onclick: () => void loadPage(next) }, 'Tải thêm'));
    } catch (e) {
      fail(cursor ? moreBox : listBox, e, () => void loadPage(cursor));
    }
  };

  const el = h('div', { class: 'sales' },
    summaryBox,
    searchesAllTime(filter) ? h('p', { class: 'muted small', role: 'status', 'data-fact': 'all-time-search' },
      `Đang tìm trong mọi thời gian (ô tìm không bị giới hạn bởi ${SALES_DEFAULT_DAYS} ngày mặc định; chọn ngày nếu muốn giới hạn).`) : null,
    h('div', { class: 'show-head' }, h('h3', {}, 'Danh sách vé'), h('div', { class: 'row' }, csvNote, csvBtn)),
    h('p', { class: 'muted small' }, 'Mỗi dòng là một vé. Tiền của đơn (tổng thu, phí thanh toán) xem ở bảng tổng hợp phía trên.'),
    listBox, moreBox);
  return { el, ready: Promise.all([loadSummary(), loadPage('')]).then(() => undefined) };
}

/** What the two dates filter: the payment time, or the order's creation time for a status of unpaid orders (as the api does). */
export function salesDateHint(status: string): string {
  const by = UNPAID_STATUSES.includes(status) ? 'lúc tạo đơn (đơn chưa thanh toán không có giờ thanh toán)' : 'lúc thanh toán';
  return `Ngày tính theo giờ Việt Nam, theo ${by}. Không có ngày trên đường dẫn thì xem ${SALES_DEFAULT_DAYS} ngày gần nhất; xoá cả hai ô ngày rồi bấm Lọc để xem mọi thời gian. `
    + 'Ô tìm cần nhập đủ (khớp chính xác), không tìm một phần.';
}

export interface SalesFormOptions {
  events: { id: string; title: string }[];
  /** The shows of the chosen event ([] while none is chosen). */
  shows: { id: string; name: string | null; startsAt: string }[];
  onSubmit: (f: SalesFilter) => void;
}

/** The filter form. Choosing another event submits at once (its shows have to be loaded) and drops the show. */
export function salesFilterForm(filter: SalesFilter, o: SalesFormOptions): HTMLFormElement {
  const select = (name: string, label: string, options: [string, string][], value: string) => h('label', { class: 'field' },
    h('span', { class: 'field-label' }, label),
    h('select', { name }, ...options.map(([v, text]) => { const op = h('option', { value: v }, text); op.selected = v === value; return op; })));
  const input = (name: string, label: string, attrs: Record<string, string>) => h('label', { class: 'field' },
    h('span', { class: 'field-label' }, label), h('input', { name, ...attrs }));
  const events: [string, string][] = [['', 'Mọi sự kiện'], ...o.events.map((e): [string, string] => [e.id, e.title])];
  if (filter.eventId && !o.events.some((e) => e.id === filter.eventId)) events.push([filter.eventId, `Sự kiện ${filter.eventId.slice(0, 8)}`]);
  const shows: [string, string][] = [['', filter.eventId ? 'Mọi suất' : 'Chọn sự kiện trước'],
    ...o.shows.map((s, i): [string, string] => [s.id, `${s.name?.trim() || `Suất ${i + 1}`} · ${formatVnTime(s.startsAt)}`])];
  if (filter.showId && !o.shows.some((s) => s.id === filter.showId)) shows.push([filter.showId, `Suất ${filter.showId.slice(0, 8)}`]);
  const hint = h('p', { class: 'muted small', 'data-fact': 'date-hint' }, salesDateHint(filter.status));
  const form = h('form', { class: 'card sales-filter', 'aria-label': 'Bộ lọc' },
    h('div', { class: 'sales-filter-grid' },
      select('eventId', 'Sự kiện', events, filter.eventId),
      select('showId', 'Suất diễn', shows, filter.showId),
      select('provider', 'Cổng thanh toán', SALES_PROVIDERS, filter.provider),
      select('status', 'Trạng thái', SALES_STATUSES, filter.status),
      input('from', 'Từ ngày', { type: 'date', value: filter.from }),
      input('to', 'Đến ngày', { type: 'date', value: filter.to }),
      input('q', 'Tìm', { type: 'search', value: filter.q, placeholder: 'Mã đơn / email / SĐT / mã giao dịch', spellcheck: 'false', maxlength: '100' })),
    hint,
    h('div', { class: 'row' }, h('button', { type: 'submit' }, 'Lọc'), h('a', { href: '#/sales', class: 'button secondary' }, 'Đặt lại')));
  const read = (): SalesFilter => {
    const v = (name: string) => (form.elements.namedItem(name) as HTMLInputElement | HTMLSelectElement).value.trim();
    const f: SalesFilter = { eventId: v('eventId'), showId: v('showId'), provider: v('provider'), status: v('status'), from: v('from'), to: v('to'), q: v('q') };
    // the default period left as it was is still the default (not a choice of dates)
    if (filter.defaultRange && f.from === filter.from && f.to === filter.to) f.defaultRange = true;
    return f;
  };
  form.addEventListener('submit', (ev) => { ev.preventDefault(); o.onSubmit(read()); });
  form.querySelector('[name="eventId"]')!.addEventListener('change', () => o.onSubmit({ ...read(), showId: '' }));
  form.querySelector('[name="status"]')!.addEventListener('change', () => { hint.textContent = salesDateHint(read().status); });
  return form;
}
