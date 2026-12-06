// Event trace ("Truy vết", GO-API-131): GET /v1/admin/trace, the event log service's answer for one identifier
// (order id / code, customer, gateway transaction, admission jti, request id, device, IP): every event the
// services published about it, in time order, interleaved with the audit records of phase 2: the HTTP requests
// (source http), the calls to and callbacks from the payment gateways (gateway) and the refusals and flags
// (limit). A filter by source hides rows without asking again. Read-only. Payloads arrive masked (e-mail, phone,
// secrets) and are shown as text only (textContent, never innerHTML).
import { type AdminApi, ApiError } from './api.js';
import { h } from './dom.js';
import { errorMessage } from './format.js';
import { lang, t, tKey } from './i18n.js';

export type TraceKind = 'id' | 'orderCode' | 'orderId' | 'customerId' | 'txn' | 'jti' | 'requestId' | 'deviceHash' | 'ip';

export const TRACE_KIND_KEYS: (TraceKind | 'auto')[] = ['auto', 'id', 'orderCode', 'orderId', 'customerId', 'txn', 'jti', 'requestId', 'deviceHash', 'ip'];

/** The kinds of identifier with their names in the page's language. */
export const traceKinds = (): [TraceKind | 'auto', string][] => TRACE_KIND_KEYS.map((k): [TraceKind | 'auto', string] => [k, tKey(`tk.${k}`) ?? k]);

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
/** A request id as the services write it: "host/random-000001" (chi), or the client's X-Request-Id. */
const REQUEST_ID_RE = /^[A-Za-z0-9._:/-]{1,128}$/;
const CHI_REQUEST_ID_RE = /^[A-Za-z0-9._-]+\/[A-Za-z0-9]+-\d{6,}$/;

/**
 * What an identifier typed without a kind is: an order code (DT…), an IP, a request id of the services
 * ("host/random-000001"), else a gateway transaction id. A UUID alone does not say what it names: it is looked up
 * as an order, a customer, a ticket or a payment attempt (kind `id`, one query) and the answer says which it was.
 */
