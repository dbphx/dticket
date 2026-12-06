// /checkout/{slug}: the waiting page's `return` target and the buyer's checkout (07 §3, spec 04 "Thanh toán").
// 1. choose: quantities per GA ticket type, or seats on the seat map (GET /v1/shows/{id}/seats);
// 2. "Đặt vé" → POST /v1/me/orders with an Idempotency-Key per intent (intent.ts), the waiting-room admission
//    as X-Admission-Token (the dt_wr cookie, Path=/v1, goes along by itself), X-Device-Hash and, when the
//    build has a Turnstile site key, a fresh turnstileToken;
// 3. the order: countdown to expiresAt, payment method → POST …/payments → location.assign(payUrl); "Huỷ đơn".
// The gateway (or the mock pay page) returns to /payment-result?orderId= (payment-result.ts).
// While the tab holds a waiting-room admission, leaving the checkout by the site's own links (or "Rời khỏi trang
// mua vé") asks first, then gives the place back (POST /wr/v1/release) so the next number is called at once.
// While an order of the page still holds tickets, leaving (the site's links, "Rời khỏi trang mua vé", the
// browser's Back) asks "Huỷ giữ vé?" first: cancel and go, keep and go, or stay; closing the tab or reloading
// only gets the browser's own prompt (hold-guard.ts).
import { admissionForEvent, clearAdmissionForEvent, clearOrder, readOrder, releasePath, saveOrder } from './admission.js';
import { ADMISSION_WARN_MS, admissionDeadline, lapsedUrl, soldOut } from './admission-timer.js';
import { showWithCountdown, stopCountdown as stopRetryCountdown } from './retry-countdown.js';
import { revealError } from './error-visible.js';
import { ZoneMap, zoneOpen, zoneTypes, type MapData, type Zone } from './zonemap.js';
import { ApiError } from './api.js';
import { checkoutMessage, holdRetryMs, queueNotOpen, spendsAdmission, unavailableSeatIds } from './checkout-codes.js';
import { maxQty, MAX_PER_ORDER, orderBody, selectionTotal, validBuyerEmail, type CatalogEvent, type CatalogShow, type CatalogTicketType } from './checkout-model.js';
import { PAYMENT_HOSTS, PAYMENT_METHODS, TURNSTILE_SITE_KEY } from './config.js';
import { deviceHash } from './device.js';
import { go } from './go.js';
import { holdLeftMs, holdsTickets, LeaveGuard } from './hold-guard.js';
import { countdown, formatDateTime, formatMoney, formatPrice } from './format.js';
import { maskContact } from './account.js';
import { discardIntent, intentKey, keepsIntent } from './intent.js';
import { loginUrl, movedEventPath, paymentResultUrl, safePayUrl, slugFrom, waitingUrl } from './nav.js';
import { SeatPicker, type SeatMapData } from './seatmap.js';
import { $, el, shell } from './shell.js';
import { localStore } from './storage.js';
import { TurnstileWidget } from './turnstile.js';

interface OrderView {
  orderId: string;
  status: string;
  showId: string;
  eventSlug: string;
  items: { ticketTypeId: string; name: string; seatLabel?: string | null; unitPrice: string }[];
  pricing: { total: string };
  expiresAt: string | null;
  payments: { attemptId: string; method: string; status: string }[];
  buyerEmail?: string | null;
}

type Step = 'LOADING' | 'PICK' | 'ORDER' | 'ERROR';

const { t, api, storage } = shell('checkout', 'Chọn vé');
const tc = t.checkout;
const local = localStore();
let slug = slugFrom(location.pathname, '/checkout/');

const body = document.body;
const result = $('result');
const errorBox = $('error');
const detail = $('detail');
const pickForm = $('pick') as HTMLFormElement;
const orderSec = $('order');
const placeBtn = $('place') as HTMLButtonElement;
const payBtn = $('pay') as HTMLButtonElement;
const cancelBtn = $('cancel') as HTMLButtonElement;
const retryBtn = $('retry') as HTMLButtonElement;
const pickAgainBtn = $('pick-again') as HTMLButtonElement;
const toQueue = $('to-queue') as HTMLAnchorElement;
const showSelect = $('show') as HTMLSelectElement;
const leaveBtn = $('leave') as HTMLButtonElement;
const leaveDialog = $('leave-dialog');
const leaveStay = $('leave-stay') as HTMLButtonElement;
const leaveGo = $('leave-go') as HTMLButtonElement;
const holdDialog = $('hold-dialog');
const holdAsk = $('hold-ask');
const holdRelease = $('hold-release') as HTMLButtonElement;
const holdKeep = $('hold-keep') as HTMLButtonElement;
const holdStay = $('hold-stay') as HTMLButtonElement;

document.title = `${tc.title} — DTicket`;
$('title').textContent = tc.title;
result.textContent = tc.loadingEvent;
$('show-lbl').textContent = tc.show;
$('ga-h').textContent = tc.tickets;
$('seats-h').textContent = tc.seats;
$('sum-lbl').textContent = tc.total;
$('total-lbl').textContent = tc.total;
placeBtn.textContent = tc.place;
$('order-lbl').textContent = tc.orderLabel;
$('status-lbl').textContent = tc.statusLabel;
$('hold-lbl').textContent = tc.holdLeft;
$('summary-h').textContent = tc.summaryTitle;
$('buyer-h').textContent = tc.buyerTitle;
$('adm-lbl').textContent = tc.admissionLeft;
$('methods-lbl').textContent = tc.methods;
$('email-lbl').textContent = tc.email;
$('email-hint').textContent = tc.emailHint;
cancelBtn.textContent = tc.cancel;
toQueue.textContent = tc.toQueue;
retryBtn.textContent = tc.retry;
pickAgainBtn.textContent = tc.pickAgain;
$('to-events').textContent = tc.backToEvents;
leaveBtn.textContent = tc.leave;
$('leave-ask').textContent = tc.leaveAsk;
leaveStay.textContent = tc.leaveStay;
leaveGo.textContent = tc.leaveGo;
$('hold-title').textContent = tc.holdTitle;
holdRelease.textContent = tc.holdRelease;
holdKeep.textContent = tc.holdKeep;
holdStay.textContent = tc.holdStay;
$('seatmap').setAttribute('aria-label', tc.seatMapLabel);
$('zones-h').textContent = tc.zones;
$('zones-hint').textContent = tc.zonesHint;

const turnstile = new TurnstileWidget(TURNSTILE_SITE_KEY, $('turnstile'), undefined, t.lang);

let event: CatalogEvent | null = null;
let show: CatalogShow | null = null;
const qty = new Map<string, number>();
let picker: SeatPicker | null = null;
/** The zone map of the chosen show (zone tickets: an area, then a quantity). */
let zoneMap: ZoneMap | null = null;
let order: OrderView | null = null;
let busy = false;
let tick: ReturnType<typeof setInterval> | undefined;
let unblockAt = 0;
let unblockTimer: ReturnType<typeof setTimeout> | undefined;
let retryAction: (() => void) | null = null;
/** The gateway answered a pay URL we do not allow: no redirect and no further attempt for this order. */
let payRefused = false;
let payUnblockTimer: ReturnType<typeof setTimeout> | undefined;

