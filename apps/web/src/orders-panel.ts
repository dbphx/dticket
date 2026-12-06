// "Quản lý vé" → "Đơn hàng" (GO-API-144): the buyer's orders, newest first (GET /v1/me/orders, keyset pages of 20
// with "Xem thêm"), each with its event / show, code, quantity, total, time and status. An order awaiting payment
// counts its hold down and offers "Thanh toán tiếp" (back to its checkout, which resumes the order from the tab's
// memo, checkout.ts init) and "Huỷ đơn" (asked first; POST …/cancel with an Idempotency-Key kept per intent, the
// checkout's scope `cancel:<id>`); a paid one "Xem vé" (the ticket tab, that show only). "Chi tiết" reads GET
// /v1/me/orders/{id}: the items, the payment attempts and the refunds.
import { ApiError, type Api } from './api.js';
import { clearOrder, readOrder } from './admission.js';
import { clamp } from './clamp.js';
import { countdown, formatDateTime, formatMoney, type Lang } from './format.js';
import { errorMessage, type Strings } from './i18n.js';
import { discardIntent, intentKey, keepsIntent } from './intent.js';
import { mascotEl } from './mascot.js';

export interface OrderSummary {
  orderId: string; code: string; status: string; eventId?: string; eventTitle: string; eventSlug: string;
  showId: string; showName: string; startsAt: string | null; venueName: string; quantity: number;
  total: string; refunded: string; createdAt: string; expiresAt: string | null; paidAt: string | null;
}
export interface OrderPage { items: OrderSummary[]; nextCursor: string | null }
interface OrderDetail {
  orderId: string; status: string;
  items: { name: string; seatLabel?: string | null; unitPrice: string }[];
  pricing: { total: string };
  payments: { method: string; status: string }[];
  refunds: { kind: string; status: string }[];
}

export const PAGE_SIZE = 20;
const PAID = new Set(['PAID', 'FULFILLED', 'PARTIALLY_REFUNDED']);

export interface OrdersPanelDeps {
  doc: Document;
  panel: HTMLElement;
  api: Api;
  t: Strings;
  lang: Lang;
  storage: Storage;
  /** "Huỷ đơn" asks first: true to cancel. `from`: the button that asked (the focus goes back to it on "no"). */
  confirm: (code: string, from: HTMLElement) => Promise<boolean>;
  /** A 401: the page signs the buyer in again (true: handled, stop here). */
  signedOut: (e: unknown) => boolean;
  /** "Xem vé": the ticket tab with this order's show. */
  viewTickets: (o: OrderSummary) => void;
  /** "Thanh toán tiếp": to the order's checkout. */
  resume: (o: OrderSummary) => void;
  now?: () => number;
}

export interface OrdersPanel {
  /** Loads the first page once (again after a failure). */
  load(): Promise<void>;
  /** Stops the hold countdown (the page is left). */
  stop(): void;
}

export function isOrderPage(x: unknown): x is OrderPage {
  const p = x as OrderPage | null;
  return !!p && typeof p === 'object' && Array.isArray(p.items) && (p.nextCursor === null || typeof p.nextCursor === 'string');
}