export function detectKind(q: string): TraceKind {
  const v = q.trim();
  if (ORDER_CODE_RE.test(v)) return 'orderCode';
  if (UUID_RE.test(v)) return 'id';
  if (IPV4_RE.test(v) || (v.includes(':') && IPV6_RE.test(v))) return 'ip';
  if (CHI_REQUEST_ID_RE.test(v)) return 'requestId';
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
  const kind = (TRACE_KIND_KEYS as string[]).includes(get('kind')) ? (get('kind') as TraceFilter['kind']) : 'auto';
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
  if ((kind === 'id' || kind === 'orderId' || kind === 'customerId') && !UUID_RE.test(q)) return t('trace.p.uuid');
  if (kind === 'orderCode' && !/^[0-9A-Z]{6,32}$/i.test(q)) return t('trace.p.orderCode');
  if (kind === 'ip' && !(IPV4_RE.test(q) || IPV6_RE.test(q))) return t('trace.p.ip');
  if (kind === 'requestId' && !REQUEST_ID_RE.test(q)) return t('trace.p.requestId');
  if (['txn', 'jti', 'deviceHash'].includes(kind) && !/^[A-Za-z0-9._:-]{1,128}$/.test(q)) {
    return t('trace.p.code');
  }
  if ((kind === 'ip' || kind === 'deviceHash') && !f.from) return t('trace.p.needFrom');
  if (f.from && f.to && f.from > f.to) return t('common.datesOrder');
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

/** Event types in words (i18n `ev.<type>`); a type not listed is shown as it is. */
const eventLabelOf = (type: string): string | undefined => (type ? tKey(`ev.${type}`) : undefined);

export const eventLabel = (type: string): string => eventLabelOf(type) ?? (type || t('trace.unknownType'));

const p2 = (n: number) => String(n).padStart(2, '0');

const dayEn = new Intl.DateTimeFormat('en-US', { timeZone: 'UTC', month: 'short', day: 'numeric', year: 'numeric' });

/** "10:02:03.123 · 04/12/2026" in Vietnam time (a trace needs the seconds; EN: "10:02:03.123 · Dec 4, 2026"); '—' when unreadable. */
export function formatVnInstant(iso: string): string {
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return '—';
  const d = new Date(ms + 7 * 3600_000);
  const clock = `${p2(d.getUTCHours())}:${p2(d.getUTCMinutes())}:${p2(d.getUTCSeconds())}.${String(d.getUTCMilliseconds()).padStart(3, '0')}`;
  if (lang() === 'en') return `${clock} · ${dayEn.format(d)}`;
  return `${clock} · ${p2(d.getUTCDate())}/${p2(d.getUTCMonth() + 1)}/${d.getUTCFullYear()}`;
}

const BAD_STATUS = /^(FAILED|ERROR|CANCELLED|EXPIRED|BLOCKED|REVOKED|REFUSED|FLAGGED|FAIL|UNAVAILABLE|REJECTED_SIGNATURE|AMOUNT_MISMATCH|NOT_FOUND|MANUAL_REQUIRED)$/;

/** The sources of a row: the domain events and the three kinds of audit record. */
export type TraceSource = 'domain' | 'http' | 'gateway' | 'limit';
const SOURCES: TraceSource[] = ['domain', 'http', 'gateway', 'limit'];
/** A source in words. */
export const sourceLabel = (src: TraceSource): string => t(`src.${src}` as const);
/** The source of a row as the page groups it (a source the page does not know counts as a domain event). */
export const sourceOf = (it: TraceItem): TraceSource => (SOURCES.includes(it.source as TraceSource) ? (it.source as TraceSource) : 'domain');

/** Whether a row tells of something that went wrong: an HTTP status from 400, a bad result, an error code. */
export function isFailure(it: TraceItem): boolean {
  switch (sourceOf(it)) {
    case 'http':
      return Number(it.status) >= 400;
    case 'gateway': // a gateway's result code is not an error by itself ("00" is success)
      return BAD_STATUS.test(it.status);
    case 'limit':
      return it.status !== 'PASS';
    default:
      return it.errorCode !== '' || BAD_STATUS.test(it.status) || /failed|duplicate/.test(it.type);
  }
}

function statusCell(it: TraceItem): HTMLElement {
  const failed = isFailure(it);
  const src = sourceOf(it);
  const codeLabel = src === 'gateway' ? t('trace.gwCode') : t('trace.errCode');
  return h('td', {},
    it.status ? h('span', { class: `badge ${failed ? 'badge-cancelled' : ''}`.trim(), 'data-status': it.status }, src === 'http' ? `HTTP ${it.status}` : it.status) : (it.errorCode ? null : '—'),
    it.errorCode ? h('div', { class: `small ${failed ? 'err-text' : 'muted'}`, 'data-fact': 'error-code' }, `${codeLabel}: ${it.errorCode}`) : null,
    src !== 'domain' && it.durationMs > 0 ? h('div', { class: 'muted small', 'data-fact': 'duration' }, formatMs(it.durationMs)) : null);
}

/** "34 ms", "1,2 s" (EN "1.2 s"). */
export function formatMs(ms: number): string {
  if (ms < 1000) return `${ms} ms`;
  const s = (ms / 1000).toFixed(1);
  return `${lang() === 'en' ? s : s.replace('.', ',')} s`;
}

/** What a gateway record did, in words. */
const gatewayOpLabel = (op: string): string | undefined => (op ? tKey(`gwop.${op}`) : undefined);

/** The rules of the limit records, in words; a flag rule (wr.flag.X, risk.flag.X) keeps its rule name. */
export function limitRuleLabel(rule: string): string {
  const known = rule ? tKey(`lrule.${rule}`) : undefined;
  if (known) return known;
  if (rule.startsWith('wr.flag.')) return t('lrule.wrFlag', rule.slice('wr.flag.'.length));
  if (rule.startsWith('risk.flag.')) return t('lrule.riskFlag', rule.slice('risk.flag.'.length));
  return rule || t('lrule.unknown');
}

const limitStatusLabel = (s: string): string => (s ? tKey(`lstatus.${s}`) : undefined) ?? s;

/**
 * The "what happened" cell of a row: a title and, for the audit records, one line of facts.
 *   http     "POST /v1/me/orders" · "HTTP 201 · 34 ms"
 *   gateway  "Cổng báo kết quả (IPN)" · "VNPAY · APPLIED · mã 00 · chữ ký hợp lệ · 40 ms"
 *   limit    "Vượt giới hạn theo tài khoản ở phòng chờ" · "wr.account_limit · từ chối · RATE_LIMITED"
 */
export function describeItem(it: TraceItem): { title: string; sub: string; code: string } {
  const payload = (it.payload && typeof it.payload === 'object' ? it.payload : {}) as Record<string, unknown>;
  const ms = it.durationMs > 0 ? formatMs(it.durationMs) : '';
  switch (sourceOf(it)) {
    case 'http':
      return { title: it.type || t('trace.unknownPath'), sub: [it.status ? `HTTP ${it.status}` : '', it.errorCode, ms].filter(Boolean).join(' · '), code: '' };
    case 'gateway': {
      const op = typeof payload.operation === 'string' ? payload.operation : it.type.split('.').slice(1).join('.');
      const sig = payload.signatureValid === true ? t('trace.sigOk') : payload.signatureValid === false ? t('trace.sigBad') : '';
      return { title: gatewayOpLabel(op) ?? (op || it.type),
        sub: [it.provider, it.status, it.errorCode ? t('trace.code', it.errorCode) : '', sig, ms].filter(Boolean).join(' · '), code: it.type };
    }
    case 'limit':
      return { title: limitRuleLabel(it.type), sub: [it.type, limitStatusLabel(it.status), it.errorCode].filter(Boolean).join(' · '), code: '' };
    default:
      return { title: eventLabel(it.type), sub: '', code: eventLabelOf(it.type) ? it.type : '' };
  }
}

const ID_FIELDS: (keyof TraceItem)[] = ['orderId', 'orderCode', 'customerId', 'attemptId', 'provider', 'providerTxnId', 'providerRef',
  'admissionJti', 'queueId', 'eventId', 'showId', 'seatId', 'ticketId', 'requestId', 'ip', 'deviceHash'];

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
  const ids = ID_FIELDS.filter((k) => it[k] !== '' && it[k] !== undefined && it[k] !== null);
  const src = sourceOf(it);
  const d = describeItem(it);
  return h('tr', { 'data-trace': `${it.topic}/${it.partition}@${it.offset}`, 'data-type': it.type, 'data-source': src, class: `trace-src-${src}` },
    h('td', { class: 'small trace-time' }, formatVnInstant(it.ts)),
    h('td', {}, it.service || '—', src !== 'domain' ? h('div', { class: 'muted small', 'data-fact': 'source' }, sourceLabel(src)) : null),
    h('td', { 'data-fact': 'what' }, src === 'http' ? h('code', {}, d.title) : d.title,
      d.sub ? h('div', { class: 'muted small', 'data-fact': 'what-sub' }, d.sub) : null,
      d.code ? h('div', { class: 'muted small' }, h('code', {}, d.code)) : null),
    statusCell(it),
    h('td', {},
      h('details', { class: 'trace-detail' },
        h('summary', {}, t('trace.details')),
        h('dl', { class: 'trace-ids small' }, ...ids.flatMap((k) => [h('dt', {}, tKey(`tid.${k}`) ?? k), h('dd', {}, h('code', {}, String(it[k])))]),
          h('dt', {}, 'Kafka'), h('dd', {}, h('code', {}, `${it.topic} / ${it.partition} @ ${it.offset}`))),
        h('pre', { class: 'trace-payload', 'data-payload': true }, payloadText(it.payload)))));
}