/** A request of the checkout is on its way ("Đặt vé", pay, cancel): no leaving until it answers. */
function setBusy(v: boolean): void {
  busy = v;
  paintLeave();
}

/** This checkout's admission: this event's own queue's (main's or another event's, in the same tab key, is not). */
function pageAdmission() {
  return admissionForEvent(storage, Date.now(), event?.id);
}

/** Drops this checkout's admission; another event's stays for its own checkout. */
function dropAdmission(): void {
  clearAdmissionForEvent(storage, event?.id);
}

// ------------------------------------------------------------------ view helpers

function setStep(step: Step): void {
  body.dataset.step = step;
  pickForm.hidden = step !== 'PICK';
  orderSec.hidden = step !== 'ORDER';
  pickAgainBtn.hidden = true;
  if (step !== 'ORDER') stopCountdown();
  paintLeave();
}

function clearError(): void {
  stopRetryCountdown(errorBox);
  errorBox.hidden = true;
  errorBox.textContent = '';
  toQueue.hidden = true;
  retryBtn.hidden = true;
}

/** When the wait shown in the error box ends (ms), or null. */
let errorDeadline: number | null = null;

/** The api's own queue link (ADMISSION_REQUIRED details.queueUrl), when it is a same-site /waiting path. */
function queueLink(e: unknown): string | null {
  const u = e instanceof ApiError ? e.details.queueUrl : null;
  return typeof u === 'string' && u.startsWith('/waiting?') ? u : null;
}

function showError(e: unknown, opts: { retry?: () => void } = {}): void {
  const code = e instanceof ApiError ? e.code : e instanceof Error ? e.message : 'UNKNOWN';
  body.dataset.result = code;
  errorBox.hidden = false;
  // a message with a wait ("Thử lại sau 12 giây") counts down live; "Đặt vé" comes back at the same instant
  errorDeadline = showWithCountdown(errorBox, e, {
    render: (x) => checkoutMessage(t, x),
    doneText: t.canRetry,
    onDone: () => { if (!busy && Date.now() >= unblockAt) placeBtn.disabled = false; },
  });
  // QUEUE_NOT_OPEN: the event's own waiting room opens later; its page counts down (the admission, if
  // any, stays: it is not this refusal's to spend)
  const queue = spendsAdmission(e) || queueNotOpen(e);
  toQueue.hidden = !queue || !slug;
  if (slug) toQueue.href = queueLink(e) ?? waitingUrl(slug, event?.id);
  retryAction = opts.retry ?? null;
  retryBtn.hidden = !retryAction;
}

function say(text: string): void {
  result.textContent = text;
}

/** Keeps "Đặt vé" off for `ms` (Retry-After, the guard's spacing between holds). */
function blockPlace(ms: number): void {
  unblockAt = Math.max(unblockAt, Date.now() + ms);
  clearTimeout(unblockTimer);
  placeBtn.disabled = true;
  unblockTimer = setTimeout(() => { if (!busy) placeBtn.disabled = false; }, unblockAt - Date.now());
}

/** Leaves the page on purpose (the result page, the login, the gateway): no "Huỷ giữ vé?" and no browser prompt. */
function goTo(url: string, replace = false): void {
  leaving = true;
  paintLeave();
  if (replace) go.replace(url);
  else go.assign(url);
}

function toLogin(): void {
  goTo(loginUrl(location.pathname + location.search), true);
}

// ------------------------------------------------------------------ step 1: choose

function onSaleShows(e: CatalogEvent): CatalogShow[] {
  return e.shows.filter((s) => s.ticketTypes.some((tt) => tt.onSale));
}

function showLabel(s: CatalogShow): string {
  return [formatDateTime(s.startsAt, t.lang), s.name, s.venueName].filter(Boolean).join(' · ');
}

function renderShows(keep = true): void {
  const shows = event ? onSaleShows(event) : [];
  if (shows.length === 0) {
    $('show-field').hidden = true;
    $('show-one').hidden = false;
    // a sold-out event (staff stopped the sale, "Hết vé"): say so rather than "no show on sale"
    const out = !!event && soldOut(event);
    $('show-one').textContent = out ? tc.eventSoldOut : tc.noShows;
    if (out) $('show-one').dataset.state = 'SOLD_OUT';
    else delete $('show-one').dataset.state;
    $('ga-sec').hidden = true;
    $('seats-sec').hidden = true;
    $('zones-sec').hidden = true;
    placeBtn.disabled = true;
    show = null;
    return;
  }
  const current = keep && show ? shows.find((s) => s.id === show!.id) : undefined;
  showSelect.replaceChildren(...shows.map((s) => el('option', { value: s.id, text: showLabel(s) })));
  $('show-field').hidden = shows.length < 2;
  $('show-one').hidden = shows.length >= 2;
  $('show-one').textContent = showLabel(shows[0]!);
  selectShow(current ?? shows[0]!, !!current);
}

function selectShow(s: CatalogShow, keep = false): void {
  const prevSeats = keep && show?.id === s.id ? picker : null;
  const prevZones = keep && show?.id === s.id ? zoneMap : null;
  show = s;
  showSelect.value = s.id;
  if (!keep) qty.clear();
  for (const [id, n] of qty) {
    const tt = s.ticketTypes.find((x) => x.id === id);
    const m = tt && tt.mode === 'GA' ? maxQty(tt) : 0;
    if (n > m) qty.set(id, m);
  }
  const zoned = zoneTypes(s.ticketTypes).length > 0;
  $('zones-sec').hidden = !zoned;
  if (!zoned) {
    zoneMap = null;
    $('zonemap').replaceChildren();
  } else if (prevZones) {
    prevZones.update(s.ticketTypes);
  } else {
    zoneMap = null;
    void loadZones();
  }
  renderGa();
  const seated = s.ticketTypes.some((tt) => tt.mode === 'SEATED');
  $('seats-sec').hidden = !seated;
  if (!seated) {
    picker = null;
    $('seatmap').replaceChildren();
  } else {
    if (!prevSeats) picker = null;
    void loadSeats();
  }
  updateSum();
}

function gaTotal(): number {
  let n = 0;
  for (const v of qty.values()) n += v;
  return n;
}

/** Tickets of the whole order (GA + seats): at most MAX_PER_ORDER together. */
function orderCount(): number {
  return gaTotal() + (picker?.selected().length ?? 0);
}

/** Most of this GA type the buyer may have, given the rest of the order. */
function gaRoom(tt: CatalogTicketType): number {
  const others = orderCount() - (qty.get(tt.id) ?? 0);
  return Math.max(0, Math.min(maxQty(tt), MAX_PER_ORDER - others));
}

function renderGa(): void {
  const types = (show?.ticketTypes ?? []).filter((tt) => tt.mode === 'GA' && !tt.zoneCode); // zones: on the zone map
  $('ga-sec').hidden = types.length === 0;
  $('ga').replaceChildren(...types.map(gaRow));
  renderZones();
}

