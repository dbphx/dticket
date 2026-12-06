// /tickets "Vé của tôi" (spec 03 §2.5): the buyer's tickets grouped by show (GET /v1/me/tickets?upcoming=true,
// "Sắp tới"; upcoming=false, "Đã qua", loaded on first view), each with its signed QR drawn here (qr-render.ts),
// "Phóng to QR" (a full-screen white QR), VOID → "Vé đã huỷ", CHECKED_IN → "Đã vào cổng lúc hh:mm". Works at the
// gate without network: the last upcoming answer is kept in localStorage (MY_TICKETS_KEY = {data, savedAt}) and
// shown with "Cập nhật lúc hh:mm" when the api cannot be reached; the page shell itself comes from the /tickets
// service worker (tickets-sw.ts). Times are Asia/Ho_Chi_Minh.
// "Quản lý vé" (GO-API-144): the same page at /me/tickets (the account menu's link) with a third tab, "Đơn hàng"
// (orders-panel.ts); ?tab=upcoming|past|orders picks the tab, ?show=<id> keeps one show's tickets ("Xem vé" of
// a paid order). /tickets (the ticket e-mail's link) is the same page and keeps its offline shell.
import { ApiError } from './api.js';
import { saveOrder } from './admission.js';
import { formatDateTime, vnParts } from './format.js';
import { go } from './go.js';
import { loginUrl, MANAGE_TICKETS_URL, type TicketsTab } from './nav.js';
import { ordersPanel, type OrderSummary } from './orders-panel.js';
import { qrSvg } from './qr-render.js';
import { forgetMine, readMine, saveMine, tokenSubject } from './my-tickets-store.js';
import { mascotEl } from './mascot.js';
import { $, el, shell } from './shell.js';
import { localStore } from './storage.js';
import { clamp } from './clamp.js';
import { tablist } from './tabs.js';

interface MyTicket {
  id: string; code: string; status: string; ticketTypeName: string;
  seatLabel?: string | null; zoneCode?: string | null; qr?: string | null; checkedInAt?: string | null; voidReason?: string | null;
}
interface MyShow {
  showId: string; eventId: string; eventTitle: string; showName: string; startsAt: string | null;
  venueName: string; venueAddress: string; tickets: MyTicket[];
}
interface Mine { shows: MyShow[] }
type Which = 'upcoming' | 'past';

const { t, api, storage } = shell('tickets', 'Vé của tôi');
const tt = t.tickets;
const manage = location.pathname.replace(/\/$/, '') === MANAGE_TICKETS_URL;
const params = new URLSearchParams(location.search);
const TABS: readonly TicketsTab[] = ['upcoming', 'past', 'orders'];
const askedTab = TABS.find((x) => x === params.get('tab')) ?? null;
/** ?show=: only this show's tickets ("Xem vé" of an order); cleared by "Xem tất cả vé". */
let onlyShow: string | null = params.get('show') || null;
let onlyTitle = '';
const lang = t.lang === 'en' ? 'en' : 'vi';
const local = localStore();
const body = document.body;
const offline = $('offline');
const loadError = $('load-error');
const full = $('qr-full');

const pageTitle = manage ? tt.manageTitle : tt.title;
document.title = `${pageTitle} — DTicket`;
$('title').textContent = pageTitle;
$('hint').textContent = tt.hint;
$('tabs').setAttribute('aria-label', tt.tabsLabel);
$('tab-upcoming').textContent = tt.upcoming;
$('tab-past').textContent = tt.past;
$('tab-orders').textContent = tt.orders;
$('filter-clear').textContent = tt.showAll;
$('checking').textContent = t.loading;

const p2 = (n: number) => String(n).padStart(2, '0');
function hhmm(iso: string): string {
  const v = vnParts(iso);
  return `${p2(v.hh)}:${p2(v.mm)}`;
}

function isMine(x: unknown): x is Mine {
  return !!x && typeof x === 'object' && Array.isArray((x as Mine).shows);
}


function seatText(k: MyTicket): string {
  if (k.seatLabel) return tt.seat(k.seatLabel);
  if (k.zoneCode) return tt.zone(k.zoneCode);
  return tt.freeSeating;
}

function statusText(k: MyTicket): string {
  if (k.status === 'VOID') return tt.voided;
  if (k.status === 'CHECKED_IN' && k.checkedInAt) return tt.checkedIn(hhmm(k.checkedInAt));
  return '';
}

let opener: HTMLElement | null = null;

function openFull(k: MyTicket, s: MyShow, from: HTMLElement): void {
  const svg = k.qr ? qrSvg(document, k.qr, tt.qrLabel(k.code)) : null;
  if (!svg) return;
  const close = el('button', { type: 'button', class: 'close btn secondary', text: tt.close });
  close.addEventListener('click', closeFull);
  full.replaceChildren(
    close,
    svg,
    el('p', { class: 'code', text: k.code }),
    el('p', { class: 'full-meta', text: `${k.ticketTypeName} · ${seatText(k)}` }),
    el('p', { class: 'full-meta', text: s.eventTitle }),
  );
  full.setAttribute('aria-label', tt.qrLabel(k.code));
  full.hidden = false;
  body.classList.add('qr-open');
  opener = from;
  close.focus();
}