/** What a UUID looked up without a kind turned out to be, in words. */
const matchedLabel = (m: string): string => tKey(`tmatch.${m}`) ?? m;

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
  add('orderId', t('trace.linkOrder'), links.orderIds);
  add('customerId', t('trace.linkCustomer'), links.customerIds);
  if (!out.length) return null;
  return h('p', { class: 'small', 'data-fact': 'links' }, t('trace.next'), ...out.flatMap((a, i) => (i ? [' · ', a] : [a])));
}

/**
 * The timeline of one filter. It paints "Đang tải…" at once; `ready` resolves when the answer is painted
 * (events, "nothing found" or the error with "Thử lại").
 */
export function traceView(api: AdminApi, filter: TraceFilter, hooks: TraceViewHooks = {}): { el: HTMLElement; ready: Promise<void> } {
  const problem = traceFilterProblem(filter);
  if (problem === '') {
    return { el: h('div', { class: 'trace' }, h('p', { class: 'empty', 'data-state': 'idle' },
      t('trace.idle'))), ready: Promise.resolve() };
  }
  if (problem) {
    return { el: h('div', { class: 'trace' }, h('p', { class: 'flash flash-warn', role: 'alert', 'data-state': 'invalid' }, problem)), ready: Promise.resolve() };
  }
  const box = h('div', { 'aria-live': 'polite' });
  const load = async (): Promise<void> => {
    box.replaceChildren(h('p', { class: 'muted', 'data-state': 'loading', role: 'status' }, t('trace.loading')));
    try {
      const res = await api.call<TraceResponse>('GET', tracePath(filter));
      if (!res.items.length) {
        box.replaceChildren(h('p', { class: 'empty', 'data-state': 'empty' },
          t('trace.none', formatVnInstant(res.from), formatVnInstant(res.to))));
        return;
      }
      const rows = res.items.map((it) => ({ src: sourceOf(it), el: traceRow(it) }));
      const shown = h('span', { 'data-fact': 'shown' });
      box.replaceChildren(
        h('p', { class: 'muted small', 'data-fact': 'count' }, res.truncated
          ? t('trace.truncated', res.items.length)
          : t('trace.count', res.items.length)),
        sourceFilter(rows, shown),
        traceKind(filter) === 'id' && res.matched?.length
          ? h('p', { class: 'small', 'data-fact': 'matched' }, t('trace.matched', res.matched.map(matchedLabel).join(', '))) : '',
        linksLine(res.links, filter) ?? '',
        h('div', { class: 'sales-scroll' },
          h('table', { class: 'grid trace-table', 'data-trace-table': true },
            h('thead', {}, h('tr', {}, ...[t('common.time'), t('trace.col.service'), t('trace.col.event'), t('common.status'), t('trace.col.data')].map((x) => h('th', {}, x)))),
            h('tbody', {}, ...rows.map((r) => r.el)))));
    } catch (e) {
      if (isUnauthenticated(e)) hooks.onUnauthenticated?.();
      box.replaceChildren(h('div', { class: 'flash flash-err', role: 'alert', 'data-state': 'error' }, errorMessage(e), ' ',
        h('button', { type: 'button', class: 'secondary', 'data-act': 'retry', onclick: () => void load() }, t('common.retry'))));
    }
  };
  return { el: h('div', { class: 'trace' }, box), ready: load() };
}