// ------------------------------------------------------------------ zones (an area, then a quantity)

function zoneState(tt: CatalogTicketType): string {
  if (!tt.onSale) return tc.notOnSale;
  if (tt.available === 0) return tc.soldOut;
  return tt.available === null ? '' : tc.left(tt.available);
}

function zoneLabel(z: Zone): string {
  return tc.zoneLabel(z.name, formatPrice(z.tt.price, t.lang), zoneState(z.tt) || tc.notOnSale);
}

async function loadZones(): Promise<void> {
  const s = show;
  if (!s) return;
  try {
    const r = await api.call<MapData>('GET', `/v1/shows/${encodeURIComponent(s.id)}/seats`);
    if (show !== s) return;
    zoneMap = new ZoneMap(document, {
      onSelect: () => { clearError(); renderZones(); focusZoneStepper(); },
      label: zoneLabel,
      price: (z) => formatPrice(z.tt.price, t.lang),
      closedText: (z) => (z.tt.onSale ? tc.soldOut : tc.notOnSale),
    });
    $('zonemap').replaceChildren(zoneMap.render(r.data, s.ticketTypes));
    renderZones();
  } catch (e) {
    if (show !== s) return;
    showError(e, { retry: () => { clearError(); void loadZones(); } });
  }
}

/** The legend (every zone with its price and what is left) and the steppers: the chosen zone, plus any zone
 * that already has tickets in this order (so nothing chosen is hidden). */
