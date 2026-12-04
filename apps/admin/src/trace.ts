// Event trace ("Truy vết", GO-API-131): GET /v1/admin/trace, the event log service's answer for one identifier
// (order id / code, customer, gateway transaction, admission jti, request id, device, IP): every event the
// services published about it, in time order. Read-only. Payloads arrive masked (e-mail, phone, secrets) and are
// shown as text only (textContent, never innerHTML).
import { type AdminApi, ApiError } from './api.js';
import { h } from './dom.js';
import { errorMessage } from './format.js';

export type TraceKind = 'id' | 'orderCode' | 'orderId' | 'customerId' | 'txn' | 'jti' | 'requestId' | 'deviceHash' | 'ip';

export const TRACE_KINDS: [TraceKind | 'auto', string][] = [
  ['auto', 'Tự nhận diện'], ['id', 'UUID bất kỳ (đơn, khách, vé, lần thanh toán)'], ['orderCode', 'Mã đơn (DT…)'], ['orderId', 'ID đơn hàng (UUID)'], ['customerId', 'ID khách hàng (UUID)'],
  ['txn', 'Mã giao dịch cổng thanh toán'], ['jti', 'Lượt vào phòng chờ (jti)'], ['requestId', 'Request ID'],
  ['deviceHash', 'Thiết bị (device hash)'], ['ip', 'Địa chỉ IP'],
];

/** The page's filter, as it is in the hash: `from` / `to` are days (YYYY-MM-DD, Vietnam time, both included). */
export interface TraceFilter { kind: TraceKind | 'auto'; q: string; from: string; to: string }

export const EMPTY_TRACE_FILTER: TraceFilter = { kind: 'auto', q: '', from: '', to: '' };

/** How many events one search shows (the api allows 1000). */
export const TRACE_LIMIT = 500;

export interface TraceItem {
  ts: string; source: string; service: string; type: string; topic: string; partition: number; offset: number;
  status: string; errorCode: string; durationMs: number; requestId: string; orderId: string; orderCode: string;
  customerId: string; attemptId: string; provider: string; providerTxnId: string; providerRef: string; admissionJti: string;
  queueId: string; eventId: string; showId: string; seatId: string; ticketId: string; ip: string; deviceHash: string;
  payload: unknown;
}
export interface TraceLinks { orderIds: string[]; orderCodes: string[]; customerIds: string[]; attemptIds: string[]; ticketIds: string[] }
export interface TraceResponse { items: TraceItem[]; truncated: boolean; from: string; to: string; links: TraceLinks; matched?: string[] }

const DAY_RE = /^\d{4}-\d{2}-\d{2}$/;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const ORDER_CODE_RE = /^DT\d{6}[0-9A-Z]{6}$/i;
const IPV4_RE = /^(\d{1,3}\.){3}\d{1,3}$/;
const IPV6_RE = /^[0-9a-f:]+:[0-9a-f:.]*$/i;

/**
 * What an identifier typed without a kind is: an order code (DT…), an IP, else a gateway transaction id. A UUID
 * alone does not say what it names: it is looked up as an order, a customer, a ticket or a payment attempt
 * (kind `id`, one query) and the answer says which it was.
 */
export function detectKind(q: string): TraceKind {
  const v = q.trim();
  if (ORDER_CODE_RE.test(v)) return 'orderCode';
  if (UUID_RE.test(v)) return 'id';
  if (IPV4_RE.test(v) || (v.includes(':') && IPV6_RE.test(v))) return 'ip';
  return 'txn';
}

/** The kind a filter searches by (auto resolved). */
export const traceKind = (f: TraceFilter): TraceKind => (f.kind === 'auto' ? detectKind(f.q) : f.kind);

/** 00:00 Vietnam time of `day` plus `addDays`, as RFC 3339 (+07:00); null for a day that does not exist. */
function vnDayStart(day: string, addDays = 0): string | null {
  if (!DAY_RE.test(day)) return null;
  const t = Date.parse(`${day}T00:00:00Z`);
  if (Number.isNaN(t)) return null;
  const d = new Date(t + addDays * 86_400_000);
  if (addDays === 0 && d.toISOString().slice(0, 10) !== day) return null;
  return `${d.toISOString().slice(0, 10)}T00:00:00+07:00`;
}