/**
 * The filter by source above a timeline: one toggle per source that has rows, with its count. Nothing is asked
 * again: rows are hidden. With every source off the table is empty and the line says so. null when the answer has
 * one source only.
 */
function sourceFilter(rows: { src: TraceSource; el: HTMLElement }[], shown: HTMLElement): HTMLElement | '' {
  const counts = new Map<TraceSource, number>();
  for (const r of rows) counts.set(r.src, (counts.get(r.src) ?? 0) + 1);
  if (counts.size < 2) return '';
  const on = new Set<TraceSource>(counts.keys());
  const buttons = new Map<TraceSource, HTMLButtonElement>();
  const paint = () => {
    let n = 0;
    for (const r of rows) {
      r.el.hidden = !on.has(r.src);
      if (!r.el.hidden) n += 1;
    }
    for (const [src, b] of buttons) b.setAttribute('aria-pressed', String(on.has(src)));
    shown.textContent = n === rows.length ? '' : (n === 0 ? t('trace.allHidden') : t('trace.showing', n, rows.length));
  };
  for (const src of SOURCES) {
    if (!counts.has(src)) continue;
    const b = h('button', { type: 'button', class: 'trace-source', 'data-source-toggle': src, 'aria-pressed': 'true',
      onclick: () => { if (on.has(src)) on.delete(src); else on.add(src); paint(); } }, `${sourceLabel(src)} (${counts.get(src)})`);
    buttons.set(src, b);
  }
  const only = (src: TraceSource | null) => { on.clear(); for (const s of counts.keys()) if (!src || s === src) on.add(s); paint(); };
  return h('div', { class: 'trace-sources', role: 'group', 'aria-label': t('trace.bySource') },
    h('span', { class: 'muted small' }, t('trace.sources')), ...buttons.values(),
    h('button', { type: 'button', class: 'secondary trace-source-all', 'data-source-toggle': 'all', onclick: () => only(null) }, t('trace.showAll')),
    h('span', { class: 'muted small', role: 'status' }, shown));
}

