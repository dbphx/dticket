// Sales reconciliation ("Đối soát bán vé", GO-API-129): GET /v1/admin/sales (one row per sold ticket, keyset
// paged), /v1/admin/sales/summary (totals, by gateway + method, by ticket type) and /v1/admin/sales/export.csv.
// Read-only. Staff compare it with the payment gateway's statement: every row carries the gateway's transaction
// id. Buyer names, e-mails and phones are shown on purpose (the CSV export is audited by the api).
import { clamp } from './clamp.js';
import { type AdminApi } from './api.js';
import { saveBlob } from './checkin.js';
import { h } from './dom.js';
import { errorMessage, formatVnTime, formatVnd } from './format.js';
import { t, tKey } from './i18n.js';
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

/** The gateways of the filter ('' = every gateway); the brand names are not translated. */
const BRANDS: Record<string, string> = { VNPAY: 'VNPay', MOMO: 'MoMo', ZALOPAY: 'ZaloPay' };
const PROVIDERS = ['', 'VNPAY', 'MOMO', 'ZALOPAY', 'OFFLINE', 'FREE', 'MOCK'];

/** A gateway's name in the page's language. */
const providerName = (p: string): string => BRANDS[p] ?? (p ? tKey(`sales.prov.${p}`) : t('sales.prov.all')) ?? p;

export const salesProviders = (): [string, string][] => PROVIDERS.map((p): [string, string] => [p, providerName(p)]);

/** An order status in words. */
export const orderStatusLabel = (s: string): string => tKey(`order.${s}`) ?? s;

/** The statuses of an order that was never paid: the api lists them only for one event or show. */
export const UNPAID_STATUSES = ['PENDING_PAYMENT', 'EXPIRED', 'CANCELLED'];

const STATUSES = ['', 'PAID', 'FULFILLED', 'PARTIALLY_REFUNDED', 'REFUNDED', ...UNPAID_STATUSES];

export const salesStatuses = (): [string, string][] =>
  STATUSES.map((s): [string, string] => [s, s ? orderStatusLabel(s) : t('sales.status.allPaid')]);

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
  const oneOf = (k: string, list: string[]) => (list.includes(get(k)) ? get(k) : '');
  const dated = p.has('from') || p.has('to') || get('range') === 'all';
  const f: SalesFilter = { eventId: id('eventId'), showId: id('showId'), provider: oneOf('provider', PROVIDERS),
    status: oneOf('status', STATUSES), from: dated ? day('from') : vnDaysAgo(now, SALES_DEFAULT_DAYS), to: day('to'), q: get('q').slice(0, 100) };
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
    return t('sales.needEvent', orderStatusLabel(f.status));
  }
  if (f.from && f.to && f.from > f.to) return t('common.datesOrder');
  if (f.q && f.q.length < 3) return t('sales.qShort');
  return null;
}

export function providerLabel(provider: string | null, method: string | null): string {
  if (!provider) return t('sales.noGateway');
  const name = PROVIDERS.includes(provider) ? providerName(provider) : provider;
  return method && method !== provider ? `${name} · ${method}` : name;
}

function statusBadge(status: string): HTMLElement {
  const kind = status === 'PAID' || status === 'FULFILLED' ? 'badge-active'
    : status === 'REFUNDED' || status === 'CANCELLED' || status === 'EXPIRED' ? 'badge-cancelled' : '';
  return h('span', { class: `badge ${kind}`.trim(), 'data-status': status }, orderStatusLabel(status));
}

const showLine = (name: string | null, startsAt: string | null) => [name?.trim(), startsAt ? formatVnTime(startsAt) : null].filter(Boolean).join(' · ');

