// /payment-result?orderId=: where the gateway's return URL (and the mock pay page) lands. Polls
// GET /v1/me/orders/{id} (result-state.ts: every 2 s, at most 2 min, 429 Retry-After honoured) and says
// PAID → success, EXPIRED / CANCELLED → why (and that the money is or is being refunded when a refund exists),
// a failed attempt → "pay again" while the hold lasts, still pending after 2 min → "we wait for the gateway".
import { ApiError } from './api.js';
import { clearOrder } from './admission.js';
import { checkoutMessage } from './checkout-codes.js';
import { loginUrl } from './nav.js';
import { pollOrder, type ResultOrder, type ResultState } from './result-state.js';
import { $, shell } from './shell.js';

const { t, api, storage } = shell('payment-result', 'Kết quả thanh toán');
const tr = t.result;
const body = document.body;
const result = $('result');
const detail = $('detail');
const refund = $('refund');
const payAgain = $('pay-again') as HTMLAnchorElement;
const toEvent = $('to-event') as HTMLAnchorElement;
document.title = `${tr.title} — dticket`;
$('title').textContent = tr.title;
result.textContent = tr.checking;
$('order-lbl').textContent = t.checkout.orderLabel;
$('status-lbl').textContent = t.checkout.statusLabel;
payAgain.textContent = tr.payAgain;
toEvent.textContent = tr.toEvent;
$('to-events').textContent = t.checkout.backToEvents;

const orderId = new URLSearchParams(location.search).get('orderId');
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const TEXT: Record<ResultState['kind'], { title: string; lead: (o: ResultOrder) => string; led: string }> = {
  paid: { title: tr.paid, lead: () => tr.paidLead, led: 'PAID' },
  pending: { title: tr.pending, lead: () => tr.pendingLead, led: 'PENDING' },
  failed: { title: tr.failed, lead: () => tr.failedLead, led: 'FAILED' },
  slow: { title: tr.slow, lead: (o) => tr.slowLead(o.orderId), led: 'PENDING' },
  expired: { title: tr.expired, lead: () => tr.expiredLead, led: 'EXPIRED' },
  cancelled: { title: tr.cancelled, lead: () => tr.cancelledLead, led: 'CANCELLED' },
  refunded: { title: tr.refunded, lead: () => tr.refundDone, led: 'REFUNDED' },
};

function render(s: ResultState, o: ResultOrder): void {
  const x = TEXT[s.kind];
  body.dataset.state = s.kind.toUpperCase();
  body.dataset.status = o.status;
  $('title').textContent = x.title;
  document.title = `${x.title} — dticket`;
  result.textContent = x.title;
  $('order').hidden = false;
  $('order-id').textContent = o.orderId;
  const led = $('order-status');
  led.textContent = x.led;
  led.classList.toggle('ok', s.kind === 'paid');
  detail.textContent = x.lead(o);
  detail.hidden = false;
  refund.hidden = !s.refund || s.kind === 'refunded';
  refund.textContent = s.refund === 'done' ? tr.refundDone : s.refund === 'pending' ? tr.refundPending : '';
  const back = o.eventSlug ? `/checkout/${o.eventSlug}` : '/events';
  payAgain.hidden = s.kind !== 'failed';
  payAgain.href = back;
  toEvent.hidden = !o.eventSlug || s.kind === 'failed';
  toEvent.href = o.eventSlug ? `/events/${o.eventSlug}` : '/events';
  // settled: the checkout of this event starts from a new choice next time
  if (s.final && s.kind !== 'slow' && o.eventSlug) clearOrder(storage, o.eventSlug);
}

function fail(e: unknown): void {
  const err = $('error');
  err.textContent = checkoutMessage(t, e);
  err.hidden = false;
  body.dataset.state = 'ERROR';
}

async function main(): Promise<void> {
  if (!orderId || !UUID_RE.test(orderId)) {
    result.textContent = '';
    fail(new ApiError(404, 'ORDER_NOT_FOUND'));
    return;
  }
  try {
    if (!api.token() && !(await api.refresh())) {
      location.replace(loginUrl(location.pathname + location.search));
      return;
    }
  } catch (e) {
    fail(e);
    return;
  }
  await pollOrder({
    get: async () => (await api.call<ResultOrder>('GET', `/v1/me/orders/${encodeURIComponent(orderId)}`, { auth: true })).data,
    onState: (s, o) => {
      $('error').hidden = true;
      render(s, o);
    },
    onError: (e) => {
      if (e instanceof ApiError && e.code === 'UNAUTHENTICATED') {
        location.replace(loginUrl(location.pathname + location.search));
        return;
      }
      // transient (network, 5xx, 429): keep the last state on screen, say why we are still checking
      if (e instanceof ApiError && (e.status === 404 || e.status === 403)) fail(e);
    },
  });
}

void main();