function renderZones(): void {
  const zm = zoneMap;
  if (!zm || !show) {
    $('zone-legend').replaceChildren();
    $('zone-pick').replaceChildren();
    return;
  }
  const chosen = zm.selected();
  $('zone-legend').replaceChildren(...zm.list().map((z) => {
    const open = zoneOpen(z.tt);
    const b = el('button', { type: 'button', class: `zone-key${open ? '' : ' off'}${chosen === z.code ? ' sel' : ''}`,
      'aria-pressed': String(chosen === z.code), 'data-zone-key': z.code });
    const sw = el('span', { class: 'swatch', 'aria-hidden': 'true' });
    // a zone that cannot be picked (sold out / not on sale) keeps the map's grey, not its price colour
    if (open && z.section.color && /^#[0-9a-fA-F]{6}$/.test(z.section.color)) sw.style.background = z.section.color;
    b.append(sw, el('span', { class: 'zk-name', text: z.name }), el('span', { class: 'zk-price', text: formatPrice(z.tt.price, t.lang) }),
      el('span', { class: 'zk-left', text: zoneState(z.tt) }));
    b.disabled = !open;
    b.addEventListener('click', () => { zm.select(z.code); clearError(); renderZones(); focusZoneStepper(); });
    return el('li', {}, b);
  }));
  const rows = zm.list().filter((z) => z.code === chosen || (qty.get(z.tt.id) ?? 0) > 0)
    .map((z) => { const li = gaRow(z.tt); if (z.code === chosen) li.classList.add('chosen'); return li; });
  $('zone-pick').replaceChildren(...rows);
}

function focusZoneStepper(): void {
  const code = zoneMap?.selected();
  const tt = code ? show?.ticketTypes.find((x) => x.zoneCode === code) : undefined;
  if (!tt) return;
  const row = [...document.querySelectorAll<HTMLElement>('#zone-pick li[data-tt]')].find((li) => li.dataset.tt === tt.id);
  row?.querySelector<HTMLButtonElement>('.more:not(:disabled)')?.focus();
}

/** Zone counts move while the buyer chooses: re-read them (GET /v1/events/{slug}) and repaint in place. */
const ZONE_REFRESH_MS = 5_000;
/** The catalog's counts are commerce's availability snapshots, up to ~1 s behind a hold or a release: after an
 *  order ends the counts are read once more when they have settled. */
const COUNTS_SETTLE_MS = 1_500;
let zoneRefreshing = false;
async function refreshZones(zonesOnly = true): Promise<void> {
  const s = show;
  if (!s || (zonesOnly && !zoneMap) || !slug || busy || zoneRefreshing || document.hidden || body.dataset.step !== 'PICK') return;
  zoneRefreshing = true;
  try {
    const fresh = await loadEvent(true);
    if (show !== s || body.dataset.step !== 'PICK') return;
    const same = fresh.shows.find((x) => x.id === s.id);
    if (!same) return;
    event = fresh;
    s.ticketTypes = same.ticketTypes; // in place: other code keeps its reference to this show
    for (const [id, n] of qty) {
      const tt = s.ticketTypes.find((x) => x.id === id);
      const m = tt && tt.mode === 'GA' ? maxQty(tt) : 0;
      if (n > m) {
        if (m === 0) qty.delete(id);
        else qty.set(id, m);
      }
    }
    zoneMap?.update(s.ticketTypes);
    renderGa();
    updateSum();
  } catch {
    // the next round tries again
  } finally {
    zoneRefreshing = false;
  }
}
setInterval(() => void refreshZones(), ZONE_REFRESH_MS);

function gaMeta(tt: CatalogTicketType): string {
  const price = formatPrice(tt.price, t.lang);
  if (!tt.onSale) return `${price} · ${tc.notOnSale}`;
  if (tt.available === 0) return `${price} · ${tc.soldOut}`;
  return tt.available === null ? price : `${price} · ${tc.left(tt.available)}`;
}

function gaRow(tt: CatalogTicketType): HTMLElement {
  const n = qty.get(tt.id) ?? 0;
  const max = gaRoom(tt);
  const out = el('output', { id: `qty-${tt.id}`, 'aria-live': 'polite', text: String(n) });
  const less = el('button', { type: 'button', class: 'less', 'aria-label': tc.less(tt.name), text: '−' });
  const more = el('button', { type: 'button', class: 'more', 'aria-label': tc.more(tt.name), text: '+' });
  less.disabled = n <= 0;
  more.disabled = n >= max;
  less.addEventListener('click', () => setQty(tt, n - 1, 'less'));
  more.addEventListener('click', () => setQty(tt, n + 1, 'more'));
  return el('li', { 'data-tt': tt.id, 'data-code': tt.code },
    el('span', { class: 'tt-name', text: tt.name }),
    el('span', { class: 'tt-meta', text: gaMeta(tt) }),
    el('span', { class: 'stepper' }, less, out, more));
}

function setQty(tt: CatalogTicketType, n: number, dir: 'less' | 'more'): void {
  const room = gaRoom(tt);
  if (n > room) say(tc.orderLimit(MAX_PER_ORDER));
  const v = Math.max(0, Math.min(n, room));
  if (v === 0) qty.delete(tt.id);
  else qty.set(tt.id, v);
  clearError();
  renderGa();
  // keep the focus on the stepper the buyer is using (the other button when this one is now off)
  const row = [...document.querySelectorAll<HTMLElement>('li[data-tt]')].find((li) => li.dataset.tt === tt.id);
  const same = row?.querySelector<HTMLButtonElement>(`.${dir}`);
  (same && !same.disabled ? same : row?.querySelector<HTMLButtonElement>(dir === 'more' ? '.less' : '.more'))?.focus();
  updateSum();
}

/** Set by a fresh reloadEvent: the seat map it (re)loads skips the browser cache too. */
let seatsFresh = false;

async function loadSeats(fresh = false): Promise<void> {
  const s = show;
  if (!s) return;
  fresh ||= seatsFresh;
  seatsFresh = false;
  const onSale = new Set(s.ticketTypes.filter((tt) => tt.onSale && tt.mode === 'SEATED').map((tt) => tt.id));
  try {
    const r = await api.call<SeatMapData>('GET', `/v1/shows/${encodeURIComponent(s.id)}/seats`, { fresh });
    if (show !== s) return;
    picker ??= new SeatPicker(document, {
      // GA tickets of the same order count against the same limit
      max: () => MAX_PER_ORDER - gaTotal(),
      onChange: () => { clearError(); updateSum(); renderGa(); },
      // the refusal is written at the top of the page, the seat pressed is far below: shown in view, no scrolling away
      onLimit: () => { say(gaTotal() > 0 ? tc.orderLimit(MAX_PER_ORDER) : tc.seatLimit(MAX_PER_ORDER)); revealError(result, { scroll: false }); },
      selectable: (seat) => !!seat.ticketTypeId && onSale.has(seat.ticketTypeId),
      label: (seat) => tc.seatLabel(seat.row, seat.number),
    });
    picker.mount($('seatmap'), r.data);
    renderLegend();
    updateSum();
  } catch (e) {
    if (show !== s) return;
    showError(e, { retry: () => { clearError(); void loadSeats(); } });
  }
}

/** How often the seat map's statuses are re-read while the buyer is choosing (seats others take turn grey). */
const SEAT_REFRESH_MS = 5_000;
let seatRefreshing = false;

/**
 * Re-reads the seat statuses while the buyer is on the choose step with the tab visible, and applies them in
 * place: a seat someone else took meanwhile turns grey, and if it was chosen here it is dropped and the buyer is
 * told. The api stays the referee (POST /v1/me/orders answers SEAT_UNAVAILABLE); this only keeps the map honest.
 */
async function refreshSeats(): Promise<void> {
  const s = show;
  if (!s || !picker || busy || seatRefreshing || document.hidden || body.dataset.step !== 'PICK') return;
  seatRefreshing = true;
  try {
    const r = await api.call<SeatMapData>('GET', `/v1/shows/${encodeURIComponent(s.id)}/seats`);
    if (show !== s || !picker || body.dataset.step !== 'PICK') return;
    const lost = picker.updateStatuses(r.data.seats);
    if (lost === null) { // the show's seats were re-made: draw them again
      picker.mount($('seatmap'), r.data);
      updateSum();
      return;
    }
    if (lost.length) {
      const msg = tc.seatsLost(lost.map((x) => tc.seatLabel(x.row, x.number)).join(', '));
      errorBox.textContent = msg;
      errorBox.hidden = false;
      say(msg);
      revealError(errorBox, { scroll: false }); // it came by itself: the buyer stays on the seat map
    }
  } catch {
    // offline or busy: the next round tries again
  } finally {
    seatRefreshing = false;
  }
}
setInterval(() => void refreshSeats(), SEAT_REFRESH_MS);
document.addEventListener('visibilitychange', () => { if (!document.hidden) void refreshSeats(); });

// ------------------------------------------------------------------ the waiting room's time limit

/**
 * When the admission this tab came in with lapses (null: no queue running, no limit). While choosing, a timer
 * shows the time left; at zero the buyer goes back to the waiting room (a new number) unless nothing is left
 * to buy. While an order awaits payment the hold's own countdown shows instead; the admission is kept (the
 * guard's hold budget lets it order again after a cancel), so its timer is back on the choose step.
 */
let admissionUntil: number | null = null;
let admissionWarned = false;
let admissionEnding = false;

function paintAdmission(): void {
  const box = $('adm-timer');
  if (admissionUntil === null || body.dataset.step !== 'PICK') { box.hidden = true; return; }
  const left = admissionUntil - Date.now();
  box.hidden = false;
  $('adm-left').textContent = countdown(left);
  box.classList.toggle('warn', left <= ADMISSION_WARN_MS);
  if (left <= ADMISSION_WARN_MS && left > 0 && !admissionWarned) {
    admissionWarned = true;
    say(tc.admissionWarn);
  }
  if (left <= 0) void admissionLapsed();
}

async function admissionLapsed(): Promise<void> {
  if (admissionEnding || busy || !slug) return; // an order on its way: its answer decides
  admissionEnding = true;
  admissionUntil = null;
  dropAdmission();
  paintLeave();
  $('adm-timer').hidden = true;
  await reloadEvent(true);
  if (event && soldOut(event)) {
    body.dataset.result = 'ADMISSION_LAPSED_SOLD_OUT';
    errorBox.textContent = tc.admissionSoldOut;
    errorBox.hidden = false;
    say(tc.admissionSoldOut);
    revealError(errorBox, { scroll: false }); // the timer ran out by itself: shown in view, the page is not moved
    return;
  }
  body.dataset.result = 'ADMISSION_LAPSED';
  say(tc.admissionLapsed);
  errorBox.textContent = tc.admissionLapsed;
  errorBox.hidden = false;
  location.replace(lapsedUrl(slug));
}
setInterval(() => {
  paintAdmission();
  paintLeave();
  if (!holdDialog.hidden) paintHoldAsk();
}, 1_000);

function renderLegend(): void {
  const dot = (cls: string, text: string) => el('li', {}, el('span', { class: `dot ${cls}`, 'aria-hidden': 'true' }), text);
  const prices = (show?.ticketTypes ?? []).filter((tt) => tt.mode === 'SEATED')
    .map((tt) => el('li', { text: `${tt.name}: ${formatPrice(tt.price, t.lang)}` }));
  $('legend').replaceChildren(dot('free', tc.legendFree), dot('sel', tc.legendSel), dot('off', tc.legendOff), ...prices);
}

function updateSum(): void {
  if (!show) return;
  const seats = picker?.selectedSeats() ?? [];
  $('sum').textContent = formatPrice(selectionTotal(show, qty, seats), t.lang);
  $('seat-count').textContent = tc.seatsChosen(seats.length);
}

async function place(): Promise<void> {
  if (busy || !slug || !show) return;
  if (Date.now() < unblockAt) return;
  clearError();
  const b = orderBody(show.id, qty, picker?.selected() ?? []);
  if (!b) {
    say(tc.pickFirst);
    errorBox.textContent = tc.pickFirst;
    errorBox.hidden = false;
    return;
  }
  setBusy(true);
  placeBtn.disabled = true;
  body.dataset.result = 'PENDING';
  say(tc.placing);
  let token: string | undefined;
  try {
    token = await turnstile.token();
  } catch (e) {
    setBusy(false);
    placeBtn.disabled = false;
    say('');
    showError(e);
    return;
  }
  const scope = `order:${slug}`;
  const key = intentKey(storage, scope, b);
  const adm = pageAdmission();
  try {
    const r = await api.call<OrderView>('POST', '/v1/me/orders', {
      auth: true,
      body: token ? { ...b, turnstileToken: token } : b,
      headers: {
        'idempotency-key': key,
        'x-device-hash': deviceHash(local),
        ...(adm ? { 'x-admission-token': adm.admission } : {}),
      },
    });
    discardIntent(storage, scope);
    // the admission stays: after a cancel the same one orders again (hold budget); the hold's countdown shows now
    saveOrder(storage, slug, { orderId: r.data.orderId, status: r.data.status });
    qty.clear();
    picker?.clear();
    showOrder(r.data, false);
  } catch (e) {
    if (!keepsIntent(e)) discardIntent(storage, scope);
    // The admission is spent only when the guard judged it (queue codes, a spent hold budget). Signed out,
    // busy, network, 5xx, a refusal of the order itself: it stays for the next attempt.
    if (adm && spendsAdmission(e)) { dropAdmission(); paintLeave(); }
    await orderFailed(e);
  } finally {
    setBusy(false);
    if (Date.now() >= unblockAt) placeBtn.disabled = false;
  }
}

async function orderFailed(e: unknown): Promise<void> {
  const code = e instanceof ApiError ? e.code : '';
  say('');
  if (code === 'UNAUTHENTICATED') return toLogin();
  // ADMISSION_USED (GO-API-124): this waiting-room turn already has an order; open it like ACTIVE_ORDER_EXISTS
  if (code === 'ACTIVE_ORDER_EXISTS' || code === 'ADMISSION_USED') {
    const id = e instanceof ApiError && typeof e.details.orderId === 'string' ? e.details.orderId : null;
    if (id && (await resumeOrder(id))) return;
  }
  // before the message: un-choosing those seats fires onChange, which clears errors
  if (code === 'SEAT_UNAVAILABLE') picker?.markUnavailable(unavailableSeatIds(e));
  showError(e);
  if (code === 'SEAT_UNAVAILABLE') void loadSeats(true); // past the browser cache: its copy had them free
  if (code === 'BOT_CHECK_FAILED') turnstile.reset();
  // the guard says the admission lapsed: same as the timer running out (after this attempt's busy flag drops)
  if (code === 'ADMISSION_EXPIRED') setTimeout(() => void admissionLapsed(), 0);
  if (['SOLD_OUT', 'INSUFFICIENT_QUANTITY', 'SALES_CLOSED', 'TICKET_TYPE_NOT_FOUND'].includes(code)) void reloadEvent(true);
  // "Đặt vé" stays off until the countdown shown in the error box reaches zero (same deadline)
  const shown = errorDeadline !== null ? Math.max(0, errorDeadline - Date.now()) : null;
  const spacing = holdRetryMs(e);
  if (spacing !== null) blockPlace(shown ?? (e instanceof ApiError && e.retryAfterS ? e.retryAfterS * 1000 : spacing));
  else if (e instanceof ApiError && e.retryAfterS && (e.status === 503 || e.status === 429 || code === 'IDEMPOTENCY_IN_PROGRESS')) {
    blockPlace(shown ?? e.retryAfterS * 1000);
  }
}

// ------------------------------------------------------------------ step 2: the order

function stopCountdown(): void {
  clearInterval(tick);
  tick = undefined;
}

function renderMethods(): void {
  const box = $('methods');
  const legend = $('methods-lbl');
  box.replaceChildren(legend, ...PAYMENT_METHODS.map((m, i) => {
    const input = el('input', { type: 'radio', name: 'method', value: m, id: `m-${m}` });
    if (i === 0) input.checked = true;
    return el('label', { for: `m-${m}` }, input, tc.methodLabel[m] ?? m);
  }));
}

function showOrder(v: OrderView, resumed: boolean): void {
  if (v.status !== 'PENDING_PAYMENT') {
    // paid or refunded elsewhere: the result page tells which (EXPIRED / CANCELLED never get here: resumeOrder)
    goTo(paymentResultUrl(v.orderId));
    return;
  }
  order = v;
  payRefused = false;
  clearError();
  setStep('ORDER');
  body.dataset.result = '201';
  $('title').textContent = tc.created;
  say(resumed ? tc.resumed : tc.created);
  detail.hidden = true;
  $('order-id').textContent = v.orderId;
  $('order-status').textContent = tc.pending;
  $('items').replaceChildren(...v.items.map((it) => el('li', {},
    el('span', { text: it.seatLabel ? `${it.name} · ${it.seatLabel}` : it.name }),
    el('span', { class: 'price', text: formatMoney(it.unitPrice) }))));
  $('total').textContent = formatMoney(v.pricing.total);
  payBtn.textContent = tc.pay(formatMoney(v.pricing.total));
  payBtn.disabled = false;
  cancelBtn.disabled = false;
  renderMethods();
  emailInput.value = v.buyerEmail ?? '';
  setEmailError(false);
  startCountdown(v);
  const show = event?.shows.find((x) => x.id === v.showId);
  $('order-show').textContent = show ? showLabel(show) : '';
  void renderBuyer();
}

/** What GET /v1/me told this page: the profile e-mail (null: none, so a typed one is saved), and whether it was read at all. */
let profileEmail: string | null = null;
let profileRead = false;
const editLink = $('edit-profile') as HTMLAnchorElement;
editLink.textContent = tc.editProfile;
editLink.href = `/account?next=${encodeURIComponent(location.pathname + location.search)}`;

/** Who buys (from the account): name, username, masked phone and the e-mail the tickets go to; read once per page. */
async function renderBuyer(): Promise<void> {
  try {
    const me = await api.call<{ fullName: string | null; username?: string | null; phone: string | null; email: string | null }>('GET', '/v1/me', { auth: true });
    profileEmail = me.data.email;
    profileRead = true;
    // the ticket mail goes to the order's e-mail, else the account's (typed text is never overwritten)
    if (!emailInput.value && me.data.email) emailInput.value = me.data.email;
    const rows: [string, string, string?][] = [];
    if (me.data.fullName) rows.push([tc.buyerName, me.data.fullName]);
    if (me.data.username) rows.push([tc.buyerUsername, me.data.username]);
    const phone = me.data.phone ? maskContact({ phone: me.data.phone, email: null }) : null;
    if (phone) rows.push([tc.buyerPhone, phone]);
    rows.push([tc.buyerEmail, emailInput.value.trim(), 'buyer-email-shown']);
    $('buyer').replaceChildren(...rows.flatMap(([k, v, id]) => [el('dt', { text: k }), el('dd', { text: v, ...(id ? { id } : {}) })]));
    $('buyer-sec').hidden = rows.length === 1 && !emailInput.value.trim();
  } catch {
    $('buyer-sec').hidden = true; // the order goes on without it
  }
}
/**
 * An e-mail typed at checkout is kept on the profile when the profile has none: best effort, never blocks the
 * redirect to the gateway (keepalive, and no longer than a second), never overwrites an existing one.
 */
async function saveProfileEmail(email: string): Promise<void> {
  if (!profileRead || profileEmail) return;
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    // emailIfUnset: the api sets it only while the profile still has none, so an e-mail saved meanwhile (another
    // tab) is never overwritten by this stale page.
    await Promise.race([
      api.call('PATCH', '/v1/me', { auth: true, body: { emailIfUnset: email }, keepalive: true }).then(() => { profileEmail = email; }),
      new Promise<void>((r) => { timer = setTimeout(r, 1_000); }),
    ]);
  } catch {
    // Every failure (4xx, 5xx, network, even a 401 after the session lapsed) is swallowed on purpose: the pay
    // request already succeeded, so the buyer is on the way to the gateway and the profile write is a courtesy.
  } finally {
    clearTimeout(timer);
  }
}

