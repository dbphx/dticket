// /checkout/{slug}: the waiting page's `return` target. Creates the order with POST /v1/me/orders, sending
// the admission the waiting page left in sessionStorage as X-Admission-Token (the dt_wr cookie, Path=/v1,
// goes along by itself when the queue set one). Replaces the waiting page's demo-checkout. Stopgap until the
// real checkout (Task 12): it buys one ticket of the event's first on-sale GA type, with an Idempotency-Key
// kept with the admission.
import { putBackAdmission, randomKey, readAdmission, readOrder, saveOrder, takeAdmission, type StoredOrder } from './admission.js';
import { ApiError } from './api.js';
import { holdRetryMs, spendsAdmission } from './checkout-codes.js';
import { errorMessage } from './i18n.js';
import { loginUrl, slugFrom, waitingUrl } from './nav.js';
import { pickOrderBody, type CatalogShow, type OrderBody } from './order-request.js';
import { $, shell } from './shell.js';

const { t, api, storage } = shell('checkout', 'Tạo đơn hàng');
document.title = `${t.checkout.title} — dticket`;
const slug = slugFrom(location.pathname, '/checkout/');
const result = $('result');
const errorBox = $('error');
const toQueue = $('to-queue') as HTMLAnchorElement;
const retry = $('retry') as HTMLButtonElement;
$('title').textContent = t.checkout.title;
$('order-lbl').textContent = t.checkout.orderLabel;
$('status-lbl').textContent = t.checkout.statusLabel;
toQueue.textContent = t.checkout.toQueue;
retry.textContent = t.checkout.retry;
$('to-events').textContent = t.checkout.backToEvents;

let posting = false;
let retryTimer: ReturnType<typeof setTimeout> | undefined;

function showOrder(o: StoredOrder): void {
  document.body.dataset.result = '201';
  $('title').textContent = t.checkout.created;
  result.textContent = t.checkout.created;
  result.className = 'sr-only';
  $('order-id').textContent = o.orderId;
  $('order-status').textContent = o.status === 'PENDING_PAYMENT' ? t.checkout.pending : o.status;
  $('order').hidden = false;
  const d = $('detail');
  d.textContent = t.checkout.createdLead;
  d.hidden = false;
  errorBox.hidden = true;
  toQueue.hidden = true;
  retry.hidden = true;
}

function showError(e: unknown): void {
  const code = e instanceof ApiError ? e.code : 'UNKNOWN';
  document.body.dataset.result = code;
  $('title').textContent = t.checkout.failed;
  result.textContent = '';
  errorBox.textContent = errorMessage(t, e);
  errorBox.hidden = false;
  const queue = spendsAdmission(e);
  toQueue.hidden = !queue || !slug;
  if (slug) toQueue.href = waitingUrl(slug);
  retry.hidden = queue;
}

async function create(): Promise<void> {
  if (posting || !slug) return;
  posting = true;
  retry.disabled = true;
  errorBox.hidden = true;
  result.textContent = t.checkout.creating;
  document.body.dataset.result = 'PENDING';
  // signed out in this tab and no refresh cookie: log in first, the admission stays where it is
  try {
    if (!api.token() && !(await api.refresh())) {
      location.replace(loginUrl(location.pathname + location.search));
      return;
    }
  } catch (e) {
    showError(e); // the refresh itself failed (network / 5xx): not signed out, offer a retry
    posting = false;
    retry.disabled = false;
    return;
  }
  // stopgap until the real checkout (Task 12): one ticket of the first on-sale GA type
  let body: OrderBody | null;
  try {
    body = pickOrderBody((await api.call<{ shows: CatalogShow[] }>('GET', `/v1/events/${slug}`)).data.shows);
  } catch (e) {
    showError(e);
    posting = false;
    retry.disabled = false;
    return;
  }
  if (!body) {
    showError(new ApiError(409, 'SOLD_OUT'));
    posting = false;
    retry.disabled = false;
    return;
  }
  const adm = takeAdmission(storage, Date.now());
  let holdWait: number | null = null;
  try {
    // the admission's key: a retry of this attempt replays; no admission (queue off) → a key per attempt
    const r = await api.call<StoredOrder>('POST', '/v1/me/orders', {
      auth: true, body,
      headers: { 'idempotency-key': adm?.idemKey ?? randomKey(), ...(adm ? { 'x-admission-token': adm.admission } : {}) },
    });
    saveOrder(storage, slug, r.data);
    showOrder(r.data);
  } catch (e) {
    const code = e instanceof ApiError ? e.code : '';
    // The admission is spent only when the guard judged it (queue codes, a spent hold budget) or the order
    // exists. Signed out, busy, network, 5xx or a hold spacing refusal: keep it so "Thử lại" (or the page
    // after login) sends it again.
    if (adm && !spendsAdmission(e)) putBackAdmission(storage, adm);
    if (code === 'UNAUTHENTICATED') {
      location.replace(loginUrl(location.pathname + location.search));
      return;
    }
    showError(e);
    holdWait = holdRetryMs(e);
  } finally {
    posting = false;
    clearTimeout(retryTimer);
    if (holdWait === null) retry.disabled = false;
    // spacing between holds: "Thử lại" comes back once the guard will take the next one
    else retryTimer = setTimeout(() => { retry.disabled = false; }, holdWait);
  }
}

retry.addEventListener('click', () => void create());

async function eventTitle(): Promise<void> {
  if (!slug) return;
  try {
    const r = await api.call<{ title: string }>('GET', `/v1/events/${slug}`);
    $('event-title').textContent = r.data.title;
  } catch {
    // the order does not depend on it
  }
}

if (!slug) {
  showError(new ApiError(404, 'EVENT_NOT_FOUND'));
  retry.hidden = true;
} else {
  void eventTitle();
  // A reload after success shows that order again; a fresh admission (another pass through the queue) buys again.
  const done = readOrder(storage, slug);
  if (done && !readAdmission(storage, Date.now())) showOrder(done);
  else void create();
}