function closeFull(): void {
  if (full.hidden) return;
  full.hidden = true;
  full.replaceChildren();
  body.classList.remove('qr-open');
  opener?.focus();
  opener = null;
}

document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') closeFull();
});

function ticketItem(k: MyTicket, s: MyShow): HTMLElement {
  const li = el('li', { class: 'my-ticket', 'data-ticket': k.id, 'data-status': k.status });
  const info = el('div', { class: 'ticket-info' },
    el('p', { class: 'type', text: k.ticketTypeName }),
    el('p', { class: 'seat', text: seatText(k) }),
    el('p', { class: 'code-row' }, el('span', { class: 'lbl', text: tt.codeLabel }), ' ', el('span', { class: 'code mono-id', text: k.code })),
  );
  const st = statusText(k);
  if (st) info.append(el('p', { class: `status${k.status === 'VOID' ? ' void' : ''}`, text: st }));
  li.append(info);
  // a VOID ticket never shows a QR (the api sends none); a damaged one neither
  const svg = k.status !== 'VOID' && k.qr ? qrSvg(document, k.qr, tt.qrLabel(k.code)) : null;
  if (svg) {
    const zoom = el('button', { type: 'button', class: 'zoom btn secondary', text: tt.zoom });
    zoom.addEventListener('click', () => openFull(k, s, zoom));
    li.append(el('div', { class: 'qr-box' }, svg), zoom);
  }
  return li;
}

const shown: Partial<Record<Which, Mine>> = {};

function paintFilter(): void {
  const bar = $('filter');
  bar.hidden = !onlyShow;
  if (onlyShow) clamp($('filter-text'), 1, tt.filtered(onlyTitle || onlyShow));
}

function render(which: Which, all: Mine): void {
  shown[which] = all;
  const panel = $(`panel-${which}`);
  const data = onlyShow ? { shows: all.shows.filter((s) => s.showId === onlyShow) } : all;
  if (onlyShow && data.shows[0]) onlyTitle = data.shows[0].eventTitle;
  paintFilter();
  if (onlyShow && data.shows.length === 0) {
    panel.replaceChildren(el('div', { class: 'state' }, mascotEl(document, 'confused'), el('p', { class: 'empty muted', text: tt.notFound })));
    return;
  }
  if (data.shows.length === 0) {
    panel.replaceChildren(el('div', { class: 'state' }, mascotEl(document, 'sleepy'),
      el('p', { class: 'empty muted', text: which === 'upcoming' ? tt.emptyUpcoming : tt.emptyPast })));
    return;
  }
  panel.replaceChildren(...data.shows.map((s) => {
    const sec = el('section', { class: 'show', 'data-show': s.showId },
      el('h2', { text: s.eventTitle }));
    if (s.showName) sec.append(el('p', { class: 'show-name', text: s.showName }));
    if (s.startsAt) sec.append(el('p', { class: 'when', text: formatDateTime(s.startsAt, lang) }));
    sec.append(clamp(el('p', { class: 'where' }), 1, [s.venueName, s.venueAddress].filter(Boolean).join(', ')));
    sec.append(el('ul', { class: 'my-tickets' }, ...s.tickets.map((k) => ticketItem(k, s))));
    return sec;
  }));
}

async function fetchMine(which: Which): Promise<Mine> {
  const r = await api.call<Mine>('GET', `/v1/me/tickets?upcoming=${which === 'upcoming'}`, { auth: true });
  if (!isMine(r.data)) throw new ApiError(r.status, 'BAD_RESPONSE');
  return r.data;
}

function signedOut(e: unknown): boolean {
  if (!(e instanceof ApiError) || e.status !== 401) return false;
  forgetMine(local); // the session is gone: so is the copy of its QR codes
  go.replace(loginUrl(location.pathname + location.search));
  return true;
}

async function loadUpcoming(): Promise<void> {
  try {
    const data = await fetchMine('upcoming');
    render('upcoming', data);
    saveMine(local, tokenSubject(api.token()), data); // bound to the account it was fetched with
    offline.hidden = true;
    body.dataset.state = 'READY';
  } catch (e) {
    if (signedOut(e)) return;
    // no network (or the api is down): the copy of the last answer, saying how old it is
    // only this account's copy (another one's is deleted); no token in this tab: the owner cannot be checked,
    // the copy is the last signed-in buyer's (every sign-in and sign-out drops it)
    const saved = readMine(local, tokenSubject(api.token()), isMine);
    if (saved) {
      render('upcoming', saved.data);
      offline.textContent = tt.updatedAt(hhmm(saved.savedAt));
      offline.hidden = false;
      body.dataset.state = 'CACHED';
    } else {
      loadError.textContent = tt.loadFailed;
      loadError.hidden = false;
      body.dataset.state = 'ERROR';
    }
  } finally {
    $('checking').hidden = true;
  }
}

