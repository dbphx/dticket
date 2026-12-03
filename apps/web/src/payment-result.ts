// /payment-result?orderId=: where the gateway's return URL (and the mock pay page) lands. Polls
// GET /v1/me/orders/{id} (result-state.ts: every 2 s, at most 2 min, 429 Retry-After honoured) and says
// PAID → success, EXPIRED / CANCELLED → why (and that the money is or is being refunded when a refund exists),
// a failed attempt → "pay again" while the hold lasts, still pending after 2 min → "we wait for the gateway".
import { ApiError } from './api.js';
import { clearAdmission, clearOrder } from './admission.js';
import { checkoutMessage } from './checkout-codes.js';
import { isSlug, loginUrl, TICKETS_URL } from './nav.js';
import { pollOrder, type ResultOrder, type ResultState } from './result-state.js';
import { mascotEl, setPose, type Pose } from './mascot.js';
import { $, shell } from './shell.js';

const { t, api, storage } = shell('payment-result', 'Kết quả thanh toán');
const tr = t.result;
const body = document.body;
const result = $('result');
const detail = $('detail');
const refund = $('refund');
const payAgain = $('pay-again') as HTMLAnchorElement;
const toEvent = $('to-event') as HTMLAnchorElement;
const toTickets = $('to-tickets') as HTMLAnchorElement;
document.title = `${tr.title} — DTicket`;
// Bé Tích says the outcome at a glance (decorative; the text carries it)
const mascot = mascotEl(document, 'wait', 'result-mascot');
$('title').before(mascot);
const POSE: Record<ResultState['kind'], Pose> = { paid: 'party', pending: 'wait', slow: 'wait', failed: 'sorry', expired: 'sleepy', cancelled: 'sleepy', refunded: 'wait' };
$('title').textContent = tr.title;
result.textContent = tr.checking;
$('order-lbl').textContent = t.checkout.orderLabel;
$('status-lbl').textContent = t.checkout.statusLabel;
payAgain.textContent = tr.payAgain;
toEvent.textContent = tr.toEvent;
toTickets.textContent = tr.toTickets;
toTickets.href = TICKETS_URL;
$('to-events').textContent = t.checkout.backToEvents;

const orderId = new URLSearchParams(location.search).get('orderId');
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

const TEXT: Record<ResultState['kind'], { title: string; lead: (o: ResultOrder) => string }> = {
  paid: { title: tr.paid, lead: (o) => `${tr.paidLead} ${o.buyerEmail ? tr.paidEmail(o.buyerEmail) : tr.paidView}` },
  pending: { title: tr.pending, lead: () => tr.pendingLead },
  failed: { title: tr.failed, lead: () => tr.failedLead },
  slow: { title: tr.slow, lead: (o) => tr.slowLead(o.orderId) },
  expired: { title: tr.expired, lead: () => tr.expiredLead },
  cancelled: { title: tr.cancelled, lead: () => tr.cancelledLead },
  refunded: { title: tr.refunded, lead: () => tr.refundDone },
};

function render(s: ResultState, o: ResultOrder): void {
  const x = TEXT[s.kind];
  body.dataset.state = s.kind.toUpperCase();
  body.dataset.status = o.status;
  setPose(mascot, POSE[s.kind]);
  $('title').textContent = x.title;
  document.title = `${x.title} — DTicket`;
  result.textContent = x.title;
  result.classList.add('sr-only'); // the heading says it already; still announced (role=status)
  $('order').hidden = false;
  $('order-id').textContent = o.orderId;
  const led = $('order-status');
  led.textContent = tr.led[s.kind];
  led.classList.toggle('ok', s.kind === 'paid');
  detail.textContent = x.lead(o);
  detail.hidden = false;
  refund.hidden = !s.refund || s.kind === 'refunded';
  refund.textContent = s.refund === 'done' ? tr.refundDone : s.refund === 'pending' ? tr.refundPending : '';
  // the slug comes from the api: used in a path only when it is a slug
  const slug = isSlug(o.eventSlug) ? o.eventSlug : null;
  payAgain.hidden = s.kind !== 'failed' || !slug;
  toTickets.hidden = s.kind !== 'paid'; // "Xem vé": Vé của tôi (the tickets appear there once issued)
  payAgain.href = slug ? `/checkout/${slug}` : '/events';
  toEvent.hidden = !slug || s.kind === 'failed';
  toEvent.href = slug ? `/events/${slug}` : '/events';
  // settled: the checkout of this event starts from a new choice next time
  if (s.final && s.kind !== 'slow' && slug) clearOrder(storage, slug);
  // bought: the waiting-room admission of this tab is done with (an unpaid order may still order again)
  if (s.kind === 'paid') clearAdmission(storage);
}

function fail(e: unknown): void {
  const err = $('error');
  err.textContent = checkoutMessage(t, e);
  err.hidden = false;
  body.dataset.state = 'ERROR';
  setPose(mascot, 'confused');
  // nothing is being checked any more: drop "Đang kiểm tra…" unless an earlier answer is on screen
  if ($('order').hidden) result.textContent = '';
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
    onNoAnswer: () => {
      // 2 minutes and not one answer: the gateway may well have taken the money; never suggest paying again
      body.dataset.state = 'NO_ANSWER';
      $('title').textContent = tr.slow;
      result.textContent = tr.slow;
      detail.textContent = tr.noAnswer;
      detail.hidden = false;
    },
  });
}

void main();
