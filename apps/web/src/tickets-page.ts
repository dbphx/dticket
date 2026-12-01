// /tickets "Vé của tôi" (spec 03 §2.5): the buyer's tickets grouped by show (GET /v1/me/tickets?upcoming=true,
// "Sắp tới"; upcoming=false, "Đã qua", loaded on first view), each with its signed QR drawn here (qr-render.ts),
// "Phóng to QR" (a full-screen white QR), VOID → "Vé đã huỷ", CHECKED_IN → "Đã vào cổng lúc hh:mm". Works at the
// gate without network: the last upcoming answer is kept in localStorage (MY_TICKETS_KEY = {data, savedAt}) and
// shown with "Cập nhật lúc hh:mm" when the api cannot be reached; the page shell itself comes from the /tickets
// service worker (tickets-sw.ts). Times are Asia/Ho_Chi_Minh.
import { ApiError } from './api.js';
import { formatDateTime, vnParts } from './format.js';
import { go } from './go.js';
import { loginUrl } from './nav.js';
import { qrSvg } from './qr-render.js';
import { $, el, MY_TICKETS_KEY, shell } from './shell.js';
import { localStore, sdel, sget, sset } from './storage.js';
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

const { t, api } = shell('tickets', 'Vé của tôi');
const tt = t.tickets;
const lang = t.lang === 'en' ? 'en' : 'vi';
const local = localStore();
const body = document.body;
const offline = $('offline');
const loadError = $('load-error');
const full = $('qr-full');

document.title = `${tt.title} — DTicket`;
$('title').textContent = tt.title;
$('hint').textContent = tt.hint;
$('tabs').setAttribute('aria-label', tt.tabsLabel);
$('tab-upcoming').textContent = tt.upcoming;
$('tab-past').textContent = tt.past;
$('checking').textContent = t.loading;

const p2 = (n: number) => String(n).padStart(2, '0');
function hhmm(iso: string): string {
  const v = vnParts(iso);
  return `${p2(v.hh)}:${p2(v.mm)}`;
}

function isMine(x: unknown): x is Mine {
  return !!x && typeof x === 'object' && Array.isArray((x as Mine).shows);
}

/** The saved copy, or null (nothing, unreadable, or storage blocked: sget never throws). */
function readSaved(): { data: Mine; savedAt: string } | null {
  const raw = sget(local, MY_TICKETS_KEY);
  if (!raw) return null;
  try {
    const v = JSON.parse(raw) as { data?: unknown; savedAt?: unknown };
    if (isMine(v.data) && typeof v.savedAt === 'string' && !Number.isNaN(Date.parse(v.savedAt))) return { data: v.data, savedAt: v.savedAt };
  } catch {
    // a damaged copy: as if none
  }
  return null;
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

function render(which: Which, data: Mine): void {
  const panel = $(`panel-${which}`);
  if (data.shows.length === 0) {
    panel.replaceChildren(el('p', { class: 'empty muted', text: which === 'upcoming' ? tt.emptyUpcoming : tt.emptyPast }));
    return;
  }
  panel.replaceChildren(...data.shows.map((s) => {
    const sec = el('section', { class: 'show', 'data-show': s.showId },
      el('h2', { text: s.eventTitle }));
    if (s.showName) sec.append(el('p', { class: 'show-name', text: s.showName }));
    if (s.startsAt) sec.append(el('p', { class: 'when', text: formatDateTime(s.startsAt, lang) }));
    sec.append(el('p', { class: 'where', text: [s.venueName, s.venueAddress].filter(Boolean).join(', ') }));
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
  sdel(local, MY_TICKETS_KEY); // the session is gone: so is the copy of its QR codes
  go.replace(loginUrl(location.pathname + location.search));
  return true;
}

async function loadUpcoming(): Promise<void> {
  try {
    const data = await fetchMine('upcoming');
    render('upcoming', data);
    sset(local, MY_TICKETS_KEY, JSON.stringify({ data, savedAt: new Date().toISOString() }));
    offline.hidden = true;
    body.dataset.state = 'READY';
  } catch (e) {
    if (signedOut(e)) return;
    // no network (or the api is down): the copy of the last answer, saying how old it is
    const saved = readSaved();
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
async function loadPast(): Promise<void> {
  if (pastLoaded) return;
  pastLoaded = true;
  try {
    render('past', await fetchMine('past'));
  } catch (e) {
    if (signedOut(e)) return;
    pastLoaded = false; // try again on the next visit of the tab
    $('panel-past').replaceChildren(el('p', { class: 'error', role: 'alert', text: tt.loadFailed }));
  }
}

// the upcoming tab first, always (at the gate); no remembered choice
tablist($('tabs'), { fallback: 'upcoming', onChange: (id) => { if (id === 'past') void loadPast(); } });
void loadUpcoming();

// the page shell offline (production build only: the worker file exists in dist)
if (import.meta.env.PROD && 'serviceWorker' in navigator) {
  navigator.serviceWorker.register('/tickets-sw.js', { scope: '/tickets' }).catch(() => {
    // no offline shell (private mode, old browser): the page still works online and keeps its copy
  });
}