/** The filter out of a hash query: anything not understood is dropped. */
export function traceFilterFromParams(p: URLSearchParams): TraceFilter {
  const get = (k: string) => (p.get(k) ?? '').trim();
  const kind = TRACE_KINDS.some(([v]) => v === get('kind')) ? (get('kind') as TraceFilter['kind']) : 'auto';
  const day = (k: string) => (vnDayStart(get(k)) ? get(k) : '');
  return { kind, q: get('q').slice(0, 128), from: day('from'), to: day('to') };
}

/** `#/trace?…` for a filter (empty fields and kind=auto left out). */
export function traceHash(f: Partial<TraceFilter>): string {
  const q = new URLSearchParams();
  if (f.kind && f.kind !== 'auto') q.set('kind', f.kind);
  for (const k of ['q', 'from', 'to'] as const) if (f[k]) q.set(k, f[k]!);
  const s = q.toString();
  return s ? `#/trace?${s}` : '#/trace';
}

/** What is wrong with a filter before it is sent (the api would answer 400); null when it is fine. '' = nothing to search yet. */
export function traceFilterProblem(f: TraceFilter): string | null {
  const q = f.q.trim();
  if (!q) return '';
  const kind = traceKind(f);
  if ((kind === 'id' || kind === 'orderId' || kind === 'customerId') && !UUID_RE.test(q)) return 'Mã này phải là một UUID (ví dụ 0f8fad5b-d9cb-469f-a165-70867728950e).';
  if (kind === 'orderCode' && !/^[0-9A-Z]{6,32}$/i.test(q)) return 'Mã đơn chỉ gồm chữ và số (ví dụ DT261204TFFZQK).';
  if (kind === 'ip' && !(IPV4_RE.test(q) || IPV6_RE.test(q))) return 'Địa chỉ IP chưa đúng (ví dụ 203.0.113.9).';
  if (['txn', 'jti', 'requestId', 'deviceHash'].includes(kind) && !/^[A-Za-z0-9._:-]{1,128}$/.test(q)) {
    return 'Mã chỉ gồm chữ, số và các dấu . _ : - (tối đa 128 ký tự).';
  }
  if ((kind === 'ip' || kind === 'deviceHash') && !f.from) return 'Tìm theo IP hoặc thiết bị cần chọn "Từ ngày".';
  if (f.from && f.to && f.from > f.to) return '"Đến ngày" phải từ "Từ ngày" trở đi.';
  return null;
}

/** The api path of a filter (the days become instants; `to` is the end of that day). */
export function tracePath(f: TraceFilter): string {
  const q = new URLSearchParams();
  const kind = traceKind(f);
  q.set(kind, kind === 'orderCode' ? f.q.trim().toUpperCase() : f.q.trim());
  const from = f.from ? vnDayStart(f.from) : null;
  const to = f.to ? vnDayStart(f.to, 1) : null;
  if (from) q.set('from', from);
  if (to) q.set('to', to);
  q.set('limit', String(TRACE_LIMIT));
  return `/v1/admin/trace?${q.toString()}`;
}