export function ordersPanel(d: OrdersPanelDeps): OrdersPanel {
  const { doc, panel, api, t, lang, storage } = d;
  const to = t.orders;
  const now = d.now ?? Date.now;
  const mk = <K extends keyof HTMLElementTagNameMap>(tag: K, cls = '', text = ''): HTMLElementTagNameMap[K] => {
    const e = doc.createElement(tag);
    if (cls) e.className = cls;
    if (text) e.textContent = text;
    return e;
  };
  const button = (cls: string, text: string, act: string) => {
    const b = mk('button', cls, text);
    b.type = 'button';
    b.dataset.act = act;
    return b;
  };

  const live = mk('p', 'sr-only');
  live.setAttribute('role', 'status');
  const list = mk('ul', 'orders');
  list.setAttribute('aria-label', to.listLabel);
  const loading = mk('p', 'muted', t.loading);
  const error = mk('p', 'error');
  error.setAttribute('role', 'alert');
  error.hidden = true;
  const retry = button('btn secondary', to.retry, 'retry');
  retry.hidden = true;
  const more = button('btn secondary more', to.more, 'more');
  more.hidden = true;
  panel.replaceChildren(live, loading, error, retry, list, more);

  let cursor: string | null = null;
  let loaded = false;
  let busy = false;
  let timer: ReturnType<typeof setInterval> | null = null;
  const rows = new Map<string, { o: OrderSummary; li: HTMLLIElement }>();

  const statusLabel = (s: string) => to.status[s] ?? s;
  const idSafe = (id: string) => id.replace(/[^a-zA-Z0-9_-]/g, '');

  function row(o: OrderSummary): HTMLLIElement {
    const li = mk('li', 'order');
    li.dataset.order = o.orderId;
    li.dataset.status = o.status;
    li.tabIndex = -1;
    const head = mk('div', 'ord-head');
    // the clamp sits on an inner span: a cut text gets role=button, which must not replace the heading role
    const title = mk('h2', 'ord-title');
    title.append(clamp(mk('span', 'ord-title-text'), 2, o.eventTitle || o.code));
    const badge = mk('span', `badge status-${o.status.toLowerCase().replace(/_/g, '-')}`, statusLabel(o.status));
    head.append(title, badge);
    li.append(head);
    const show = [o.showName, o.startsAt ? formatDateTime(o.startsAt, lang) : '', o.venueName].filter(Boolean).join(' · ');
    if (show) li.append(clamp(mk('p', 'ord-show'), 1, show));
    // the code and the amount are never cut: on a narrow screen the amount wraps to its own line
    const meta = mk('p', 'ord-meta');
    meta.append(mk('span', 'ord-code', to.code(o.code)), mk('strong', 'ord-total', `${to.qty(o.quantity)} · ${formatMoney(o.total)}`));
    li.append(meta);
    li.append(clamp(mk('p', 'ord-when muted'), 1, to.placedAt(formatDateTime(o.createdAt, lang))));
    if (o.refunded && o.refunded !== '0') li.append(mk('p', 'ord-refunded', to.refunded(formatMoney(o.refunded))));
    const pending = o.status === 'PENDING_PAYMENT' && !!o.expiresAt;
    if (pending) {
      const hold = mk('p', 'hold');
      hold.setAttribute('role', 'timer');
      hold.dataset.expires = o.expiresAt!;
      li.append(hold);
    }
    const err = mk('p', 'error');
    err.setAttribute('role', 'alert');
    err.hidden = true;
    li.append(err);
    const actions = mk('div', 'order-actions');
    if (pending) {
      const resume = button('btn primary', to.resume, 'resume');
      if (!o.eventSlug) resume.disabled = true;
      actions.append(resume, button('btn secondary danger-ghost', to.cancel, 'cancel'));
    } else if (PAID.has(o.status)) {
      actions.append(button('btn primary', to.viewTickets, 'tickets'));
    }
    const detailId = `order-detail-${idSafe(o.orderId)}`;
    const det = button('btn ghost', to.details, 'details');
    det.setAttribute('aria-expanded', 'false');
    det.setAttribute('aria-controls', detailId);
    actions.append(det);
    li.append(actions);
    const detail = mk('div', 'order-detail');
    detail.id = detailId;
    detail.hidden = true;
    li.append(detail);
    return li;
  }

  function put(o: OrderSummary): HTMLLIElement {
    const li = row(o);
    const had = rows.get(o.orderId);
    if (had) had.li.replaceWith(li);
    else list.append(li);
    rows.set(o.orderId, { o, li });
    return li;
  }

  /** The hold countdowns; a hold that ran out shows the order as expired (the api expires it on its own). */
  function tick(): void {
    let any = false;
    for (const { o, li } of rows.values()) {
      const hold = li.querySelector<HTMLElement>('.hold[data-expires]');
      if (!hold) continue;
      const left = Date.parse(hold.dataset.expires!) - now();
      if (!(left > 0)) {
        expire(o, li);
        continue;
      }
      any = true;
      hold.textContent = to.holdLeft(countdown(left));
    }
    if (!any) stop();
    else if (!timer) timer = setInterval(tick, 1000);
  }

  /**
   * A hold ran out: the row shows the order as expired in place (the same element: the focus and an open "Chi tiết"
   * stay); its pay / cancel buttons go, the focus moving to "Chi tiết" when it was on one of them.
   */
  function expire(o: OrderSummary, li: HTMLLIElement): void {
    const x = { ...o, status: 'EXPIRED', expiresAt: null };
    rows.set(o.orderId, { o: x, li });
    li.dataset.status = x.status;
    const badge = li.querySelector<HTMLElement>('.badge');
    if (badge) {
      badge.className = 'badge status-expired';
      badge.textContent = statusLabel(x.status);
    }
    li.querySelector('.hold')?.remove();
    const gone = [...li.querySelectorAll<HTMLButtonElement>('button[data-act="resume"], button[data-act="cancel"]')];
    const hadFocus = gone.some((b) => b === doc.activeElement);
    for (const b of gone) b.remove();
    if (hadFocus) li.querySelector<HTMLButtonElement>('button[data-act="details"]')?.focus();
  }

  function stop(): void {
    if (timer) clearInterval(timer);
    timer = null;
  }

  function showError(e: unknown): void {
    error.textContent = `${to.loadFailed} ${errorMessage(t, e)}`;
    error.hidden = false;
    retry.hidden = false;
  }

  async function page(): Promise<void> {
    if (busy) return;
    busy = true;
    error.hidden = true;
    retry.hidden = true;
    more.disabled = true;
    loading.hidden = false;
    const q = new URLSearchParams({ limit: String(PAGE_SIZE) });
    if (cursor) q.set('cursor', cursor);
    try {
      const r = await api.call<OrderPage>('GET', `/v1/me/orders?${q.toString()}`, { auth: true });
      if (!isOrderPage(r.data)) throw new ApiError(r.status, 'BAD_RESPONSE');
      const first = !loaded;
      loaded = true;
      let firstNew: HTMLLIElement | null = null;
      for (const o of r.data.items) {
        const li = put(o);
        firstNew ??= li;
      }
      cursor = r.data.nextCursor;
      more.hidden = !cursor;
      if (first && rows.size === 0) {
        panel.querySelector('.state')?.remove();
        const st = mk('div', 'state');
        st.append(mascotEl(doc, 'sleepy'), mk('p', 'empty muted', to.empty));
        list.after(st);
      }
      // "Xem thêm": the focus goes to the first order it brought (the button may be gone)
      if (!first && firstNew) firstNew.focus();
      tick();
    } catch (e) {
      if (d.signedOut(e)) return;
      showError(e);
    } finally {
      busy = false;
      more.disabled = false;
      loading.hidden = true;
    }
  }

  async function load(): Promise<void> {
    if (loaded) return;
    await page();
  }

  async function reread(o: OrderSummary): Promise<void> {
    try {
      const v = (await api.call<OrderDetail>('GET', `/v1/me/orders/${encodeURIComponent(o.orderId)}`, { auth: true })).data;
      put({ ...o, status: v.status, expiresAt: v.status === 'PENDING_PAYMENT' ? o.expiresAt : null });
    } catch {
      // the list keeps what it knew; the next visit reads it again
    }
  }

  async function cancel(o: OrderSummary, li: HTMLLIElement, from: HTMLElement): Promise<void> {
    if (!(await d.confirm(o.code, from))) return;
    const btns = [...li.querySelectorAll<HTMLButtonElement>('.order-actions button')];
    for (const b of btns) b.disabled = true;
    const err = li.querySelector<HTMLElement>('p.error')!;
    err.hidden = true;
    const scope = `cancel:${o.orderId}`;
    const key = intentKey(storage, scope, {});
    try {
      await api.call('POST', `/v1/me/orders/${encodeURIComponent(o.orderId)}/cancel`, { auth: true, headers: { 'idempotency-key': key } });
      discardIntent(storage, scope);
      // the checkout's memo of this order: nothing left to resume (a memo of another order of the event stays)
      if (o.eventSlug && readOrder(storage, o.eventSlug)?.orderId === o.orderId) clearOrder(storage, o.eventSlug);
      put({ ...o, status: 'CANCELLED', expiresAt: null }).focus();
      live.textContent = to.cancelled;
      tick();
    } catch (e) {
      if (!keepsIntent(e)) discardIntent(storage, scope);
      if (d.signedOut(e)) return;
      if (e instanceof ApiError && e.code === 'ORDER_NOT_PENDING') {
        // paid, expired or cancelled meanwhile: show what it is now
        await reread(o);
        rows.get(o.orderId)?.li.focus();
        return;
      }
      err.textContent = errorMessage(t, e);
      err.hidden = false;
      for (const b of btns) b.disabled = false;
    }
  }

  function renderDetail(box: HTMLElement, v: OrderDetail): void {
    const sec = (title: string, ...kids: Node[]) => {
      const s = mk('section', 'detail-sec');
      s.append(mk('h3', '', title), ...kids);
      return s;
    };
    const items = mk('ul', 'detail-items');
    for (const it of v.items) {
      const li = mk('li');
      li.append(clamp(mk('span', 'detail-name'), 1, [it.name, it.seatLabel].filter(Boolean).join(' · ')), mk('span', 'detail-price', formatMoney(it.unitPrice)));
      items.append(li);
    }
    const total = mk('p', 'detail-total');
    total.append(mk('span', '', to.total), mk('strong', '', formatMoney(v.pricing.total)));
    const parts: Node[] = [sec(to.items, items, total)];
    const pays = mk('ul', 'detail-list');
    for (const p of v.payments) pays.append(mk('li', '', `${to.method[p.method] ?? p.method} · ${to.paymentStatus[p.status] ?? p.status}`));
    parts.push(sec(to.payments, v.payments.length ? pays : mk('p', 'muted', to.noPayments)));
    if (v.refunds.length) {
      const rf = mk('ul', 'detail-list');
      for (const r of v.refunds) rf.append(mk('li', '', to.refundStatus[r.status] ?? r.status));
      parts.push(sec(to.refunds, rf));
    }
    box.replaceChildren(...parts);
  }

  async function details(o: OrderSummary, li: HTMLLIElement, btn: HTMLButtonElement): Promise<void> {
    const box = li.querySelector<HTMLElement>('.order-detail')!;
    const open = btn.getAttribute('aria-expanded') !== 'true';
    btn.setAttribute('aria-expanded', String(open));
    btn.textContent = open ? to.hideDetails : to.details;
    box.hidden = !open;
    if (!open || box.dataset.loaded) return;
    box.replaceChildren(mk('p', 'muted', t.loading));
    try {
      const v = (await api.call<OrderDetail>('GET', `/v1/me/orders/${encodeURIComponent(o.orderId)}`, { auth: true })).data;
      renderDetail(box, v);
      box.dataset.loaded = '1';
    } catch (e) {
      if (d.signedOut(e)) return;
      const p = mk('p', 'error', `${to.detailFailed} ${errorMessage(t, e)}`);
      p.setAttribute('role', 'alert');
      const again = button('btn secondary', to.retry, 'detail-retry');
      again.addEventListener('click', () => {
        btn.setAttribute('aria-expanded', 'false');
        void details(o, li, btn);
      });
      box.replaceChildren(p, again);
    }
  }

  list.addEventListener('click', (ev) => {
    const b = (ev.target as Element | null)?.closest<HTMLButtonElement>('button[data-act]');
    const li = b?.closest<HTMLLIElement>('li.order');
    const r = li ? rows.get(li.dataset.order ?? '') : undefined;
    if (!b || !r || b.disabled) return;
    if (b.dataset.act === 'resume') d.resume(r.o);
    else if (b.dataset.act === 'cancel') void cancel(r.o, r.li, b);
    else if (b.dataset.act === 'tickets') d.viewTickets(r.o);
    else if (b.dataset.act === 'details') void details(r.o, r.li, b);
  });
  more.addEventListener('click', () => void page());
  retry.addEventListener('click', () => void page());

  return { load, stop };
}