function startCountdown(v: OrderView): void {
  stopCountdown();
  const end = v.expiresAt ? Date.parse(v.expiresAt) : Number.NaN;
  const cd = $('countdown');
  const hold = $('hold');
  const paint = () => {
    const left = end - Date.now();
    cd.textContent = countdown(left);
    hold.classList.toggle('low', left < 120_000);
    if (Number.isFinite(end) && left <= 0) holdExpired();
  };
  hold.hidden = !Number.isFinite(end);
  paint();
  if (Number.isFinite(end)) tick = setInterval(paint, 1_000);
}

function holdExpired(): void {
  stopCountdown();
  closeHold(); // nothing left to give back
  paintLeave();
  if (slug) clearOrder(storage, slug);
  payBtn.disabled = true;
  cancelBtn.disabled = true;
  body.dataset.result = 'EXPIRED';
  $('order-status').textContent = t.result.led.expired;
  say(tc.holdExpired);
  detail.textContent = tc.holdExpired;
  detail.hidden = false;
  revealError(detail, { scroll: false }); // the buttons just went off by themselves: say why where the buyer is looking
  pickAgainBtn.hidden = false;
}

/** Shows order `id` when it still awaits payment (or sends a paid one to its result); false: choose tickets. */
async function resumeOrder(id: string): Promise<boolean> {
  try {
    const r = await api.call<OrderView>('GET', `/v1/me/orders/${encodeURIComponent(id)}`, { auth: true });
    if (r.data.status === 'EXPIRED' || r.data.status === 'CANCELLED') {
      // over: back to choosing tickets, not to a result page about an old order
      if (slug) clearOrder(storage, slug);
      return false;
    }
    if (r.data.status === 'PENDING_PAYMENT' && slug) saveOrder(storage, slug, { orderId: r.data.orderId, status: r.data.status });
    showOrder(r.data, true);
    return true;
  } catch (e) {
    if (e instanceof ApiError && e.code === 'UNAUTHENTICATED') toLogin();
    return false;
  }
}