/** Event types in words; a type not listed is shown as it is. */
export const EVENT_LABEL: Record<string, string> = {
  'order.created': 'Tạo đơn hàng',
  'order.paid': 'Đơn đã thanh toán',
  'order.cancelled': 'Huỷ đơn',
  'order.expired': 'Đơn hết hạn giữ chỗ',
  'order.refunded': 'Hoàn tiền toàn bộ đơn',
  'order.partially_refunded': 'Hoàn tiền một phần đơn',
  'order.late_payment_refunded': 'Hoàn tiền do thanh toán trễ',
  'refund.approved': 'Duyệt hoàn tiền',
  'refund.completed': 'Hoàn tiền xong',
  'refund.failed': 'Hoàn tiền thất bại',
  'payment.attempt_failed': 'Thanh toán thất bại',
  'payment.incident_opened': 'Mở sự cố thanh toán',
  'tickets.issued': 'Xuất vé',
  'ticket.voided': 'Huỷ vé',
  'ticket.checked_in': 'Soát vé vào cổng',
  'checkin.duplicate_detected': 'Phát hiện quét trùng vé',
  'email.sent': 'Đã gửi email vé',
  'email.failed': 'Gửi email vé thất bại',
  'identity.customer.state': 'Cập nhật tài khoản khách',
  'catalog.event.state': 'Cập nhật sự kiện',
  'catalog.event.cancelled': 'Huỷ sự kiện',
  'catalog.show.cancelled': 'Huỷ suất diễn',
  'catalog.event.sale_stopped': 'Ngừng bán',
  'catalog.event.sale_resumed': 'Mở bán lại',
  'waitingroom.session.state': 'Cập nhật phòng chờ',
  'waitingroom.admission.revoked': 'Thu hồi lượt vào phòng chờ',
  'waitingroom.customer.revoked': 'Thu hồi lượt vào của khách',
  'inventory.availability': 'Cập nhật số vé còn',
};

export const eventLabel = (type: string): string => EVENT_LABEL[type] ?? (type || '(không rõ loại)');

const p2 = (n: number) => String(n).padStart(2, '0');

/** "10:02:03.123 · 04/12/2026" in Vietnam time (a trace needs the seconds); '—' when unreadable. */
export function formatVnInstant(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '—';
  const d = new Date(t + 7 * 3600_000);
  return `${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}:${p2(d.getUTCSeconds())}.${String(d.getUTCMilliseconds()).padStart(3, '0')}`
    + ` · ${p2(d.getUTCDate())}/${p2(d.getUTCMonth() + 1)}/${d.getUTCFullYear()}`;
}

const BAD_STATUS = /^(FAILED|ERROR|CANCELLED|EXPIRED|BLOCKED|REVOKED)$/;

function statusCell(it: TraceItem): HTMLElement {
  const failed = it.errorCode !== '' || BAD_STATUS.test(it.status) || /failed|duplicate/.test(it.type);
  return h('td', {},
    it.status ? h('span', { class: `badge ${failed ? 'badge-cancelled' : ''}`.trim(), 'data-status': it.status }, it.status) : (it.errorCode ? null : '—'),
    it.errorCode ? h('div', { class: 'small err-text', 'data-fact': 'error-code' }, `Mã lỗi: ${it.errorCode}`) : null);
}

const ID_FIELDS: [keyof TraceItem, string][] = [
  ['orderId', 'Đơn'], ['orderCode', 'Mã đơn'], ['customerId', 'Khách'], ['attemptId', 'Lần thanh toán'], ['provider', 'Cổng'],
  ['providerTxnId', 'Mã giao dịch'], ['providerRef', 'Mã gửi cổng'], ['admissionJti', 'Lượt vào (jti)'], ['queueId', 'Phòng chờ'],
  ['eventId', 'Sự kiện'], ['showId', 'Suất'], ['seatId', 'Ghế'], ['ticketId', 'Vé'], ['requestId', 'Request'], ['ip', 'IP'],
  ['deviceHash', 'Thiết bị'],
];

/** The payload as indented JSON text. */
export function payloadText(payload: unknown): string {
  if (typeof payload === 'string') return payload;
  try {
    return JSON.stringify(payload, null, 2) ?? '';
  } catch {
    return String(payload);
  }
}