function saleRow(s: SaleRow): HTMLElement {
  const fees = [s.discountAmount ? t('sales.discount', formatVnd(s.discountAmount)) : '', s.serviceFeeAmount ? t('sales.serviceFee', formatVnd(s.serviceFeeAmount)) : '',
    s.refundedAmount ? t('sales.refunded', formatVnd(s.refundedAmount)) : ''].filter(Boolean).join(' · ');
  return h('tr', { 'data-sale': s.itemId, 'data-order': s.orderId },
    h('td', { class: 'small' }, formatVnTime(s.paidAt), s.paidAt ? null : h('div', { class: 'muted' }, t('sales.createdAt', formatVnTime(s.createdAt)))),
    h('td', {}, h('code', {}, s.orderCode), h('div', { class: 'small' }, h('a', { href: traceHash({ kind: 'orderId', q: s.orderId }), 'data-link': 'trace' }, t('common.trace')))),
    h('td', {}, clamp(h('div', {}), 1, s.buyerName ?? '—'), clamp(h('div', { class: 'muted small' }), 1, s.buyerEmail ?? ''), h('div', { class: 'muted small' }, s.buyerPhone ?? '')),
    h('td', {}, clamp(h('div', {}), 1, s.eventTitle ?? s.eventId.slice(0, 8)), clamp(h('div', { class: 'muted small' }), 1, showLine(s.showName, s.showStartsAt))),
    h('td', {}, s.ticketTypeName, s.seatLabel ? h('div', { class: 'muted small' }, t('sales.seat', s.seatLabel)) : null,
      s.itemStatus === 'REFUNDED' ? h('div', { class: 'small err-text' }, t('sales.ticketRefunded')) : null),
    h('td', { class: 'num' }, formatVnd(s.unitPrice), fees ? h('div', { class: 'muted small' }, fees) : null),
    h('td', {}, providerLabel(s.provider, s.method)),
    h('td', { class: 'small' }, s.providerTxnId ? h('code', {}, s.providerTxnId) : '—',
      s.providerRef ? h('div', { class: 'muted' }, t('sales.providerRef', s.providerRef)) : null,
      s.matchedAttempt ? matchedNote(s.matchedAttempt) : null),
    h('td', {}, statusBadge(s.orderStatus)));
}

/** A payment attempt's status in words (lower case: it sits inside a sentence). */
export const attemptStatusLabel = (s: string): string => tKey(`attempt.${s}`) ?? s;

/** The warning under a row found through an attempt that did not pay its order. */
function matchedNote(a: MatchedAttempt): HTMLElement {
  return h('div', { class: 'flash flash-warn sales-other-attempt', role: 'note', 'data-fact': 'matched-attempt' },
    h('strong', {}, t('sales.matchedTitle')), ': ',
    `${providerLabel(a.provider, null)} `, h('code', {}, a.providerTxnId ?? a.providerRef),
    t('sales.matchedTail', formatVnd(a.amount), attemptStatusLabel(a.status)));
}

const tile = (key: string, label: string, value: string, hint: string) => h('div', { class: 'tile', 'data-total': key },
  h('span', { class: 'tile-label' }, label), h('strong', {}, value), h('small', { class: 'muted' }, hint));