const emailInput = $('buyer-email') as HTMLInputElement;
function setEmailError(on: boolean): void {
  const err = $('email-err');
  err.hidden = !on;
  err.textContent = on ? tc.emailInvalid : '';
  if (on) emailInput.setAttribute('aria-invalid', 'true'); else emailInput.removeAttribute('aria-invalid');
}
emailInput.addEventListener('input', () => {
  if (!$('email-err').hidden) setEmailError(false);
  const shown = document.getElementById('buyer-email-shown');
  if (shown) shown.textContent = emailInput.value.trim();
});

function chosenMethod(): string {
  return document.querySelector<HTMLInputElement>('input[name="method"]:checked')?.value ?? PAYMENT_METHODS[0]!;
}

async function pay(): Promise<void> {
  if (busy || !order || payRefused) return;
  const o = order;
  const email = validBuyerEmail(emailInput.value);
  if (!email) {
    setEmailError(true);
    emailInput.focus();
    return;
  }
  setEmailError(false);
  setBusy(true);
  payBtn.disabled = true;
  cancelBtn.disabled = true;
  clearError();
  const b = { method: chosenMethod(), buyerEmail: email };
  const scope = `pay:${o.orderId}`;
  const key = intentKey(storage, scope, b);
  try {
    const r = await api.call<{ attemptId: string; payUrl: string }>('POST', `/v1/me/orders/${encodeURIComponent(o.orderId)}/payments`, {
      auth: true, body: b, headers: { 'idempotency-key': key },
    });
    discardIntent(storage, scope);
    const to = safePayUrl(r.data.payUrl, location.origin, PAYMENT_HOSTS);
    if (!to) {
      // not a gateway we know: do not go there, and do not make another attempt (each one is a payment link)
      payRefused = true;
      say('');
      showError(new ApiError(502, 'PAYMENT_URL_REJECTED'));
      cancelBtn.disabled = false;
      return;
    }
    say(tc.paying);
    leaving = true; // to the gateway: no "Huỷ giữ vé?", no browser prompt
    paintLeave();
    await saveProfileEmail(email);
    go.assign(to);
    return; // leaving: the buttons stay off
  } catch (e) {
    if (!keepsIntent(e)) discardIntent(storage, scope);
    const code = e instanceof ApiError ? e.code : '';
    if (code === 'UNAUTHENTICATED') return toLogin();
    if (code === 'ORDER_NOT_PENDING') {
      goTo(paymentResultUrl(o.orderId));
      return;
    }
    showError(e);
    if (code === 'HOLD_ABOUT_TO_EXPIRE') {
      pickAgainBtn.hidden = false;
    } else if (e instanceof ApiError && e.retryAfterS && (e.status === 429 || e.status === 503 || code === 'IDEMPOTENCY_IN_PROGRESS')) {
      // RATE_LIMITED (payment create limit) and friends: "Thanh toán" comes back after Retry-After
      clearTimeout(payUnblockTimer);
      payUnblockTimer = setTimeout(() => { if (!busy && !payRefused && order) payBtn.disabled = false; }, e.retryAfterS * 1000);
    } else {
      payBtn.disabled = false;
    }
    cancelBtn.disabled = false;
  } finally {
    setBusy(false);
  }
}

async function cancel(): Promise<void> {
  if (busy || !order) return;
  const o = order;
  setBusy(true);
  payBtn.disabled = true;
  cancelBtn.disabled = true;
  clearError();
  say(tc.cancelling);
  const scope = `cancel:${o.orderId}`;
  const key = intentKey(storage, scope, {});
  try {
    await api.call('POST', `/v1/me/orders/${encodeURIComponent(o.orderId)}/cancel`, { auth: true, headers: { 'idempotency-key': key } });
    discardIntent(storage, scope);
    await backToPick(tc.cancelled);
    body.dataset.result = 'CANCELLED';
  } catch (e) {
    if (!keepsIntent(e)) discardIntent(storage, scope);
    const code = e instanceof ApiError ? e.code : '';
    if (code === 'UNAUTHENTICATED') return toLogin();
    if (code === 'ORDER_NOT_PENDING') {
      // paid, expired or cancelled meanwhile: the result page says which
      goTo(paymentResultUrl(o.orderId));
      return;
    }
    say('');
    showError(e);
    payBtn.disabled = payRefused;
    cancelBtn.disabled = false;
  } finally {
    setBusy(false);
  }
}