function traceRow(it: TraceItem): HTMLElement {
  const ids = ID_FIELDS.filter(([k]) => it[k] !== '' && it[k] !== undefined && it[k] !== null);
  return h('tr', { 'data-trace': `${it.topic}/${it.partition}@${it.offset}`, 'data-type': it.type },
    h('td', { class: 'small trace-time' }, formatVnInstant(it.ts)),
    h('td', {}, it.service || '—', it.source && it.source !== 'domain' ? h('div', { class: 'muted small' }, it.source) : null),
    h('td', {}, eventLabel(it.type), EVENT_LABEL[it.type] ? h('div', { class: 'muted small' }, h('code', {}, it.type)) : null),
    statusCell(it),
    h('td', {},
      h('details', { class: 'trace-detail' },
        h('summary', {}, 'Chi tiết'),
        h('dl', { class: 'trace-ids small' }, ...ids.flatMap(([k, label]) => [h('dt', {}, label), h('dd', {}, h('code', {}, String(it[k])))]),
          h('dt', {}, 'Kafka'), h('dd', {}, h('code', {}, `${it.topic} / ${it.partition} @ ${it.offset}`))),
        h('pre', { class: 'trace-payload', 'data-payload': true }, payloadText(it.payload)))));
}

/** What a UUID looked up without a kind turned out to be, in words. */
export const MATCHED_LABEL: Record<string, string> = {
  orderId: 'ID đơn hàng', customerId: 'ID khách hàng', ticketId: 'ID vé', attemptId: 'ID lần thanh toán',
};

const isUnauthenticated = (e: unknown) => e instanceof ApiError && e.code === 'UNAUTHENTICATED';

export interface TraceViewHooks { onUnauthenticated?: () => void }

function linksLine(links: TraceLinks, f: TraceFilter): HTMLElement | null {
  const kind = traceKind(f);
  const q = f.q.trim().toLowerCase();
  const out: HTMLElement[] = [];
  const add = (k: TraceKind, label: string, ids: string[]) => {
    for (const id of ids.slice(0, 5)) {
      if ((k === kind || kind === 'id') && id.toLowerCase() === q) continue;
      out.push(h('a', { href: traceHash({ kind: k, q: id, from: f.from, to: f.to }), 'data-link': k }, `${label} ${id.length > 13 ? `${id.slice(0, 8)}…` : id}`));
    }
  };
  add('orderId', 'đơn', links.orderIds);
  add('customerId', 'khách', links.customerIds);
  if (!out.length) return null;
  return h('p', { class: 'small', 'data-fact': 'links' }, 'Truy vết tiếp: ', ...out.flatMap((a, i) => (i ? [' · ', a] : [a])));
}

/**
 * The timeline of one filter. It paints "Đang tải…" at once; `ready` resolves when the answer is painted
 * (events, "nothing found" or the error with "Thử lại").
 */
export function traceView(api: AdminApi, filter: TraceFilter, hooks: TraceViewHooks = {}): { el: HTMLElement; ready: Promise<void> } {
  const problem = traceFilterProblem(filter);
  if (problem === '') {
    return { el: h('div', { class: 'trace' }, h('p', { class: 'empty', 'data-state': 'idle' },
      'Nhập mã đơn, ID đơn, ID khách, mã giao dịch, jti, IP… rồi bấm "Truy vết" để xem mọi sự kiện liên quan theo thứ tự thời gian.')), ready: Promise.resolve() };
  }
  if (problem) {
    return { el: h('div', { class: 'trace' }, h('p', { class: 'flash flash-warn', role: 'alert', 'data-state': 'invalid' }, problem)), ready: Promise.resolve() };
  }
  const box = h('div', { 'aria-live': 'polite' });
  const load = async (): Promise<void> => {
    box.replaceChildren(h('p', { class: 'muted', 'data-state': 'loading', role: 'status' }, 'Đang tải dòng sự kiện…'));
    try {
      const res = await api.call<TraceResponse>('GET', tracePath(filter));
      if (!res.items.length) {
        box.replaceChildren(h('p', { class: 'empty', 'data-state': 'empty' },
          `Không có sự kiện nào cho mã này từ ${formatVnInstant(res.from)} đến ${formatVnInstant(res.to)}. `
          + 'Kiểm tra loại mã, hoặc nới khoảng ngày (không chọn ngày: 30 ngày gần nhất).'));
        return;
      }
      box.replaceChildren(
        h('p', { class: 'muted small', 'data-fact': 'count' }, res.truncated
          ? `Chỉ hiện ${res.items.length} sự kiện đầu tiên: thu hẹp khoảng ngày để xem phần sau.`
          : `${res.items.length} sự kiện, cũ nhất ở trên. Giờ Việt Nam.`),
        traceKind(filter) === 'id' && res.matched?.length
          ? h('p', { class: 'small', 'data-fact': 'matched' }, `Mã này khớp theo: ${res.matched.map((m) => MATCHED_LABEL[m] ?? m).join(', ')}.`) : '',
        linksLine(res.links, filter) ?? '',
        h('div', { class: 'sales-scroll' },
          h('table', { class: 'grid trace-table', 'data-trace-table': true },
            h('thead', {}, h('tr', {}, ...['Thời gian', 'Dịch vụ', 'Sự kiện', 'Trạng thái', 'Dữ liệu'].map((x) => h('th', {}, x)))),
            h('tbody', {}, ...res.items.map(traceRow)))));
    } catch (e) {
      if (isUnauthenticated(e)) hooks.onUnauthenticated?.();
      box.replaceChildren(h('div', { class: 'flash flash-err', role: 'alert', 'data-state': 'error' }, errorMessage(e), ' ',
        h('button', { type: 'button', class: 'secondary', 'data-act': 'retry', onclick: () => void load() }, 'Thử lại')));
    }
  };
  return { el: h('div', { class: 'trace' }, box), ready: load() };
}