/** `t` under another name: summaryView's `t` is the totals. */
const tr = t;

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
    h('section', { class: 'card', 'aria-label': tr('sum.label') },
      h('div', { class: 'tiles' },
        tile('paidOrders', tr('sum.paidOrders'), String(t.paidOrders), !t.paidOrders && t.orders ? tr('sum.paidOrdersNone', t.orders) : tr('sum.paidOrdersHint')),
        tile('ticketsSold', tr('sum.tickets'), String(t.ticketsSold), t.ticketsRefunded ? tr('sum.ticketsRefunded', t.ticketsRefunded) : tr('sum.ticketsHint')),
        tile('grossAmount', tr('sum.gross'), formatVnd(t.grossAmount), tr('sum.grossHint')),
        tile('paymentFeeAmount', tr('sum.payFee'), formatVnd(t.paymentFeeAmount), tr('sum.payFeeHint')),
        t.providerFeeEstimateAmount ? tile('providerFeeEstimateAmount', tr('sum.provFee'), formatVnd(t.providerFeeEstimateAmount),
          tr('sum.provFeeHint')) : null,
        tile('refundedAmount', tr('sum.refunded'), formatVnd(t.refundedAmount), tr('sum.refundedHint')),
        tile('refundsInPeriod', tr('sum.refundsInPeriod'), formatVnd(rp.completed.amount),
          tr('sum.refundsInPeriodHint', rp.completed.count)
          + (rp.open.count ? tr('sum.refundsOpen', rp.open.count, formatVnd(rp.open.amount)) : '')),
        tile('netAmount', tr('sum.net'), formatVnd(t.netAmount), tr('sum.netHint'))),
      mismatch ? h('p', { class: 'flash flash-warn', 'data-fact': 'gateway-mismatch' },
        tr('sum.mismatch', formatVnd(t.gatewayAmount), formatVnd(t.grossAmount))) : null),
    h('section', { class: 'card', 'aria-label': tr('sum.byPayment') },
      h('h3', {}, tr('sum.byPayment')),
      byPayment.length ? h('table', { class: 'grid', 'data-by': 'payment' },
        h('thead', {}, h('tr', {}, ...[tr('sales.col.gatewayMethod'), tr('sales.col.orders'), tr('sales.col.tickets'), tr('sum.gross'), tr('sales.col.gatewayRecorded'), tr('sum.payFee'), tr('sales.col.refunded'), tr('sales.col.net')].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...byPayment.map((g) => h('tr', { 'data-provider': g.provider ?? '' },
          h('td', {}, providerLabel(g.provider, g.method)),
          h('td', { class: 'num' }, g.paidOrders),
          h('td', { class: 'num' }, g.ticketsSold),
          h('td', { class: 'num' }, formatVnd(g.grossAmount)),
          h('td', { class: 'num' }, formatVnd(g.gatewayAmount)),
          h('td', { class: 'num' }, formatVnd(g.paymentFeeAmount)),
          h('td', { class: 'num' }, formatVnd(g.refundedAmount)),
          h('td', { class: 'num' }, formatVnd(g.netAmount))))))
        : h('p', { class: 'muted small' }, tr('sum.noOrders')),
      h('p', { class: 'muted small' }, tr('sum.gatewayRecordedNote'))),
    hasOther ? h('section', { class: 'card', 'aria-label': tr('sum.other'), 'data-other-payments': true },
      h('h3', {}, tr('sum.otherTitle')),
      h('p', { class: 'muted small' }, tr('sum.otherLead')),
      h('table', { class: 'grid', 'data-by': 'other-payments' },
        h('thead', {}, h('tr', {}, ...[tr('sales.col.gateway'), tr('sales.col.attempts'), tr('sales.col.amount'), tr('sales.col.mismatch'), tr('sales.col.mismatchReceived'), tr('sales.col.refundsDone'), tr('sales.col.refundsOpen'), tr('sales.col.refundsRejected')].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...op.byProvider.map((g) => h('tr', { 'data-provider': g.provider },
          h('td', {}, providerLabel(g.provider, null)),
          h('td', { class: 'num' }, g.attempts),
          h('td', { class: 'num' }, formatVnd(g.amount)),
          h('td', { class: 'num' }, g.mismatchAttempts),
          h('td', { class: 'num' }, formatVnd(g.mismatchReceivedAmount)),
          h('td', { class: 'num' }, `${formatVnd(g.refundsCompletedAmount)} (${g.refundsCompleted})`),
          h('td', { class: 'num' }, `${formatVnd(g.refundsOpenAmount)} (${g.refundsOpen})`),
          h('td', { class: 'num' }, `${formatVnd(g.refundsRejectedAmount)} (${g.refundsRejected})`))))),
      h('p', { 'data-fact': 'gateway-collected' }, tr('sum.collected'),
        h('strong', {}, formatVnd(s.gatewayCollectedAmount)),
        ` = ${formatVnd(t.gatewayAmount)} + ${formatVnd(op.totals.amount + op.totals.mismatchReceivedAmount)}`)) : null,
    h('section', { class: 'card', 'aria-label': tr('sum.byType') },
      h('h3', {}, tr('sum.byType')),
      s.byTicketType.length ? h('table', { class: 'grid', 'data-by': 'ticket-type' },
        h('thead', {}, h('tr', {}, ...[tr('common.ticketType'), tr('sales.col.eventShow'), tr('sales.col.tickets'), tr('sales.col.ticketsRefunded'), tr('sales.col.ticketMoney'), tr('sales.col.discount'), tr('sales.col.serviceFee'), tr('sales.col.refunded'), tr('sales.col.remaining')].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...s.byTicketType.map((g) => h('tr', { 'data-type': g.ticketTypeId },
          h('td', {}, g.ticketTypeName),
          h('td', {}, clamp(h('div', {}), 1, g.eventTitle ?? g.eventId.slice(0, 8)), clamp(h('div', { class: 'muted small' }), 1, showLine(g.showName, g.showStartsAt))),
          h('td', { class: 'num' }, g.tickets),
          h('td', { class: 'num' }, g.ticketsRefunded),
          h('td', { class: 'num' }, formatVnd(g.unitPriceAmount)),
          h('td', { class: 'num' }, formatVnd(g.discountAmount)),
          h('td', { class: 'num' }, formatVnd(g.serviceFeeAmount)),
          h('td', { class: 'num' }, formatVnd(g.refundedAmount)),
          h('td', { class: 'num' }, formatVnd(g.netAmount))))))
        : h('p', { class: 'muted small' }, tr('sum.noTickets')),
      s.byTicketTypeTruncated ? h('p', { class: 'muted small' }, tr('sum.truncated')) : null,
      h('p', { class: 'muted small' }, tr('sum.byTypeNote'))));
}

export interface SalesViewHooks {
  /** Saves the CSV (default: a download link made in script). */
  save?: (name: string, blob: Blob) => void;
  /** The api answered UNAUTHENTICATED: the page signs the staff out. */
  onUnauthenticated?: () => void;
  now?: () => Date;
}

const columns = () => [t('sales.col.paidAt'), t('sales.col.orderCode'), t('sales.col.buyer'), t('sales.col.eventShow'), t('sales.col.typeSeat'), t('sales.col.unitPrice'),
  t('sales.col.gatewayMethod'), t('sales.col.txn'), t('common.status')];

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
      h('button', { type: 'button', class: 'secondary', 'data-act': 'retry', onclick: retry }, t('common.retry'))));
  };
  const loading = (text: string) => h('p', { class: 'muted', 'data-state': 'loading', role: 'status' }, text);

  // ----- summary -----
  const summaryBox = h('div', { 'aria-live': 'polite' });
  const loadSummary = async (): Promise<void> => {
    summaryBox.replaceChildren(loading(t('sales.loadingSum')));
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
    csvNote.textContent = t('sales.csvMaking');
    try {
      const blob = await api.blob(salesCsvPath(filter));
      const d = (hooks.now?.() ?? new Date()).toISOString().slice(0, 10).replaceAll('-', '');
      (hooks.save ?? saveBlob)(`doi-soat-ban-ve-${d}.csv`, blob);
      csvNote.textContent = t('sales.csvDone');
    } catch (e) {
      if (isUnauthenticated(e)) hooks.onUnauthenticated?.();
      csvNote.className = 'small err-text';
      csvNote.textContent = errorMessage(e);
    } finally {
      csvBtn.disabled = false;
    }
  } }, t('sales.csv'));

  // ----- rows -----
  const tbody = h('tbody', {});
  const table = h('table', { class: 'grid', 'data-sales': true }, h('thead', {}, h('tr', {}, ...columns().map((x) => h('th', {}, x)))), tbody);
  const listBox = h('div', { class: 'sales-scroll', 'aria-live': 'polite' });
  const moreBox = h('div', { class: 'row' });
  let shown = 0;
  const loadPage = async (cursor: string): Promise<void> => {
    if (cursor) moreBox.replaceChildren(loading(t('sales.loadingMore')));
    else listBox.replaceChildren(loading(t('sales.loadingList')));
    try {
      const page = await api.call<{ items: SaleRow[]; nextCursor: string | null }>('GET', salesPath(filter, cursor));
      if (!cursor) {
        tbody.replaceChildren();
        shown = 0;
        listBox.replaceChildren(page.items.length ? table
          : h('p', { class: 'empty', 'data-state': 'empty' }, t('sales.empty'),
            // a search inside dates the user chose: the order may be outside them
            filter.q && !filter.defaultRange && (filter.from || filter.to) ? h('span', { 'data-fact': 'try-without-dates' }, t('sales.tryNoDates')) : null));
      }
      tbody.append(...page.items.map(saleRow));
      shown += page.items.length;
      const next = page.nextCursor;
      moreBox.replaceChildren();
      if (shown) moreBox.append(h('span', { class: 'muted small', 'data-fact': 'shown' }, next ? t('sales.shownSome', shown) : t('sales.shownAll', shown)));
      if (next) moreBox.append(h('button', { type: 'button', class: 'secondary', 'data-act': 'more', onclick: () => void loadPage(next) }, t('sales.more')));
    } catch (e) {
      fail(cursor ? moreBox : listBox, e, () => void loadPage(cursor));
    }
  };

  const el = h('div', { class: 'sales' },
    summaryBox,
    searchesAllTime(filter) ? h('p', { class: 'muted small', role: 'status', 'data-fact': 'all-time-search' },
      t('sales.allTime', SALES_DEFAULT_DAYS)) : null,
    h('div', { class: 'show-head' }, h('h3', {}, t('sales.list')), h('div', { class: 'row' }, csvNote, csvBtn)),
    h('p', { class: 'muted small' }, t('sales.listNote')),
    listBox, moreBox);
  return { el, ready: Promise.all([loadSummary(), loadPage('')]).then(() => undefined) };
}