async function backToPick(message = ''): Promise<void> {
  if (slug) clearOrder(storage, slug);
  order = null;
  stopCountdown();
  detail.hidden = true;
  $('title').textContent = tc.title;
  await reloadEvent(true); // the order just ended (cancelled, expired …): the counts changed since our last read
  setStep('PICK');
  setTimeout(() => void refreshZones(false), COUNTS_SETTLE_MS); // and once more when they have settled
  paintAdmission(); // the admission is still this tab's: its time to buy shows again
  say(message);
}

// ------------------------------------------------------------------ leaving gives the place back

/** This tab holds the checkout place: a live admission, and no order of it paid (a paid one has left the page). */
function holdsPlace(): boolean {
  return pageAdmission() !== null && order?.status !== 'PAID';
}

/** The order open on the page still holds tickets (GO-API-143): leaving asks "Huỷ giữ vé?" first. */
function holdsHere(): boolean {
  return body.dataset.step === 'ORDER' && holdsTickets(order, leaving, Date.now());
}

function paintLeave(): void {
  const step = body.dataset.step;
  // hidden while a request of the checkout is on its way ("Đặt vé", pay, cancel): its answer decides first
  leaveBtn.hidden = !(step === 'PICK' || step === 'ORDER') || busy || !(holdsPlace() || holdsHere());
  guard.sync(holdsHere());
}

/** Where to go once the buyer confirmed (null: the dialog is closed). */
let leaveTo: (() => void) | null = null;
let leaving = false;

/** `to` at once when there is nothing to give back; otherwise ask in the page first. */
function askLeave(to: () => void): void {
  if (leaving || busy) return;
  if (holdsHere()) return askHold(to);
  if (!holdsPlace()) return to();
  leaveTo = to;
  openDialog(leaveDialog);
  leaveStay.focus();
}

function stay(): void {
  leaveTo = null;
  closeDialog(leaveDialog);
  refocus();
}

/** What had the focus when a dialog opened ("Ở lại" gives it back). */
let opener: HTMLElement | null = null;

/** Shows `dialog` over the page; everything else in the page is inert meanwhile. */
function openDialog(dialog: HTMLElement): void {
  if (dialog.hidden) {
    const a = document.activeElement;
    opener = a instanceof HTMLElement && a !== document.body && !dialog.contains(a) ? a : null;
  }
  dialog.hidden = false;
  for (const c of dialog.parentElement?.children ?? []) if (c !== dialog) c.setAttribute('inert', '');
}

function closeDialog(dialog: HTMLElement): void {
  dialog.hidden = true;
  for (const c of dialog.parentElement?.children ?? []) c.removeAttribute('inert');
}

/** Focus back to what opened the dialog (else "Rời khỏi trang mua vé", else "Thanh toán"). */
function refocus(): void {
  const to = opener && opener.isConnected && !opener.hidden ? opener : leaveBtn.hidden ? payBtn : leaveBtn;
  opener = null;
  to.focus();
}

/** Gives the checkout place back (best effort: the buyer goes even if queue-http does not answer). */
async function givePlaceBack(): Promise<void> {
  const adm = pageAdmission();
  if (adm) {
    const release = api.call('POST', releasePath(adm.admission), { auth: true, body: {} }).catch(() => undefined);
    await Promise.race([release, new Promise((r) => setTimeout(r, RELEASE_WAIT_MS))]);
  }
  dropAdmission();
  admissionUntil = null;
}

/** Gives the place back, then goes. */
async function leaveNow(): Promise<void> {
  const to = leaveTo;
  if (!to || leaving || busy) return;
  leaving = true;
  leaveTo = null;
  leaveGo.disabled = true;
  leaveStay.disabled = true;
  await givePlaceBack();
  // the memo goes too (the pending order itself is left to expire, or to be cancelled from "Đơn của tôi")
  if (slug && order?.status !== 'PAID') clearOrder(storage, slug);
  closeDialog(leaveDialog);
  body.dataset.result = 'LEFT';
  to();
}
/** How long leaving waits for the release before going anyway. */
const RELEASE_WAIT_MS = 3_000;

// ---- "Huỷ giữ vé?" (GO-API-143)

/** Where "Huỷ giữ vé và rời trang" / "Giữ vé, rời trang" go (null: the dialog is closed). */
let holdTo: (() => void) | null = null;
/** The dialog answers the browser's Back: "Ở lại" puts the guard entry back. */
let holdByBack = false;

/** Back popped the guard entry while the order holds tickets: ask; leaving goes back where the buyer came from. */
const guard = new LeaveGuard(window, () => {
  if (busy || leaving) { guard.arm(); return; } // a request on its way decides first
  if (!leaveDialog.hidden) stay();
  askHold(() => guard.back(() => go.assign('/events')), true);
});

function paintHoldAsk(): void {
  const left = holdLeftMs(order, Date.now());
  holdAsk.textContent = tc.holdAsk(left === null ? null : countdown(left));
}

function askHold(to: () => void, byBack = false): void {
  holdTo = to;
  holdByBack = byBack;
  paintHoldAsk();
  openDialog(holdDialog);
  holdStay.focus();
}

function closeHold(): void {
  holdTo = null;
  closeDialog(holdDialog);
  if (holdByBack) guard.arm();
  holdByBack = false;
}

function holdStayNow(): void {
  closeHold();
  refocus();
}

/** "Giữ vé, rời trang": the order, its memo and the admission stay (back on this page, it shows again). */
function holdKeepNow(): void {
  const to = holdTo;
  if (!to || leaving || busy) return;
  holdTo = null;
  holdByBack = false;
  closeDialog(holdDialog);
  leaving = true;
  paintLeave();
  body.dataset.result = 'LEFT';
  to();
}

function holdButtons(disabled: boolean): void {
  for (const b of [holdRelease, holdKeep, holdStay]) b.disabled = disabled;
}

/**
 * "Huỷ giữ vé và rời trang": cancels the order (its own Idempotency-Key, as "Huỷ đơn"), gives the checkout place
 * back, then goes. An order already over (paid, expired, cancelled: ORDER_NOT_PENDING) just goes; any other
 * failure stays on the page and says why.
 */
async function holdReleaseNow(): Promise<void> {
  const to = holdTo;
  const o = order;
  if (!to || !o || leaving || busy) return;
  setBusy(true);
  holdDialog.focus(); // the buttons go off while the cancel is on its way: the focus stays in the dialog
  holdButtons(true);
  payBtn.disabled = true;
  cancelBtn.disabled = true;
  clearError();
  say(tc.cancelling);
  const scope = `cancel:${o.orderId}`;
  const key = intentKey(storage, scope, {});
  try {
    await api.call('POST', `/v1/me/orders/${encodeURIComponent(o.orderId)}/cancel`, { auth: true, headers: { 'idempotency-key': key } });
    discardIntent(storage, scope);
  } catch (e) {
    if (!keepsIntent(e)) discardIntent(storage, scope);
    const code = e instanceof ApiError ? e.code : '';
    if (code !== 'ORDER_NOT_PENDING') {
      holdButtons(false);
      setBusy(false);
      closeHold();
      if (code === 'UNAUTHENTICATED') return toLogin();
      payBtn.disabled = payRefused;
      cancelBtn.disabled = false;
      say('');
      showError(e);
      return;
    }
  }
  // the tickets are back on sale (or the order was over already): the checkout place goes too
  leaving = true;
  await givePlaceBack();
  if (slug) clearOrder(storage, slug);
  holdTo = null;
  holdByBack = false;
  closeDialog(holdDialog);
  holdButtons(false);
  setBusy(false);
  body.dataset.result = 'CANCELLED';
  to();
}