let pastLoaded = false;
let pastLoading: Promise<void> | null = null;
/** The past tickets, once (a call while they load waits for the same load). */
function loadPast(): Promise<void> {
  pastLoading ??= readPast().finally(() => { pastLoading = null; });
  return pastLoading;
}
async function readPast(): Promise<void> {
  if (pastLoaded) return;
  pastLoaded = true;
  try {
    const data = await fetchMine('past');
    render('past', data);
  } catch (e) {
    if (signedOut(e)) return;
    pastLoaded = false; // try again on the next visit of the tab
    $('panel-past').replaceChildren(el('p', { class: 'error', role: 'alert', text: tt.loadFailed }));
  }
}

// "Đơn hàng" (orders-panel.ts): loaded on its first view
const confirmBox = $('cancel-confirm');
function confirmCancel(code: string, from: HTMLElement): Promise<boolean> {
  const yes = $('cc-yes') as HTMLButtonElement;
  const no = $('cc-no') as HTMLButtonElement;
  $('cc-title').textContent = t.orders.confirmTitle;
  $('cc-body').textContent = t.orders.confirmBody(code);
  yes.textContent = t.orders.confirmYes;
  no.textContent = t.orders.confirmNo;
  confirmBox.hidden = false;
  body.classList.add('dialog-open');
  no.focus(); // the safe answer first
  return new Promise((done) => {
    const finish = (ok: boolean) => {
      confirmBox.hidden = true;
      body.classList.remove('dialog-open');
      confirmBox.removeEventListener('keydown', keys);
      yes.removeEventListener('click', onYes);
      no.removeEventListener('click', onNo);
      if (!ok) from.focus();
      done(ok);
    };
    const onYes = () => finish(true);
    const onNo = () => finish(false);
    const keys = (e: KeyboardEvent) => {
      if (e.key === 'Escape') { e.preventDefault(); finish(false); }
      else if (e.key === 'Tab') { // two buttons: the focus stays in the dialog
        e.preventDefault();
        (document.activeElement === yes ? no : yes).focus();
      }
    };
    confirmBox.addEventListener('keydown', keys);
    yes.addEventListener('click', onYes);
    no.addEventListener('click', onNo);
  });
}

function setUrl(tab: string): void {
  const q = new URLSearchParams({ tab });
  if (onlyShow && tab !== 'orders') q.set('show', onlyShow);
  history.replaceState(history.state, '', `${location.pathname}?${q.toString()}`);
}

let tabs: ReturnType<typeof tablist> | null = null;
let upcomingReady: Promise<void> = Promise.resolve();
const orders = ordersPanel({
  doc: document, panel: $('panel-orders'), api, t, lang, storage,
  confirm: confirmCancel,
  signedOut,
  resume: (o: OrderSummary) => {
    // the checkout resumes the order it finds in this tab's memo (checkout.ts init)
    saveOrder(storage, o.eventSlug, { orderId: o.orderId, status: 'PENDING_PAYMENT' });
    go.assign(`/checkout/${encodeURIComponent(o.eventSlug)}`);
  },
  viewTickets: (o: OrderSummary) => void viewShow(o.showId, o.eventTitle),
});

/** "Xem vé" of an order: its show's tickets in the tab that has them (upcoming first, else past). */
async function viewShow(showId: string, title: string): Promise<void> {
  onlyShow = showId;
  onlyTitle = title;
  paintFilter();
  // the tab that has the show's tickets, once known: upcoming (being read since the page opened), else past
  await upcomingReady;
  let tab: Which = 'upcoming';
  if (!shown.upcoming?.shows.some((s) => s.showId === showId)) {
    await loadPast();
    if (shown.past?.shows.some((s) => s.showId === showId)) tab = 'past';
  }
  if (onlyShow !== showId) return; // "Xem tất cả vé" (or another order) meanwhile
  const d = shown[tab];
  if (d) render(tab, d);
  tabs?.select(tab, { focus: true });
  paintFilter();
}

$('filter-clear').addEventListener('click', () => {
  onlyShow = null;
  onlyTitle = '';
  for (const w of ['upcoming', 'past'] as const) { const d = shown[w]; if (d) render(w, d); }
  paintFilter();
  setUrl(tabs?.current() ?? 'upcoming');
  $('title').focus();
});

// the upcoming tab first (at the gate) unless the link asks for another; no remembered choice
tabs = tablist($('tabs'), {
  fallback: 'upcoming', initial: askedTab,
  onChange: (id) => {
    body.dataset.tab = id;
    if (id === 'past') void loadPast();
    if (id === 'orders') void orders.load();
    if (tabs) setUrl(id);
  },
});
paintFilter();
upcomingReady = loadUpcoming();
// the page shell offline (production build only: the worker file exists in dist)
if (import.meta.env.PROD && 'serviceWorker' in navigator) {
  // the same worker for both addresses of the page: /tickets (the ticket e-mail) and /me/tickets (Quản lý vé)
  for (const scope of ['/tickets', MANAGE_TICKETS_URL]) {
    navigator.serviceWorker.register('/tickets-sw.js', { scope }).catch(() => {
      // no offline shell (private mode, old browser): the page still works online and keeps its copy
    });
  }
}