/** What the two dates filter: the payment time, or the order's creation time for a status of unpaid orders (as the api does). */
export function salesDateHint(status: string): string {
  const by = UNPAID_STATUSES.includes(status) ? t('sales.byCreated') : t('sales.byPaid');
  return t('sales.dateHint', by, SALES_DEFAULT_DAYS);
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
  const events: [string, string][] = [['', t('sales.allEvents')], ...o.events.map((e): [string, string] => [e.id, e.title])];
  if (filter.eventId && !o.events.some((e) => e.id === filter.eventId)) events.push([filter.eventId, t('sales.eventN', filter.eventId.slice(0, 8))]);
  const shows: [string, string][] = [['', filter.eventId ? t('sales.allShows') : t('sales.pickEventFirst')],
    ...o.shows.map((s, i): [string, string] => [s.id, `${s.name?.trim() || t('common.showN', i + 1)} · ${formatVnTime(s.startsAt)}`])];
  if (filter.showId && !o.shows.some((s) => s.id === filter.showId)) shows.push([filter.showId, t('common.showN', filter.showId.slice(0, 8))]);
  const hint = h('p', { class: 'muted small', 'data-fact': 'date-hint' }, salesDateHint(filter.status));
  const form = h('form', { class: 'card sales-filter', 'aria-label': t('sales.filterLabel') },
    h('div', { class: 'sales-filter-grid' },
      select('eventId', t('sales.f.event'), events, filter.eventId),
      select('showId', t('common.show'), shows, filter.showId),
      select('provider', t('sales.f.provider'), salesProviders(), filter.provider),
      select('status', t('common.status'), salesStatuses(), filter.status),
      input('from', t('common.fromDay'), { type: 'date', value: filter.from }),
      input('to', t('common.toDay'), { type: 'date', value: filter.to }),
      input('q', t('common.search'), { type: 'search', value: filter.q, placeholder: t('sales.qPh'), spellcheck: 'false', maxlength: '100' })),
    hint,
    h('div', { class: 'row' }, h('button', { type: 'submit' }, t('common.filter')), h('a', { href: '#/sales', class: 'button secondary' }, t('common.reset'))));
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