/** Keeps Tab inside an open dialog; Escape is "Ở lại". */
function dialogKeys(dialog: HTMLElement, onEscape: () => void): void {
  dialog.addEventListener('keydown', (ev) => {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      onEscape();
      return;
    }
    if (ev.key !== 'Tab') return;
    const items = [...dialog.querySelectorAll<HTMLButtonElement>('button')].filter((b) => !b.disabled && !b.hidden);
    if (items.length === 0) return;
    const first = items[0]!;
    const last = items[items.length - 1]!;
    if (ev.shiftKey && document.activeElement === first) {
      ev.preventDefault();
      last.focus();
    } else if (!ev.shiftKey && document.activeElement === last) {
      ev.preventDefault();
      first.focus();
    }
  });
}

// the site's own ways off this page: the logo, the top bar's links (Sự kiện, the account), "Về danh sách sự
// kiện", "Sửa thông tin" and "Đăng xuất". Captured (on body, their ancestor) before their own handlers; a
// modified click (new tab) leaves this page alone.
body.addEventListener('click', (ev) => {
  if (leaving || !(ev.target instanceof Element)) return;
  const link = ev.target.closest<HTMLAnchorElement>('a.logo[href], #nav a[href], #to-events[href], #edit-profile[href]');
  const logout = link ? null : ev.target.closest<HTMLButtonElement>('#logout');
  if (!link && !logout) return;
  if (link && (ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey)) return;
  if (!holdsPlace() && !holdsHere()) return;
  ev.preventDefault();
  ev.stopImmediatePropagation();
  if (busy) return; // an order (or payment) on its way: no leaving until it answers
  askLeave(link ? () => go.assign(link.href) : () => logout!.click());
}, true);
leaveBtn.addEventListener('click', () => askLeave(() => go.assign('/events')));
leaveStay.addEventListener('click', stay);
leaveGo.addEventListener('click', () => void leaveNow());
dialogKeys(leaveDialog, stay);
holdRelease.addEventListener('click', () => void holdReleaseNow());
holdKeep.addEventListener('click', holdKeepNow);
holdStay.addEventListener('click', holdStayNow);
dialogKeys(holdDialog, () => { if (!busy) holdStayNow(); });

// Back from the gateway or from a page left with "Giữ vé, rời trang" may restore this page from the bfcache as it
// was when it left (leaving set, buttons off): the order is read again and the page painted from it.
window.addEventListener('pageshow', (ev) => {
  if (!ev.persisted || !leaving) return;
  void restored();
});

async function restored(): Promise<void> {
  leaving = false;
  leaveGo.disabled = false;
  leaveStay.disabled = false;
  closeDialog(leaveDialog);
  closeHold();
  const id = order?.orderId ?? (slug ? readOrder(storage, slug)?.orderId : undefined);
  if (id) await reread(id);
  else paintLeave();
}

/**
 * The order read again after a restore. Still awaiting payment: shown again (guard and "Thanh toán" back); paid:
 * its result; over (EXPIRED / CANCELLED): choosing again. Signed out: the login (the memo stays for the return).
 * Any other failure (network, 5xx) keeps the order screen and its memo, says why and offers "Thử lại".
 */
async function reread(id: string): Promise<void> {
  let v: OrderView;
  try {
    v = (await api.call<OrderView>('GET', `/v1/me/orders/${encodeURIComponent(id)}`, { auth: true })).data;
  } catch (e) {
    if (e instanceof ApiError && e.code === 'UNAUTHENTICATED') return toLogin();
    paintLeave();
    showError(e, { retry: () => void reread(id) });
    return;
  }
  if (v.status === 'EXPIRED' || v.status === 'CANCELLED') {
    if (slug) clearOrder(storage, slug);
    if (order) await backToPick();
    else paintLeave();
    return;
  }
  if (v.status === 'PENDING_PAYMENT' && slug) saveOrder(storage, slug, { orderId: v.orderId, status: v.status });
  showOrder(v, true);
}

// ------------------------------------------------------------------ load

async function loadEvent(fresh = false): Promise<CatalogEvent> {
  const r = await api.call<CatalogEvent>('GET', `/v1/events/${slug}`, { fresh });
  // an old link: the api answered 301 to the current slug and fetch followed it
  if (slug && movedEventPath(slug, r.data.slug)) {
    slug = r.data.slug;
    history.replaceState(history.state, '', `/checkout/${r.data.slug}${location.search}`);
  }
  return r.data;
}

async function reloadEvent(fresh = false): Promise<void> {
  try {
    event = await loadEvent(fresh);
    seatsFresh = fresh;
    renderShows(true);
    seatsFresh = false;
  } catch {
    // the counts stay as they were; the next attempt answers for itself
  }
}

async function init(): Promise<void> {
  clearError();
  setStep('LOADING');
  if (!slug) {
    setStep('ERROR');
    showError(new ApiError(404, 'EVENT_NOT_FOUND'));
    return;
  }
  // signed out in this tab and no refresh cookie: log in first, the admission stays where it is
  try {
    if (!api.token() && !(await api.refresh())) return toLogin();
  } catch (e) {
    setStep('ERROR');
    showError(e, { retry: () => void init() }); // the refresh itself failed (network / 5xx): offer a retry
    return;
  }
  try {
    event = await loadEvent();
  } catch (e) {
    setStep('ERROR');
    say('');
    showError(e, e instanceof ApiError && e.status === 404 ? {} : { retry: () => void init() });
    return;
  }
  $('event-title').textContent = event.title;
  document.title = `${event.title} — DTicket`;
  // a reload (or a return from the gateway's back button) shows the order awaiting payment again
  admissionUntil = admissionDeadline(pageAdmission());
  const memo = readOrder(storage, slug);
  if (memo && (await resumeOrder(memo.orderId))) return;
  if (memo) clearOrder(storage, slug);
  setStep('PICK');
  paintAdmission();
  say('');
  renderShows(false);
  turnstile.ready().catch(() => { /* reported on "Đặt vé" */ });
}

pickForm.addEventListener('submit', (ev) => {
  ev.preventDefault();
  void place();
});
showSelect.addEventListener('change', () => {
  const s = event?.shows.find((x) => x.id === showSelect.value);
  if (s) selectShow(s);
});
payBtn.addEventListener('click', () => void pay());
cancelBtn.addEventListener('click', () => void cancel());
retryBtn.addEventListener('click', () => { const f = retryAction; clearError(); f?.(); });
pickAgainBtn.addEventListener('click', () => void backToPick());

void init();