/** The search form: one box, the kind of identifier (auto by default, with what auto would pick shown), the days. */
export function traceForm(filter: TraceFilter, onSubmit: (f: TraceFilter) => void): HTMLFormElement {
  const kindSel = h('select', { name: 'kind', 'aria-label': 'Loại mã' },
    ...TRACE_KINDS.map(([v, text]) => { const op = h('option', { value: v }, text); op.selected = v === filter.kind; return op; }));
  const qInput = h('input', { name: 'q', type: 'search', value: filter.q, placeholder: 'DT261204TFFZQK, UUID đơn / khách, mã giao dịch, IP…',
    'aria-label': 'Mã cần truy vết', spellcheck: 'false', autocomplete: 'off', maxlength: '128' });
  const detected = h('span', { class: 'muted small', 'data-fact': 'detected', role: 'status' });
  const kindText = (k: string) => TRACE_KINDS.find(([v]) => v === k)?.[1] ?? k;
  const paint = () => {
    detected.textContent = kindSel.value === 'auto' && qInput.value.trim() ? `Nhận diện: ${kindText(detectKind(qInput.value))}` : '';
  };
  kindSel.addEventListener('change', paint);
  qInput.addEventListener('input', paint);
  paint();
  const day = (name: string, label: string, value: string) => h('label', { class: 'field' },
    h('span', { class: 'field-label' }, label), h('input', { name, type: 'date', value }));
  const form = h('form', { class: 'card trace-filter', 'aria-label': 'Truy vết' },
    h('div', { class: 'trace-search' },
      h('label', { class: 'field' }, h('span', { class: 'field-label' }, 'Loại mã'), kindSel),
      h('label', { class: 'field trace-q' }, h('span', { class: 'field-label' }, 'Mã cần truy vết'), qInput),
      day('from', 'Từ ngày', filter.from), day('to', 'Đến ngày', filter.to)),
    h('p', { class: 'muted small' }, detected, ' Ngày theo giờ Việt Nam; không chọn ngày thì xem 30 ngày gần nhất. Email, số điện thoại trong dữ liệu đã được che.'),
    h('div', { class: 'row' }, h('button', { type: 'submit' }, 'Truy vết'), h('a', { href: '#/trace', class: 'button secondary' }, 'Đặt lại')));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = (name: string) => (form.elements.namedItem(name) as HTMLInputElement | HTMLSelectElement).value.trim();
    onSubmit({ kind: v('kind') as TraceFilter['kind'], q: v('q'), from: v('from'), to: v('to') });
  });
  return form;
}