/** The search form: one box, the kind of identifier (auto by default, with what auto would pick shown), the days. */
export function traceForm(filter: TraceFilter, onSubmit: (f: TraceFilter) => void): HTMLFormElement {
  const kinds = traceKinds();
  const kindSel = h('select', { name: 'kind', 'aria-label': t('trace.kind') },
    ...kinds.map(([v, text]) => { const op = h('option', { value: v }, text); op.selected = v === filter.kind; return op; }));
  const qInput = h('input', { name: 'q', type: 'search', value: filter.q, placeholder: t('trace.qPh'),
    'aria-label': t('trace.q'), spellcheck: 'false', autocomplete: 'off', maxlength: '128' });
  const detected = h('span', { class: 'muted small', 'data-fact': 'detected', role: 'status' });
  const kindText = (k: string) => kinds.find(([v]) => v === k)?.[1] ?? k;
  const paint = () => {
    detected.textContent = kindSel.value === 'auto' && qInput.value.trim() ? t('trace.detected', kindText(detectKind(qInput.value))) : '';
  };
  kindSel.addEventListener('change', paint);
  qInput.addEventListener('input', paint);
  paint();
  const day = (name: string, label: string, value: string) => h('label', { class: 'field' },
    h('span', { class: 'field-label' }, label), h('input', { name, type: 'date', value }));
  const form = h('form', { class: 'card trace-filter', 'aria-label': t('common.trace') },
    h('div', { class: 'trace-search' },
      h('label', { class: 'field' }, h('span', { class: 'field-label' }, t('trace.kind')), kindSel),
      h('label', { class: 'field trace-q' }, h('span', { class: 'field-label' }, t('trace.q')), qInput),
      day('from', t('common.fromDay'), filter.from), day('to', t('common.toDay'), filter.to)),
    h('p', { class: 'muted small' }, detected, t('trace.formNote')),
    h('div', { class: 'row' }, h('button', { type: 'submit' }, t('common.trace')), h('a', { href: '#/trace', class: 'button secondary' }, t('common.reset'))));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = (name: string) => (form.elements.namedItem(name) as HTMLInputElement | HTMLSelectElement).value.trim();
    onSubmit({ kind: v('kind') as TraceFilter['kind'], q: v('q'), from: v('from'), to: v('to') });
  });
  return form;
}
