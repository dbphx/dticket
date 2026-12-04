// dticket backoffice: event management (spec 01 §1.3, §5.3; spec 04 §5). Hash routes:
//   #/login            staff sign-in (dev: a staff UUID sent as X-Dev-Staff)
//   #/events           list, filter by status
//   #/events/new       create (DRAFT)
//   #/events/{id}?tab= one workspace per event: overview (checklist, sales, waiting room), info (content, link /
//                      slug with a 301 once published, cover, listed), schedule (sale time, shows), tickets (types,
//                      prices), seats (seat map per show), waiting (the waiting-room switch, settings, live numbers),
//                      limits (per account / show / order), risk (anti-bot flags of its shows), checkin (Soát vé: gates, scanner devices, live numbers, CSV); publish / sale / cancel
//   #/venues           venues; #/venues/{id}: upload / download the seat map (JSON), preview
//   #/risk             checkout anti-bot flags (07 §8.1): score per customer, dismiss / block the customer
//   #/sales            sales reconciliation (GO-API-129): sold tickets with buyer + payment, totals, CSV; filters in the hash
//   #/emails           ticket e-mails (status / orderId / eventId filters); #/emails/{id}: preview, text, resend
//   #/trace            event trace (GO-API-131, "Truy vết"): every event of one order / customer / transaction / jti / IP, in time order
import { currentTrigger, trackTriggers, withBusy } from './busy.js';
import './style.css';
import { AdminApi, ApiError } from './api.js';
import { CreateId } from './create-id.js';
import { countsText, downloadLink, fetchSeatMap, seatMapPreview, seatMapUploader } from './seatmap.js';
import { askInPage, field, h, slugify, val } from './dom.js';
import { saleAction, stoppedLine } from './sale.js';
import { MAX_COVER_BYTES, uploadCover, validSlug } from './media.js';
import { checkinTab } from './checkin.js';
import { riskFlagsView } from './risk.js';
import { EMAIL_FILTERS, emailDetailView, emailsTable } from './emails.js';
import { salesFilterForm, salesFilterFromParams, salesHash, salesView } from './sales.js';
import { traceFilterFromParams, traceForm, traceHash, traceView } from './trace.js';
import { publicEventUrl } from './public-site.js';
import { codeFromName, readiness, type EventTab } from './readiness.js';
import { earlySaleNotice, effectiveMaxActive, gateLabel, liveBox, loadGate, waitingRoomTab, type WrViewData } from './waitingroom.js';
import { drawable, sectionMap } from './sectionmap.js';
import { PROVINCES, hasSeatMap, provinceName, seatMapSummary, venueLabel, type VenueOption } from './venues.js';
import { errorMessage, formatVnTime, formatVnd, fromVnInput, parseVnd, statusLabel, toVnInput } from './format.js';

type Option = VenueOption;
interface ShowSection { code: string; name: string; color: string | null; geometry: string | null; seats: number; assigned: number; ticketTypes: string[]; zone?: boolean }
interface TicketType {
  id: string; code: string; name: string; price: number; mode: 'GA' | 'SEATED'; capacity: number | null; held: number; sold: number;
  available: number | null; minPerOrder: number; maxPerOrder: number; saleStartsAt: string; saleEndsAt: string; status: string;
  /** A zone ticket: GA sold in this zone section of the show's map (buyers pick the area, then a quantity). */
  zoneCode?: string | null;
}
interface Show {
  id: string; eventId: string; venueId: string; venueName: string; name: string | null; startsAt: string; endsAt: string; status: string;
  rescheduledFrom: string | null; ticketTypes: TicketType[]; sections: ShowSection[]; seatmapViewBox: number[] | null;
  maxTicketsPerCustomer: number | null;
}
interface EventView {
  id: string; slug: string; title: string; summary: string; descriptionHtml: string; categoryId: string; organizerName: string;
  status: string; isListed: boolean; saleOpensAt: string | null; firstShowAt: string | null; holdTtlSeconds: number;
  maxTicketsPerCustomerPerShow: number; cancelReason: string | null; saleStoppedAt: string | null; shows: Show[];
  coverMediaId: string | null; coverUrl: string | null; coverSrcset: string | null;
}
interface ListItem {
  id: string; slug: string; title: string; status: string; firstShowAt: string | null; saleOpensAt: string | null;
  showCount: number; capacity: number; sold: number; coverUrl: string | null;
}

const DEV_STAFF = '00000000-0000-4000-8000-0000000000a1';
const api = new AdminApi({ storage: sessionStorage });
const app = document.getElementById('app')!;

let flashMsg: { kind: 'ok' | 'err'; text: string } | null = null;

function flash(kind: 'ok' | 'err', text: string): void {
  flashMsg = { kind, text };
  const box = document.getElementById('flash');
  if (box) paintFlash(box);
}

function paintFlash(box: HTMLElement): void {
  box.replaceChildren();
  if (!flashMsg) return;
  box.append(h('div', { class: `flash flash-${flashMsg.kind}`, role: flashMsg.kind === 'err' ? 'alert' : 'status' }, flashMsg.text));
}

function go(hash: string): void {
  if (location.hash === hash) void route();
  else location.hash = hash;
}

function badge(status: string): HTMLElement {
  return h('span', { class: `badge badge-${status.toLowerCase()}`, 'data-status': status }, statusLabel(status));
}

/** The signed-in staff id, short ("…0000a1"); the full id is the tooltip. */
function staffShort(id: string | null): string {
  return id ? `…${id.slice(-6)}` : '';
}

function shell(...content: (Node | null)[]): void {
  const box = h('div', { id: 'flash' });
  paintFlash(box);
  flashMsg = null;
  const here = location.hash.split('?')[0] ?? '';
  app.replaceChildren(
    h('div', { class: 'layout' },
      h('aside', { class: 'side' },
        h('a', { href: '#/events', class: 'brand' },
          h('img', { src: `${import.meta.env.BASE_URL}mark.svg`, alt: '', width: 32, height: 32, class: 'brand-mark' }),
          h('div', { class: 'brand-text' }, 'DTicket', h('span', {}, 'Ban tổ chức'))),
        h('a', { href: '#/events/new', class: 'button create' }, '+ Tạo sự kiện'),
        h('nav', {},
          h('a', { href: '#/events', class: here === '#/events' || here.startsWith('#/events/') && here !== '#/events/new' ? 'active' : '' }, 'Sự kiện của tôi'),
          h('a', { href: '#/venues', class: here.startsWith('#/venues') ? 'active' : '' }, 'Địa điểm & sơ đồ ghế'),
          h('a', { href: '#/risk', class: here.startsWith('#/risk') ? 'active' : '' }, 'Cờ chống bot'),
          h('a', { href: '#/sales', class: here.startsWith('#/sales') ? 'active' : '' }, 'Đối soát bán vé'),
          h('a', { href: '#/emails', class: here.startsWith('#/emails') ? 'active' : '' }, 'Email đã gửi'),
          h('a', { href: '#/trace', class: here.startsWith('#/trace') ? 'active' : '' }, 'Truy vết')),
        h('div', { class: 'who' },
          h('span', { class: 'small muted' }, 'Nhân viên'),
          h('code', { title: api.staff() ?? '' }, staffShort(api.staff())),
          h('button', { type: 'button', class: 'link', onclick: () => { api.setStaff(null); go('#/login'); } }, 'Đăng xuất'))),
      h('main', {}, box, ...content.filter((c): c is Node => c !== null))),
  );
}

trackTriggers(document);

/** Runs a write, shows its error, returns null on failure. */
async function attempt<T>(fn: () => Promise<T>, ok?: string): Promise<T | null> {
  // the button that started the write stays off until it answers: no double create / double stop (busy.ts)
  const btn = currentTrigger();
  try {
    const v = await withBusy(btn, fn);
    if (ok) flash('ok', ok);
    return v;
  } catch (e) {
    if (e instanceof ApiError && e.code === 'UNAUTHENTICATED') {
      api.setStaff(null);
      go('#/login');
    }
    flash('err', errorMessage(e));
    return null;
  }
}

// ---------- login ----------

function renderLogin(): void {
  const input = h('input', { name: 'staff', required: true, placeholder: DEV_STAFF, autocomplete: 'off', spellcheck: 'false' });
  const form = h('form', { class: 'card login' },
    h('h1', {}, 'Đăng nhập nhân viên'),
    h('p', { class: 'muted' }, 'Môi trường phát triển: nhập mã nhân viên (UUID). Đăng nhập thật (2FA) sẽ có ở spec 04.'),
    field('Mã nhân viên', input),
    h('div', { class: 'row' },
      h('button', { type: 'submit' }, 'Đăng nhập'),
      h('button', { type: 'button', class: 'secondary', onclick: () => { input.value = DEV_STAFF; } }, 'Dùng mã dev')),
  );
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const id = input.value.trim().toLowerCase();
    if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(id)) {
      flash('err', 'Mã nhân viên phải là một UUID.');
      return;
    }
    api.setStaff(id);
    go('#/events');
  });
  const box = h('div', { id: 'flash' });
  paintFlash(box);
  flashMsg = null;
  app.replaceChildren(h('main', { class: 'center' }, box, form));
}

// ---------- list ----------

const TABS: [string, string][] = [['', 'Tất cả'], ['ON_SALE', 'Đang bán'], ['PUBLISHED', 'Sắp mở bán'], ['DRAFT', 'Nháp'],
  ['SOLD_OUT', 'Hết vé'], ['ENDED', 'Đã qua'], ['CANCELLED', 'Đã huỷ']];

function dateBlock(iso: string | null): HTMLElement {
  const v = toVnInput(iso);
  if (!v) return h('div', { class: 'date-block empty-date' }, h('b', {}, '—'), h('span', {}, 'chưa có suất'));
  const [date] = v.split('T');
  const [y, m, d] = date!.split('-');
  return h('div', { class: 'date-block' }, h('b', {}, d!), h('span', {}, `Th ${Number(m)}/${y}`));
}

/** The cover thumbnail of a list row (the CDN's w480), or the date block when there is none. */
function thumb(url: string | null, firstShowAt: string | null): HTMLElement {
  if (!url) return dateBlock(firstShowAt);
  return h('img', { class: 'thumb', src: url, alt: '', loading: 'lazy', width: 96, height: 54, 'data-thumb': '' });
}

/** Sold / capacity bar; width set through CSSOM (the backoffice CSP has no 'unsafe-inline' styles). */
function meter(pct: number): HTMLElement {
  const bar = h('i', {});
  bar.style.width = `${pct}%`;
  return h('div', { class: 'meter', role: 'img', 'aria-label': `${pct}%` }, bar);
}

async function renderEvents(): Promise<void> {
  const params = new URLSearchParams(location.hash.split('?')[1] ?? '');
  const status = params.get('status') ?? '';
  const q = status ? `?status=${encodeURIComponent(status)}` : '';
  const data = await attempt(() => api.call<{ items: ListItem[] }>('GET', `/v1/admin/events${q}`));
  const items = data?.items ?? [];
  const list = h('div', { class: 'event-list' });
  const paint = (needle: string) => {
    const n = needle.trim().toLowerCase();
    const shown = items.filter((e) => !n || e.title.toLowerCase().includes(n) || e.slug.includes(n));
    list.replaceChildren(...(shown.length ? shown.map((e) => h('article', { class: 'event-row', 'data-event': e.slug },
      thumb(e.coverUrl, e.firstShowAt),
      h('div', { class: 'event-main' },
        h('a', { href: `#/events/${e.id}`, class: 'event-title' }, e.title),
        h('div', { class: 'muted small' }, `Suất đầu: ${formatVnTime(e.firstShowAt)} · Mở bán: ${formatVnTime(e.saleOpensAt)} · ${e.showCount} suất`)),
      h('div', { class: 'event-stats' },
        badge(e.status),
        h('div', { class: 'small muted' }, `Đã bán ${e.sold} / ${e.capacity}`),
        meter(e.capacity ? Math.min(100, Math.round((e.sold / e.capacity) * 100)) : 0)),
      h('a', { class: 'button secondary', href: `#/events/${e.id}` }, 'Quản lý'),
    )) : [h('p', { class: 'empty' }, n ? 'Không có sự kiện khớp tìm kiếm.' : 'Chưa có sự kiện nào ở mục này.')]));
  };
  const search = h('input', { type: 'search', placeholder: 'Tìm sự kiện', 'aria-label': 'Tìm sự kiện',
    oninput: (e: Event) => paint((e.target as HTMLInputElement).value) });
  paint('');
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Sự kiện của tôi'), search),
    h('nav', { class: 'tabs', 'aria-label': 'Lọc theo trạng thái' },
      ...TABS.map(([v, label]) => h('a', { href: v ? `#/events?status=${v}` : '#/events', class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, label))),
    list,
  );
}

// ---------- create ----------

async function loadOptions(): Promise<{ categories: Option[]; venues: Option[] }> {
  return (await attempt(() => api.call<{ categories: Option[]; venues: Option[] }>('GET', '/v1/admin/catalog/options')))
    ?? { categories: [], venues: [] };
}

function optionSelect(name: string, options: Option[], selected?: string): HTMLSelectElement {
  return h('select', { name, required: true },
    ...options.map((o) => h('option', { value: o.id, selected: o.id === selected }, o.name)));
}

async function renderNewEvent(): Promise<void> {
  const opts = await loadOptions();
  const title = h('input', { name: 'title', required: true, minlength: 3, maxlength: 200 });
  const slug = h('input', { name: 'slug', required: true, pattern: '[a-z0-9]+(-[a-z0-9]+)*', maxlength: 120 });
  slug.addEventListener('input', () => slug.setCustomValidity(validSlug(slug.value) ? '' : 'Chỉ chữ thường không dấu, số và dấu gạch giữa các từ.'));
  let slugTouched = false;
  slug.addEventListener('input', () => { slugTouched = true; });
  title.addEventListener('input', () => { if (!slugTouched) slug.value = slugify(title.value); });
  const form = h('form', { class: 'card' },
    h('h1', {}, 'Tạo sự kiện'),
    field('Tên sự kiện', title),
    field('Đường dẫn', slug, 'Chữ thường, số và dấu gạch: /events/<đường dẫn>'),
    field('Danh mục', optionSelect('categoryId', opts.categories)),
    field('Đơn vị tổ chức', h('input', { name: 'organizerName', required: true, maxlength: 200 })),
    field('Tóm tắt', h('textarea', { name: 'summary', rows: 2, maxlength: 500 })),
    field('Giờ mở bán (giờ Việt Nam)', h('input', { name: 'saleOpensAt', type: 'datetime-local' })),
    h('div', { class: 'row' }, h('button', { type: 'submit' }, 'Tạo bản nháp'), h('a', { href: '#/events', class: 'button secondary' }, 'Huỷ')),
  );
  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const body: Record<string, unknown> = {
      title: val(form, 'title'), slug: val(form, 'slug'), categoryId: val(form, 'categoryId'),
      organizerName: val(form, 'organizerName'), summary: val(form, 'summary'),
    };
    const opens = fromVnInput(val(form, 'saleOpensAt'));
    if (opens) body.saleOpensAt = opens;
    const ev2 = await attempt(() => api.call<EventView>('POST', '/v1/admin/events', body), 'Đã tạo bản nháp.');
    if (ev2) go(`#/events/${ev2.id}`);
  });
  shell(form);
}

// ---------- the event page: one workspace per event, a tab per kind of setting ----------

const EVENT_TABS: [EventTab, string][] = [
  ['overview', 'Tổng quan'], ['info', 'Thông tin'], ['schedule', 'Thời gian & suất diễn'], ['tickets', 'Loại vé & giá'],
  ['seats', 'Sơ đồ ghế'], ['waiting', 'Phòng chờ'], ['limits', 'Giới hạn mua'], ['risk', 'Chống bot'], ['checkin', 'Soát vé'],
];

/** Stops what the current page keeps running (the waiting room's live poll); route() calls it first. */
let pageStop: (() => void) | null = null;

function tabOf(hash: string): EventTab {
  const t = new URLSearchParams(hash.split('?')[1] ?? '').get('tab') ?? '';
  return (EVENT_TABS.find(([k]) => k === t)?.[0]) ?? 'overview';
}

async function renderEvent(id: string): Promise<void> {
  const tab = tabOf(location.hash);
  const [ev, opts, wr] = await Promise.all([
    attempt(() => api.call<EventView>('GET', `/v1/admin/events/${id}`)), loadOptions(),
    tab === 'overview' || tab === 'waiting' || tab === 'tickets' ? loadGate(api, id) : Promise.resolve(null),
  ]);
  if (!ev) {
    shell(h('p', {}, h('a', { href: '#/events' }, '← Danh sách sự kiện')));
    return;
  }
  const final = ev.status === 'CANCELLED' || ev.status === 'ENDED';
  const reload = () => void renderEvent(id);

  // status actions
  const actions = h('div', { class: 'row' });
  const act = (label: string, path: string, ok: string, cls = '') =>
    h('button', { type: 'button', class: cls, onclick: async () => {
      if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/${path}`), ok)) reload();
    } }, label);
  if (ev.status === 'DRAFT') actions.append(act('Xuất bản', 'publish', 'Đã xuất bản.'));
  if (ev.status === 'PUBLISHED') actions.append(act('Mở bán ngay', 'start-sale', 'Đã mở bán.'));
  const sale = saleAction(ev);
  if (sale) {
    const run = async () => {
      if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/${sale.path}`), sale.ok)) reload();
    };
    actions.append(h('button', { type: 'button', class: sale.confirm ? 'secondary' : '', 'data-sale-action': sale.path,
      onclick: () => sale.confirm ? askInPage(document.querySelector<HTMLElement>('nav.tabs') ?? actions, sale.confirm, 'Ngừng bán', () => void run(), 'stop-sale') : void run() },
    sale.label));
  }
  if (ev.status !== 'DRAFT') actions.append(h('a', { class: 'button secondary', href: publicEventUrl(ev.slug, location, import.meta.env.VITE_PUBLIC_WEB_URL), target: '_blank', rel: 'noopener' }, 'Xem trang công khai'));
  if (!final) {
    const reason = h('input', { name: 'cancelReason', placeholder: 'Lý do huỷ', maxlength: 500 });
    const cancelBox = h('div', { class: 'row danger-zone', hidden: true }, reason,
      h('button', { type: 'button', class: 'danger', onclick: async () => {
        if (!reason.value.trim()) { flash('err', 'Nhập lý do huỷ.'); return; }
        if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/cancel`, { reason: reason.value.trim() }), 'Đã huỷ sự kiện.')) reload();
      } }, 'Xác nhận huỷ'));
    actions.append(h('button', { type: 'button', class: 'danger secondary', onclick: () => { cancelBox.hidden = !cancelBox.hidden; } }, 'Huỷ sự kiện…'), cancelBox);
  }

  let body: HTMLElement;
  switch (tab) {
    case 'info': body = h('div', {}, coverCard(ev, reload), infoForm(ev, opts, final, reload)); break;
    case 'schedule': body = scheduleTab(ev, opts, final, reload); break;
    case 'tickets': body = ticketsTab(ev, final, reload, wr); break;
    case 'seats': body = seatsTab(ev, opts, final, reload); break;
    case 'waiting': {
      const t = waitingRoomTab(api, ev, wr ?? { gate: null, error: null }, {
        ok: (m) => flash('ok', m), err: (m) => flash('err', m), reload,
      });
      pageStop = t.stop;
      body = t.el;
      break;
    }
    case 'checkin': {
      const t = checkinTab(api, ev, { ok: (m) => flash('ok', m), err: (m) => flash('err', m) });
      pageStop = t.stop;
      body = t.el;
      break;
    }
    case 'limits': body = limitsTab(ev, final, reload); break;
    case 'risk': body = await riskTab(ev); break;
    default: body = await overviewTab(ev, wr);
  }

  shell(
    h('p', {}, h('a', { href: '#/events' }, '← Sự kiện của tôi')),
    h('div', { class: 'page-head' }, h('h1', {}, ev.title, ' ', badge(ev.status)), actions),
    ev.cancelReason ? h('p', { class: 'flash flash-err' }, `Lý do huỷ: ${ev.cancelReason}`) : null,
    h('nav', { class: 'tabs steps', 'aria-label': 'Quản lý sự kiện' },
      ...EVENT_TABS.map(([v, label]) => h('a', { href: `#/events/${id}?tab=${v}`, class: v === tab ? 'active' : '',
        'aria-current': v === tab ? 'page' : null }, label))),
    body,
  );
}

// ---------- tab: Tổng quan ----------

async function overviewTab(ev: EventView, wr: WrViewData | null): Promise<HTMLElement> {
  const live = ev.shows.filter((s) => s.status !== 'CANCELLED');
  const sold = live.reduce((n, s) => n + s.ticketTypes.reduce((m, t) => m + t.sold, 0), 0);
  const cap = live.reduce((n, s) => n + s.ticketTypes.reduce((m, t) => m + (t.capacity ?? sectionSeats(s, t.code)), 0), 0);
  const facts = h('section', { class: 'card', 'aria-label': 'Số liệu chính' },
    h('div', { class: 'tiles' },
      h('div', { class: 'tile', 'data-fact': 'sold' }, h('span', { class: 'tile-label' }, 'Đã bán'), h('strong', {}, `${sold} / ${cap}`),
        h('small', { class: 'muted' }, 'Vé đã thanh toán / tổng số vé (mọi suất).')),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, 'Mở bán'), h('strong', {}, formatVnTime(ev.saleOpensAt)),
        h('small', { class: 'muted' }, 'Giờ Việt Nam.')),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, 'Giới hạn mỗi tài khoản'), h('strong', {}, `${ev.maxTicketsPerCustomerPerShow} vé / suất`),
        h('small', { class: 'muted' }, h('a', { href: `#/events/${ev.id}?tab=limits` }, 'Đổi ở tab Giới hạn mua'))),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, 'Giữ vé khi thanh toán'), h('strong', {}, `${Math.round(ev.holdTtlSeconds / 60)} phút`),
        h('small', { class: 'muted' }, 'Quá thời gian chưa trả tiền thì vé được nhả.'))));
  const shows = h('section', { class: 'card', 'aria-label': 'Suất diễn và vé' },
    h('h3', {}, 'Suất diễn và vé'),
    ...(ev.shows.length ? ev.shows.map((s) => h('div', { class: 'ov-show', 'data-show': s.id },
      h('div', {}, h('strong', {}, s.name ?? 'Suất diễn'), ' ', badge(s.status),
        h('div', { class: 'muted small' }, `${formatVnTime(s.startsAt)} → ${formatVnTime(s.endsAt)} · ${s.venueName}`
          + mapLine(s))),
      s.ticketTypes.length
        ? h('table', { class: 'grid' },
          h('thead', {}, h('tr', {}, ...['Loại vé', 'Giá', 'Đã bán', 'Đang giữ', 'Còn', 'Trạng thái'].map((x) => h('th', {}, x)))),
          h('tbody', {}, ...s.ticketTypes.map((t) => h('tr', { 'data-ticket-type': t.code },
            h('td', {}, `${t.name} `, h('code', { class: 'tt-code small' }, t.code)),
            h('td', {}, formatVnd(t.price)),
            h('td', { class: 'num' }, t.sold),
            h('td', { class: 'num' }, t.held),
            h('td', { class: 'num' }, t.available ?? '—'),
            h('td', {}, statusLabel(t.status))))))
        : h('p', { class: 'muted small' }, 'Chưa có loại vé. ', h('a', { href: `#/events/${ev.id}?tab=tickets` }, 'Thêm loại vé'))))
      : [h('p', { class: 'muted' }, 'Chưa có suất diễn. ', h('a', { href: `#/events/${ev.id}?tab=schedule` }, 'Thêm suất diễn'))]));
  // the waiting room, in one card (the tab has the controls)
  let wrCard: HTMLElement;
  if (!wr || wr.error || !wr.gate) {
    wrCard = h('section', { class: 'card', 'aria-label': 'Phòng chờ' }, h('h3', {}, 'Phòng chờ'),
      h('p', { class: 'muted small' }, wr?.error ? `Không đọc được phòng chờ: ${wr.error}` : ''));
  } else {
    const mine = wr.gate.on ? wr.gate.session : null;
    wrCard = h('section', { class: 'card', 'aria-label': 'Phòng chờ', 'data-wr-overview': mine ? 'ON' : 'OFF' },
      h('div', { class: 'show-head' }, h('h3', {}, gateLabel(!!mine)), h('a', { class: 'button secondary', href: `#/events/${ev.id}?tab=waiting` }, 'Quản lý phòng chờ')),
      mine
        ? h('p', { class: 'small' }, `Khách mua vé phải xếp hàng: ${mine.rate} người/giây, `
          + `tối đa ${effectiveMaxActive(mine)} người mua cùng lúc, mỗi người ${Math.round(mine.admissionTtlS / 60)} phút.`)
        : h('p', { class: 'muted small' }, 'Khách vào thẳng trang mua vé (không xếp hàng).'),
      mine ? liveBox(wr.gate.live, mine) : null);
  }
  return h('div', {},
    ev.status === 'DRAFT' || ev.status === 'PUBLISHED' ? readinessCard(ev) : null,
    stoppedLine(ev) ? h('p', { class: 'flash flash-warn', 'data-fact': 'sale-stopped' }, `${stoppedLine(ev)}. `,
      'Khách thấy "Hết vé" và không đặt được vé mới; đơn đang chờ thanh toán vẫn thanh toán được. Bấm "Mở bán lại" để bán tiếp.') : null,
    facts, shows, wrCard,
    h('p', { class: 'small' }, h('a', { href: salesHash({ eventId: ev.id }), 'data-link': 'sales' }, 'Đối soát bán vé'), ' · ',
      h('a', { href: `#/emails?eventId=${ev.id}`, 'data-link': 'emails' }, 'Email đã gửi')));
}

/** " · sơ đồ 272 ghế" / " · 12 khu đứng" / both, for a show line. */
function mapLine(s: Show): string {
  const seats = s.sections.reduce((n, x) => n + x.seats, 0);
  const zones = s.sections.filter((x) => x.zone).length;
  const parts = [seats ? `sơ đồ ${seats} ghế` : '', zones ? `${zones} khu đứng` : ''].filter(Boolean);
  return parts.length ? ` · ${parts.join(', ')}` : '';
}

/** Seats of a SEATED ticket type in a show (its sections' assigned seats; the api reports capacity null). */
function sectionSeats(s: Show, code: string): number {
  return s.sections.filter((x) => x.ticketTypes.includes(code)).reduce((n, x) => n + x.assigned, 0);
}

// ---------- tab: Thông tin ----------

function infoForm(ev: EventView, opts: { categories: Option[] }, final: boolean, reload: () => void): HTMLFormElement {
  // The link (slug) changes until the event ends or is cancelled; once published the old link keeps working
  // (the api answers 301 to the new one, 01 §1.5).
  const slugInput = h('input', { name: 'slug', value: ev.slug, required: true, maxlength: 120, disabled: final,
    pattern: '[a-z0-9]+(-[a-z0-9]+)*', 'aria-describedby': 'slug-warn' });
  slugInput.addEventListener('input', () => slugInput.setCustomValidity(validSlug(slugInput.value) ? '' : 'Chỉ chữ thường không dấu, số và dấu gạch giữa các từ.'));
  const slugHint = final ? 'Không đổi được khi sự kiện đã kết thúc hoặc đã huỷ.'
    : ev.status === 'DRAFT' ? '/events/<đường dẫn>' : 'Đổi link sẽ chuyển hướng link cũ sang link mới.';
  const info = h('form', { class: 'card', 'aria-label': 'Thông tin sự kiện' },
    field('Tên sự kiện', h('input', { name: 'title', value: ev.title, required: true, minlength: 3, maxlength: 200, disabled: ev.status === 'CANCELLED' })),
    field('Đường dẫn', slugInput),
    h('small', { id: 'slug-warn', class: ev.status !== 'DRAFT' && !final ? 'warn' : 'muted', 'data-slug-hint': '' }, slugHint),
    h('div', { class: 'cols' },
      field('Danh mục', optionSelect('categoryId', opts.categories, ev.categoryId)),
      field('Đơn vị tổ chức', h('input', { name: 'organizerName', value: ev.organizerName, maxlength: 200 }))),
    field('Tóm tắt', h('textarea', { name: 'summary', rows: 2, maxlength: 500 }, ev.summary)),
    field('Mô tả (HTML được lọc khi hiển thị)', h('textarea', { name: 'descriptionHtml', rows: 8 }, ev.descriptionHtml)),
    h('label', { class: 'check' }, h('input', { name: 'isListed', type: 'checkbox', checked: ev.isListed, disabled: final }), ' Hiện trong danh sách công khai'),
    final ? null : h('button', { type: 'submit' }, 'Lưu thông tin'),
  );
  info.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = { title: val(info, 'title'), summary: val(info, 'summary'), descriptionHtml: val(info, 'descriptionHtml'),
      isListed: info.querySelector<HTMLInputElement>('[name="isListed"]')!.checked };
    if (ev.status !== 'ENDED') Object.assign(body, { categoryId: val(info, 'categoryId'), organizerName: val(info, 'organizerName') });
    const newSlug = val(info, 'slug');
    if (!final && newSlug !== ev.slug) {
      if (!validSlug(newSlug)) { flash('err', 'Đường dẫn chỉ gồm chữ thường không dấu, số và dấu gạch giữa các từ.'); return; }
      if (ev.status !== 'DRAFT' && !confirm(`Đổi link thành /events/${newSlug}? Link cũ /events/${ev.slug} sẽ tự chuyển sang link mới.`)) return;
      body.slug = newSlug;
    }
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, body), 'Đã lưu.')) reload();
  });
  return info;
}

// ---------- tab: Thời gian & suất diễn ----------

function scheduleTab(ev: EventView, opts: { venues: Option[] }, final: boolean, reload: () => void): HTMLElement {
  const sale = h('form', { class: 'card', 'aria-label': 'Giờ mở bán' },
    h('h3', {}, 'Giờ mở bán'),
    field('Giờ mở bán (giờ VN)', h('input', { name: 'saleOpensAt', type: 'datetime-local', value: toVnInput(ev.saleOpensAt), disabled: final }),
      'Từ giờ này khách mua được (sau khi sự kiện đã xuất bản). "Mở bán ngay" ở đầu trang mở sớm hơn.'),
    final ? null : h('button', { type: 'submit' }, 'Lưu giờ mở bán'));
  sale.addEventListener('submit', async (e) => {
    e.preventDefault();
    const at = fromVnInput(val(sale, 'saleOpensAt'));
    if (!at) { flash('err', 'Nhập giờ mở bán.'); return; }
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, { saleOpensAt: at }), 'Đã lưu giờ mở bán.')) reload();
  });
  return h('section', { 'aria-label': 'Suất diễn' },
    sale,
    ...(ev.shows.length ? ev.shows.map((s) => h('article', { class: 'card show', 'data-show': s.id }, showHead(s, reload, final)))
      : [h('p', { class: 'empty' }, 'Chưa có suất diễn.')]),
    final ? null : addShowForm(ev.id, opts.venues, reload));
}

function showHead(s: Show, reload: () => void, final: boolean): HTMLElement {
  const editable = !final && s.status === 'SCHEDULED';
  return h('div', { class: 'show-head' },
    h('div', {},
      h('strong', {}, s.name ?? 'Suất diễn'), ' ', badge(s.status),
      h('div', { class: 'muted' }, `${formatVnTime(s.startsAt)} → ${formatVnTime(s.endsAt)} · ${s.venueName}`),
      s.rescheduledFrom ? h('div', { class: 'muted small' }, `Đã đổi lịch (trước: ${formatVnTime(s.rescheduledFrom)})`) : null),
    editable ? h('button', { type: 'button', class: 'danger secondary', onclick: async () => {
      if (!confirm('Huỷ suất diễn này? Khách đã mua sẽ được hoàn tiền theo quy trình huỷ suất.')) return;
      if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/cancel`), 'Đã huỷ suất.')) reload();
    } }, 'Huỷ suất') : null,
  );
}

function noShows(ev: EventView): HTMLElement {
  return h('p', { class: 'empty' }, 'Chưa có suất diễn. ', h('a', { href: `#/events/${ev.id}?tab=schedule` }, 'Thêm suất diễn trước'));
}

// ---------- tab: Loại vé & giá ----------

function ticketsTab(ev: EventView, final: boolean, reload: () => void, wr: WrViewData | null = null): HTMLElement {
  if (!ev.shows.length) return noShows(ev);
  // informational: a ticket type on sale before the event queue opens sells only once it opens (GO-API-58)
  const mine = wr?.gate?.on ? wr.gate.session : null;
  const early = earlySaleNotice(ev.shows.flatMap((s) => s.ticketTypes), mine);
  return h('section', { 'aria-label': 'Loại vé' }, early, ...ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const rows = s.ticketTypes.map((t) => ticketRow(ev, t, reload, editable));
    return h('article', { class: 'card show', 'data-show': s.id },
      showHead(s, reload, final),
      h('table', { class: 'grid' },
        h('thead', {}, h('tr', {}, ...['Mã', 'Tên', 'Giá (đ)', 'Số lượng', 'Đang giữ', 'Đã bán', 'Còn', 'Trạng thái', ''].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...rows)),
      rows.length ? null : h('p', { class: 'muted small' }, 'Suất chưa có loại vé nào.'),
      editable ? addTicketForm(s, reload) : null,
      s.sections.length && s.ticketTypes.some((t) => t.mode === 'SEATED')
        ? h('p', { class: 'small' }, 'Gán loại vé "Chọn ghế" cho các khu ở ', h('a', { href: `#/events/${ev.id}?tab=seats` }, 'tab Sơ đồ ghế'), '.')
        : null);
  }));
}

// ---------- tab: Sơ đồ ghế ----------

function seatsTab(ev: EventView, opts: { venues: Option[] }, final: boolean, reload: () => void): HTMLElement {
  if (!ev.shows.length) return noShows(ev);
  return h('section', { 'aria-label': 'Sơ đồ ghế' }, ...ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const venue = opts.venues.find((v) => v.id === s.venueId);
    let panel: HTMLElement;
    if (!s.sections.length && !hasSeatMap(venue)) {
      panel = h('p', { class: 'muted small', 'data-no-seatmap': '' }, `${s.venueName} chưa có sơ đồ ghế: suất này chỉ bán vé đứng. `,
        h('a', { href: `#/venues/${s.venueId}` }, 'Tải sơ đồ ghế cho địa điểm'));
    } else if (editable) {
      panel = seatsPanel(s, ev.status === 'DRAFT', reload);
    } else {
      panel = h('p', { class: 'muted small' }, 'Suất không còn sửa được (đã huỷ, đã diễn ra hoặc sự kiện đã kết thúc).');
    }
    return h('article', { class: 'card show', 'data-show': s.id }, showHead(s, reload, final), panel);
  }));
}

// ---------- tab: Giới hạn mua ----------

function limitsTab(ev: EventView, final: boolean, reload: () => void): HTMLElement {
  const account = h('form', { class: 'card', 'aria-label': 'Giới hạn theo tài khoản' },
    h('h3', {}, 'Mỗi tài khoản'),
    h('div', { class: 'cols' },
      field('Tối đa vé / khách / suất', h('input', { name: 'maxPerShow', type: 'number', min: 1, max: 100, value: ev.maxTicketsPerCustomerPerShow, disabled: final }),
        'Tổng số vé một tài khoản mua được cho mỗi suất, cộng mọi đơn.'),
      field('Giữ chỗ khi thanh toán (giây)', h('input', { name: 'holdTtlSeconds', type: 'number', min: 120, max: 1800, value: ev.holdTtlSeconds, disabled: final }),
        'Sau khi đặt vé, khách có chừng này thời gian để trả tiền (120–1800 giây).')),
    final ? null : h('button', { type: 'submit' }, 'Lưu giới hạn'));
  account.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body = { maxTicketsPerCustomerPerShow: Number(val(account, 'maxPerShow')), holdTtlSeconds: Number(val(account, 'holdTtlSeconds')) };
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, body), 'Đã lưu giới hạn.')) reload();
  });
  const perShow = ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const own = h('input', { name: 'maxTicketsPerCustomer', type: 'number', min: 1, max: 100, value: s.maxTicketsPerCustomer ?? '',
      placeholder: `theo sự kiện: ${ev.maxTicketsPerCustomerPerShow}`, disabled: !editable, 'aria-label': `Tối đa vé mỗi khách cho suất ${s.name ?? formatVnTime(s.startsAt)}` });
    const saveShow = h('button', { type: 'button', class: 'secondary', disabled: !editable, onclick: async () => {
      const v = own.value.trim() ? Number(own.value) : null;
      if (await attempt(() => api.call('PATCH', `/v1/admin/shows/${s.id}`, { maxTicketsPerCustomer: v }), 'Đã lưu giới hạn của suất.')) reload();
    } }, 'Lưu');
    const rows = s.ticketTypes.map((t) => {
      const ttEditable = editable && t.status !== 'DELETED';
      const maxPer = h('input', { name: 'maxPerOrder', type: 'number', min: t.minPerOrder, max: 50, value: t.maxPerOrder, disabled: !ttEditable,
        'aria-label': `Tối đa vé mỗi đơn ${t.code}` });
      return h('tr', { 'data-ticket-type': t.code },
        h('td', {}, `${t.name} `, h('code', { class: 'tt-code small' }, t.code)),
        h('td', {}, String(t.minPerOrder)),
        h('td', {}, maxPer),
        h('td', {}, ttEditable ? h('button', { type: 'button', class: 'secondary', onclick: async () => {
          if (await attempt(() => api.call('PATCH', `/v1/admin/ticket-types/${t.id}`, { maxPerOrder: Number(maxPer.value) }), `Đã lưu giới hạn của ${t.code}.`)) reload();
        } }, 'Lưu') : null));
    });
    return h('article', { class: 'card show', 'data-show': s.id },
      showHead(s, reload, true),
      h('div', { class: 'row' }, h('span', { class: 'small' }, 'Tối đa vé mỗi khách cho suất này'), own, saveShow,
        h('small', { class: 'muted' }, 'Để trống = dùng giới hạn của sự kiện.')),
      rows.length
        ? h('table', { class: 'grid' },
          h('thead', {}, h('tr', {}, ...['Loại vé', 'Tối thiểu mỗi đơn', 'Tối đa mỗi đơn', ''].map((x) => h('th', {}, x)))),
          h('tbody', {}, ...rows))
        : h('p', { class: 'muted small' }, 'Chưa có loại vé.'));
  });
  return h('section', { 'aria-label': 'Giới hạn mua' },
    h('p', { class: 'muted small' },
      'Ba lớp giới hạn: mỗi tài khoản mỗi suất (cộng mọi đơn), mỗi đơn theo từng loại vé, và trang mua vé luôn chặn mỗi đơn tối đa 10 vé (cả vé đứng lẫn ghế). ',
      'Số người được vào mua cùng lúc và thời gian mỗi người được ở trong trang mua vé đặt ở ',
      h('a', { href: `#/events/${ev.id}?tab=waiting` }, 'tab Phòng chờ'), '.'),
    account, ...perShow);
}

// ---------- tab: Chống bot ----------

async function riskTab(ev: EventView): Promise<HTMLElement> {
  if (!ev.shows.length) return noShows(ev);
  const params = new URLSearchParams(location.hash.split('?')[1] ?? '');
  const showId = ev.shows.some((s) => s.id === params.get('show')) ? params.get('show')! : ev.shows[0]!.id;
  const status = RISK_TABS.some(([v]) => v === params.get('status')) ? params.get('status')! : 'OPEN';
  const link = (show: string, st: string) => `#/events/${ev.id}?tab=risk&show=${show}&status=${st}`;
  const list = await attempt(() => riskFlagsView(api, { showId, status }, {
    onChange: () => { flash('ok', 'Đã cập nhật cờ.'); void renderEvent(ev.id); },
    confirm: (m) => window.confirm(m),
    onError: (m) => flash('err', m),
  }));
  const pick = h('select', { 'aria-label': 'Chọn suất', onchange: (e: Event) => go(link((e.target as HTMLSelectElement).value, status)) },
    ...ev.shows.map((s) => h('option', { value: s.id, selected: s.id === showId }, `${s.name ?? 'Suất'} · ${formatVnTime(s.startsAt)}`)));
  return h('section', { 'aria-label': 'Chống bot' },
    h('p', { class: 'muted small' }, 'Khách bị hệ thống nghi dùng script mua vé ở các suất của sự kiện này. Bỏ qua nếu không phải bot, hoặc chặn tài khoản.'),
    h('div', { class: 'row' }, ev.shows.length > 1 ? pick : null,
      h('nav', { class: 'tabs', 'aria-label': 'Lọc theo trạng thái' },
        ...RISK_TABS.map(([v, label]) => h('a', { href: link(showId, v), class: v === status ? 'active' : '', 'aria-current': v === status ? 'page' : null }, label)))),
    list);
}

/** Cover image: pick a file → upload to the store → processed → preview → saved on the event. */
/** "Chuẩn bị mở bán": what is done, what is left, each item linking to the step that fixes it. */
function readinessCard(ev: EventView): HTMLElement {
  const items = readiness(ev);
  const done = items.filter((i) => i.done).length;
  const all = done === items.length;
  const next = ev.status === 'DRAFT'
    ? (all ? 'Mọi thứ đã sẵn sàng: bấm "Xuất bản" để sự kiện hiện trên trang bán vé.' : 'Hoàn tất các mục còn thiếu rồi bấm "Xuất bản".')
    : 'Đã xuất bản: bấm "Mở bán ngay" khi muốn mở bán (hoặc chờ tới giờ mở bán).';
  return h('section', { class: `card ready${all ? ' ready-all' : ''}`, 'aria-label': 'Chuẩn bị mở bán' },
    h('div', { class: 'ready-head' },
      h('h3', {}, 'Chuẩn bị mở bán'),
      h('span', { class: 'ready-count' }, `${done}/${items.length} mục`)),
    h('div', { class: 'meter' }, (() => { const i = h('i', {}); i.style.width = `${Math.round((100 * done) / items.length)}%`; return i; })()),
    h('ul', { class: 'ready-list' }, ...items.map((i) => h('li', { 'data-ready': i.key, 'data-done': String(i.done) },
      h('span', { class: 'tick', 'aria-hidden': 'true' }, i.done ? '✓' : '○'),
      h('span', {}, h('strong', {}, i.label), i.done ? null : h('span', { class: 'muted small' }, ' — ', i.hint, ' ',
        h('a', { href: `#/events/${ev.id}?tab=${i.tab}` }, 'Làm ngay'))),
      h('span', { class: 'sr-only' }, i.done ? 'đã xong' : 'chưa xong')))),
    h('p', { class: 'small muted' }, next));
}

function coverCard(ev: EventView, reload: () => void): HTMLElement {
  const preview = ev.coverUrl
    ? h('img', { class: 'cover-preview', src: ev.coverUrl, srcset: ev.coverSrcset, sizes: '480px', alt: 'Ảnh bìa hiện tại', 'data-cover': '' })
    : h('div', { class: 'cover-preview cover-empty' }, 'Chưa có ảnh bìa');
  const state = h('p', { class: 'muted small', role: 'status', 'aria-live': 'polite' },
    'JPEG, PNG hoặc WebP, tối đa 10 MB, tối thiểu 320×180 (khuyên dùng 1600×900).');
  const input = h('input', { type: 'file', name: 'cover', accept: 'image/jpeg,image/png,image/webp', 'aria-label': 'Chọn ảnh bìa',
    class: 'file-hidden', disabled: ev.status === 'CANCELLED' });
  input.addEventListener('change', async () => {
    const file = input.files?.[0];
    if (!file) return;
    if (file.size > MAX_COVER_BYTES) { flash('err', errorMessage(new ApiError(413, 'MEDIA_TOO_LARGE'))); return; }
    input.disabled = true;
    try {
      const media = await uploadCover(file, { api, onStage: (s) => {
        state.textContent = s === 'uploading' ? 'Đang tải ảnh lên…' : 'Đang xử lý ảnh…';
      } });
      if (media.url) preview.replaceWith(h('img', { class: 'cover-preview', src: media.url, alt: 'Ảnh bìa mới' }));
      if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, { coverMediaId: media.id }), 'Đã cập nhật ảnh bìa.')) reload();
    } catch (e) {
      flash('err', errorMessage(e));
      state.textContent = '';
    } finally {
      input.disabled = false;
    }
  });
  return h('section', { class: 'card cover-card', 'aria-label': 'Ảnh bìa' },
    h('h3', {}, 'Ảnh bìa'),
    h('div', { class: 'cover-row' }, preview, h('div', {},
      h('p', { class: 'small' }, 'Ảnh hiện ở trang sự kiện và danh sách sự kiện.'),
      h('label', { class: `button secondary file-button${ev.status === 'CANCELLED' ? ' disabled' : ''}` }, input,
        ev.coverUrl ? 'Đổi ảnh bìa…' : 'Chọn ảnh từ máy…'),
      state)));
}

function addShowForm(eventId: string, venues: Option[], reload: () => void): HTMLFormElement {
  // the seat map comes with the venue: pick it here, see it, and the show's seats are made from it at once
  const first = venues[0];
  const venue = h('select', { name: 'venueId', required: true },
    ...venues.map((o) => h('option', { value: o.id, selected: o.id === first?.id }, venueLabel(o))));
  const preview = h('div', { class: 'venue-preview', 'aria-live': 'polite' });
  const makeSeats = h('input', { type: 'checkbox', name: 'materialize', checked: true });
  const makeSeatsRow = h('label', { class: 'check' }, makeSeats, ' Tạo ghế cho suất từ sơ đồ này ngay');
  let seq = 0;
  const showPreview = async () => {
    const v = venues.find((o) => o.id === venue.value);
    const mine = ++seq;
    makeSeatsRow.hidden = !hasSeatMap(v);
    if (!v) { preview.replaceChildren(); return; }
    if (!hasSeatMap(v)) {
      preview.replaceChildren(h('p', { class: 'muted small' }, `${v.name} chưa có sơ đồ ghế: suất này chỉ bán vé đứng (GA). `,
        h('a', { href: `#/venues/${v.id}` }, 'Tải sơ đồ ghế cho địa điểm')));
      return;
    }
    preview.replaceChildren(h('p', { class: 'muted small' }, 'Đang tải sơ đồ…'));
    const map = await fetchSeatMap(api, v.id).catch(() => null);
    if (mine !== seq) return; // another venue was picked meanwhile
    preview.replaceChildren(
      h('p', { class: 'small' }, h('strong', {}, `Sơ đồ ghế: ${v.name}`), ` — ${seatMapSummary(v)}`,
        map ? ` (${map.sections.map((x) => `${x.code} ${x.name}`).join(', ')})` : ''),
      map ? seatMapPreview(map) : h('p', { class: 'muted small' }, 'Không đọc được sơ đồ.'));
  };
  venue.addEventListener('change', () => void showPreview());
  void showPreview();
  const form = h('form', { class: 'card', 'aria-label': 'Thêm suất diễn' },
    h('h3', {}, 'Thêm suất diễn'),
    h('div', { class: 'cols' },
      field('Địa điểm & sơ đồ ghế', venue, 'Sơ đồ ghế đi theo địa điểm.'),
      field('Tên suất', h('input', { name: 'name', maxlength: 200, placeholder: 'Suất tối' })),
      field('Bắt đầu (giờ VN)', h('input', { name: 'startsAt', type: 'datetime-local', required: true })),
      field('Kết thúc (giờ VN)', h('input', { name: 'endsAt', type: 'datetime-local', required: true }))),
    preview,
    makeSeatsRow,
    h('p', { class: 'small' }, h('a', { href: '#/venues' }, 'Thêm địa điểm mới hoặc tải sơ đồ ghế (JSON)')),
    h('button', { type: 'submit' }, 'Thêm suất'),
  );
  const showId = new CreateId(); // a retried submit sends the same id: the server answers the show it made
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = {
      venueId: venue.value, startsAt: fromVnInput(val(form, 'startsAt')), endsAt: fromVnInput(val(form, 'endsAt')),
    };
    if (val(form, 'name')) body.name = val(form, 'name');
    const show = await attempt(() => showId.run((id) => api.call<{ id: string }>('POST', `/v1/admin/events/${eventId}/shows`, { ...body, id })));
    if (!show) return;
    const v = venues.find((o) => o.id === venue.value);
    if (hasSeatMap(v) && makeSeats.checked) {
      const r = await attempt(() => api.call<{ seats: number; zones?: number }>('POST', `/v1/admin/shows/${show.id}/seats/materialize`));
      flash(r ? 'ok' : 'err', r
        ? (r.seats
          ? `Đã thêm suất và tạo ${r.seats} ghế từ sơ đồ${r.zones ? ` (và ${r.zones} khu đứng)` : ''}. Thêm loại vé "Chọn ghế" rồi gán cho các khu.`
          : `Đã thêm suất và tạo ${r.zones ?? 0} khu đứng từ sơ đồ. Thêm loại vé "Theo khu" cho từng khu.`)
        : 'Đã thêm suất, nhưng chưa tạo được ghế: bấm "Tạo ghế cho suất" để thử lại.');
    } else {
      flash('ok', 'Đã thêm suất diễn.');
    }
    reload();
  });
  return form;
}

/** "272 ghế (đang chặn tới khi gán loại vé)" / "12 khu đứng" / both, after materialize. */
function materializedText(r: { seats: number; zones?: number }): string {
  const parts = [r.seats ? `${r.seats} ghế (đang chặn cho tới khi gán loại vé)` : '', r.zones ? `${r.zones} khu đứng` : ''].filter(Boolean);
  return parts.join(' và ') || '0 ghế';
}

/** A section's colour chip (set through CSSOM: the backoffice CSP has no inline style attributes). */
function swatch(color: string | null): HTMLSpanElement {
  const el = h('span', { class: 'swatch', 'aria-hidden': 'true' });
  el.style.background = color && /^#[0-9a-fA-F]{6}$/.test(color) ? color : '#999999';
  return el;
}

/** Seats of a show: copy the venue's seat map into the show, then price seats by section (spec 01 §2.3–§2.4). */
function seatsPanel(s: Show, draft: boolean, reload: () => void): HTMLElement {
  const seated = s.ticketTypes.filter((t) => t.mode === 'SEATED');
  const made = s.sections.length > 0;
  const materialize = h('button', { type: 'button', class: made ? 'secondary' : '', onclick: async () => {
    if (made && !confirm('Tạo lại ghế cho suất từ sơ đồ hiện tại của địa điểm? Ghế đã gán loại vé sẽ phải gán lại.')) return;
    const r = await attempt(() => api.call<{ seats: number; zones?: number }>('POST', `/v1/admin/shows/${s.id}/seats/materialize`));
    if (r) { flash('ok', `Đã tạo ${materializedText(r)} cho suất.`); reload(); }
  } }, made ? 'Tạo lại ghế từ sơ đồ' : 'Tạo ghế cho suất');
  const head = h('div', { class: 'row' },
    draft ? materialize : h('span', { class: 'muted small' }, 'Chỉ tạo lại ghế được khi sự kiện còn là bản nháp.'),
    h('a', { class: 'small', href: `#/venues/${s.venueId}` }, `Sơ đồ ghế của ${s.venueName}`));
  if (!made) {
    return h('div', { class: 'seats-panel' }, h('h4', {}, 'Ghế ngồi'), head,
      h('p', { class: 'muted small' }, 'Suất chưa có ghế. Nếu địa điểm có sơ đồ, bấm "Tạo ghế cho suất" để dùng sơ đồ đó.'));
  }
  const seatSecs = s.sections.filter((x) => !x.zone);
  const zoneTT = (code: string) => s.ticketTypes.find((t) => t.zoneCode === code);
  const zoneText = (code: string) => { const t = zoneTT(code); return t ? `${t.code} · ${formatVnd(t.price)}` : 'chưa có loại vé'; };
  const boxes = seatSecs.map((sec) => h('input', { type: 'checkbox', name: 'section', value: sec.code,
    'aria-label': `Chọn khu ${sec.code}`, checked: sec.assigned === 0 }));
  const box = (code: string) => boxes.find((b) => b.value === code);
  const map = drawable(s.sections, s.seatmapViewBox)
    ? sectionMap(s.sections, s.seatmapViewBox!, (c) => !!box(c)?.checked, (c) => { const b = box(c); if (b) { b.checked = !b.checked; map?.refresh(); } }, zoneText)
    : null;
  for (const b of boxes) b.addEventListener('change', () => map?.refresh());
  const left = seatSecs.reduce((n, x) => n + x.seats - x.assigned, 0);
  const ticketsLink = h('a', { href: `#/events/${s.eventId}?tab=tickets` }, 'Loại vé & giá');
  const table = h('table', { class: 'grid sections' },
    h('thead', {}, h('tr', {}, ...['', 'Khu', 'Số ghế', 'Đã gán', 'Loại vé'].map((x) => h('th', {}, x)))),
    h('tbody', {}, ...s.sections.map((sec) => sec.zone
      ? h('tr', { 'data-section': sec.code, 'data-zone': sec.code },
        h('td', {}),
        h('td', {}, swatch(sec.color), ` ${sec.code} · ${sec.name}`),
        h('td', {}, h('span', { class: 'zone-tag' }, 'Khu đứng')),
        h('td', { class: 'muted' }, '—'),
        h('td', {}, zoneTT(sec.code) ? zoneText(sec.code) : h('span', { class: 'muted' }, 'chưa có loại vé — thêm ở ', ticketsLink.cloneNode(true))))
      : h('tr', { 'data-section': sec.code },
        h('td', {}, box(sec.code)!),
        h('td', {}, swatch(sec.color), ` ${sec.code} · ${sec.name}`),
        h('td', {}, String(sec.seats)),
        h('td', {}, `${sec.assigned}/${sec.seats}`),
        h('td', {}, sec.ticketTypes.length ? sec.ticketTypes.join(', ') : h('span', { class: 'muted' }, 'chưa gán'))))));
  const tt = h('select', { name: 'ticketTypeId', 'aria-label': 'Loại vé chọn ghế' },
    ...seated.map((t) => h('option', { value: t.id }, `${t.code} · ${t.name}`)));
  const assign = h('form', { class: 'row assign-bar', 'aria-label': 'Gán loại vé theo khu' },
    h('span', {}, 'Gán các khu đang chọn cho loại vé'), tt, h('button', { type: 'submit', disabled: seated.length === 0 }, 'Gán'));
  assign.addEventListener('submit', async (e) => {
    e.preventDefault();
    const sectionCodes = boxes.filter((b) => b.checked).map((b) => b.value);
    if (!sectionCodes.length) { flash('err', 'Chọn ít nhất một khu.'); return; }
    const r = await attempt(() => api.call<{ updated: number; skipped: number }>('POST', `/v1/admin/shows/${s.id}/seats/assign`,
      { ticketTypeId: tt.value, sectionCodes }));
    if (r) {
      flash('ok', `Đã gán ${r.updated} ghế${r.skipped ? `, bỏ qua ${r.skipped} ghế đang giữ/đã bán/đã chặn` : ''}.`);
      reload();
    }
  });
  const zonesNote = s.sections.some((x) => x.zone)
    ? h('p', { class: 'small muted' }, 'Khu đứng bán theo số lượng, khách chỉ chọn khu: mỗi khu cần một loại vé "Theo khu" ở tab ', ticketsLink, '.')
    : null;
  return h('div', { class: 'seats-panel' },
    h('h4', {}, 'Ghế ngồi'),
    seatSecs.length ? h('p', { class: `small ${left ? 'warn' : 'muted'}` }, left
      ? `Còn ${left} ghế chưa có giá. Bấm chọn khu trên sơ đồ (hoặc tick trong bảng), chọn loại vé rồi bấm "Gán".`
      : 'Mọi ghế đã có giá. Muốn đổi giá một khu: chọn khu đó rồi gán loại vé khác.') : null,
    zonesNote,
    map ? h('div', { class: 'section-map-wrap' }, map.el,
      h('div', { class: 'legend small muted' }, h('span', { class: 'lg lg-done' }), 'đã gán giá', h('span', { class: 'lg lg-none' }), 'chưa gán',
        h('span', { class: 'lg lg-picked' }), 'đang chọn')) : null,
    head, table,
    !seatSecs.length ? null : seated.length ? assign : h('p', { class: 'muted small' }, 'Thêm loại vé "Chọn ghế" (ở tab Loại vé & giá) để gán cho các khu.'));
}

function ticketRow(ev: EventView, t: TicketType, reload: () => void, editable: boolean): HTMLTableRowElement {
  const price = h('input', { name: 'price', value: t.price.toLocaleString('vi-VN'), inputmode: 'numeric', size: 10, disabled: !editable, 'aria-label': `Giá ${t.code}` });
  price.addEventListener('input', () => { const p = parseVnd(price.value); price.value = p === null ? '' : p.toLocaleString('vi-VN'); });
  const cap = h('input', { name: 'capacity', type: 'number', min: t.held + t.sold, value: t.capacity ?? '', size: 6,
    disabled: !editable || t.mode === 'SEATED', placeholder: t.mode === 'SEATED' ? 'theo ghế' : null, 'aria-label': `Sức chứa ${t.code}` });
  const status = h('select', { name: 'status', disabled: !editable, 'aria-label': `Trạng thái ${t.code}` },
    ...['ACTIVE', 'PAUSED', 'HIDDEN'].map((s) => h('option', { value: s, selected: s === t.status }, statusLabel(s))));
  const save = async () => {
    const p = parseVnd(price.value);
    if (p === null) { flash('err', 'Giá không hợp lệ.'); return; }
    const body: Record<string, unknown> = { price: p, status: status.value };
    if (t.mode === 'GA') body.capacity = Number(cap.value);
    if (await attempt(() => api.call('PATCH', `/v1/admin/ticket-types/${t.id}`, body), `Đã lưu loại vé ${t.code}.`)) reload();
  };
  const canDelete = editable && t.held + t.sold === 0 && (ev.status === 'DRAFT' || ev.status === 'PUBLISHED');
  return h('tr', { 'data-ticket-type': t.code },
    h('td', {}, h('code', { class: 'tt-code' }, t.code), h('div', { class: 'small muted' },
      t.mode === 'SEATED' ? 'Chọn ghế' : t.zoneCode ? h('span', { class: 'zone-tag', 'data-zone-code': t.zoneCode }, `Khu ${t.zoneCode}`) : 'Vé đứng')),
    h('td', {}, t.name, h('div', { class: 'muted small' }, `${t.minPerOrder}–${t.maxPerOrder} vé/đơn · bán ${formatVnTime(t.saleStartsAt)} → ${formatVnTime(t.saleEndsAt)}`)),
    h('td', {}, price, h('div', { class: 'muted small' }, formatVnd(t.price))),
    h('td', {}, cap),
    h('td', { class: 'num' }, t.held),
    h('td', { class: 'num' }, t.sold),
    h('td', { class: 'num' }, t.available ?? '—'),
    h('td', {}, status),
    h('td', { class: 'row' },
      editable ? h('button', { type: 'button', onclick: save }, 'Lưu') : null,
      canDelete ? h('button', { type: 'button', class: 'danger secondary', onclick: async () => {
        if (await attempt(() => api.call('DELETE', `/v1/admin/ticket-types/${t.id}`), `Đã xoá ${t.code}.`)) reload();
      } }, 'Xoá') : null),
  );
}

/**
 * "Thêm loại vé": name, price, kind (standing with a quantity, seats on the map, or a zone of the map sold by
 * quantity); the rest is optional.
 */
function addTicketForm(s: Show, reload: () => void): HTMLElement {
  const hasSeats = s.sections.some((x) => !x.zone);
  const freeZones = s.sections.filter((x) => x.zone && !s.ticketTypes.some((t) => t.zoneCode === x.code));
  const hasZones = freeZones.length > 0;
  const name = h('input', { name: 'name', required: true, maxlength: 200, placeholder: 'Ví dụ: Vé VIP', 'aria-label': 'Tên loại vé mới' });
  const price = h('input', { name: 'price', required: true, inputmode: 'numeric', placeholder: '500.000', 'aria-label': 'Giá loại vé mới' });
  const priceSay = h('span', { class: 'small muted', 'aria-live': 'polite' }, '');
  price.addEventListener('input', () => {
    const p = parseVnd(price.value);
    price.value = p === null ? '' : p.toLocaleString('vi-VN');
    priceSay.textContent = p === null ? '' : formatVnd(p);
  });
  const cap = h('input', { name: 'capacity', type: 'number', min: 1, placeholder: '100', 'aria-label': 'Sức chứa loại vé mới' });
  const kindGA = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'GA', checked: !hasSeats && !hasZones });
  const kindSeated = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'SEATED', checked: hasSeats && !hasZones, disabled: !hasSeats });
  const kindZone = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'ZONE', checked: hasZones, disabled: !hasZones });
  const zone = h('select', { name: 'zoneCode', 'aria-label': 'Khu của loại vé mới' },
    ...freeZones.map((z) => h('option', { value: z.code }, `${z.code} · ${z.name}`)));
  const zoneField = field('Khu', zone, 'Mỗi khu một loại vé; khách bấm khu trên sơ đồ rồi chọn số lượng.');
  const capField = field('Số lượng vé', cap);
  const code = h('input', { name: 'code', maxlength: 20, placeholder: 'tự tạo từ tên', 'aria-label': 'Mã loại vé mới' });
  let codeTouched = false;
  let nameTouched = false;
  code.addEventListener('input', () => { codeTouched = true; });
  name.addEventListener('input', () => { nameTouched = true; if (!codeTouched) code.value = codeFromName(name.value); });
  // a zone names the ticket type until staff type their own name / code
  const fromZone = () => {
    const z = freeZones.find((x) => x.code === zone.value);
    if (!kindZone.checked || !z) return;
    if (!nameTouched) name.value = z.name;
    if (!codeTouched) code.value = codeFromName(z.code);
  };
  const sync = () => {
    capField.hidden = kindSeated.checked;
    zoneField.hidden = !kindZone.checked;
    fromZone();
  };
  kindGA.addEventListener('change', sync);
  kindSeated.addEventListener('change', sync);
  kindZone.addEventListener('change', sync);
  zone.addEventListener('change', fromZone);
  sync();
  const maxPer = h('input', { name: 'maxPerOrder', type: 'number', min: 1, max: 50, value: 10, 'aria-label': 'Tối đa vé mỗi đơn' });
  const saleStarts = h('input', { name: 'saleStartsAt', type: 'datetime-local', value: toVnInput(new Date().toISOString()), 'aria-label': 'Bắt đầu bán' });
  const saleEnds = h('input', { name: 'saleEndsAt', type: 'datetime-local', value: toVnInput(s.startsAt), 'aria-label': 'Kết thúc bán' });
  const form = h('form', { class: 'add-tt', 'aria-label': 'Thêm loại vé' },
    h('h4', {}, 'Thêm loại vé'),
    h('div', { class: 'cols' },
      field('Tên loại vé', name),
      h('div', {}, field('Giá vé (đ)', price), priceSay)),
    h('fieldset', { class: 'kinds' },
      h('legend', {}, 'Khách mua thế nào?'),
      h('label', { class: 'kind' }, kindGA, h('span', {}, h('strong', {}, 'Vé đứng / không chọn chỗ'), h('small', {}, 'Bán theo số lượng, ai đến trước vào trước.'))),
      h('label', { class: `kind${hasSeats ? '' : ' disabled'}` }, kindSeated, h('span', {}, h('strong', {}, 'Chọn chỗ trên sơ đồ'),
        h('small', {}, hasSeats ? 'Khách chọn ghế. Sau khi thêm, chọn khu trên sơ đồ ở tab Sơ đồ ghế để gán giá.'
          : 'Cần địa điểm có sơ đồ ghế và đã tạo ghế cho suất.'))),
      h('label', { class: `kind${hasZones ? '' : ' disabled'}` }, kindZone, h('span', {}, h('strong', {}, 'Theo khu (không chọn ghế)'),
        h('small', {}, hasZones ? 'Khách bấm vào khu trên sơ đồ rồi chọn số lượng, không chọn ghế cụ thể.'
          : s.sections.some((x) => x.zone) ? 'Mọi khu đứng của suất đã có loại vé.' : 'Cần sơ đồ có khu đứng và đã tạo ghế/khu cho suất.')))),
    zoneField,
    capField,
    h('details', { class: 'more' },
      h('summary', {}, 'Tuỳ chọn thêm (mã vé, thời gian bán, giới hạn mỗi đơn)'),
      h('div', { class: 'cols' },
        field('Mã loại vé', code, 'Chữ in hoa, số, dấu gạch. Để trống: tự tạo từ tên.'),
        field('Tối đa vé mỗi đơn', maxPer),
        field('Bắt đầu bán (giờ VN)', saleStarts),
        field('Kết thúc bán (giờ VN)', saleEnds))),
    h('button', { type: 'submit' }, 'Thêm loại vé'));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const p = parseVnd(price.value);
    if (p === null) { flash('err', 'Nhập giá vé.'); return; }
    const c = (code.value.trim() || codeFromName(name.value)).toUpperCase();
    if (!c) { flash('err', 'Nhập tên loại vé.'); return; }
    const mode = kindSeated.checked ? 'SEATED' : 'GA';
    const body: Record<string, unknown> = {
      code: c, name: name.value.trim(), price: p, mode,
      maxPerOrder: Number(maxPer.value), saleStartsAt: fromVnInput(saleStarts.value), saleEndsAt: fromVnInput(saleEnds.value),
    };
    if (kindZone.checked) {
      if (!zone.value) { flash('err', 'Chọn khu.'); return; }
      body.zoneCode = zone.value;
    }
    if (mode === 'GA') {
      if (!(Number(cap.value) > 0)) { flash('err', 'Nhập số lượng vé.'); return; }
      body.capacity = Number(cap.value);
    }
    const ok = mode === 'SEATED' ? `Đã thêm loại vé ${c}. Giờ chọn khu trên sơ đồ để gán giá ${formatVnd(p)}.`
      : kindZone.checked ? `Đã thêm loại vé ${c} cho khu ${zone.value}.` : `Đã thêm loại vé ${c}.`;
    if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/ticket-types`, body), ok)) reload();
  });
  return form;
}

// ---------- venues & seat maps ----------

async function renderVenues(): Promise<void> {
  const opts = await loadOptions();
  const create = h('form', { class: 'card', 'aria-label': 'Thêm địa điểm' },
    h('h3', {}, 'Thêm địa điểm'),
    h('div', { class: 'cols' },
      field('Tên địa điểm', h('input', { name: 'name', required: true, maxlength: 200, placeholder: 'Nhà hát Bến Thành' })),
      field('Tỉnh/thành', h('select', { name: 'provinceCode', required: true },
        ...PROVINCES.map(([c, n]) => h('option', { value: c }, n))))),
    h('button', { type: 'submit' }, 'Thêm địa điểm'));
  const venueId = new CreateId(); // a retried submit sends the same id: the server answers the venue it made
  create.addEventListener('submit', async (e) => {
    e.preventDefault();
    const v = await attempt(() => venueId.run((id) => api.call<{ id: string }>('POST', '/v1/admin/venues',
      { id, name: val(create, 'name'), provinceCode: val(create, 'provinceCode') })), 'Đã thêm địa điểm. Tải sơ đồ ghế (JSON) nếu có chỗ ngồi.');
    if (v) go(`#/venues/${v.id}`);
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Địa điểm & sơ đồ ghế')),
    h('div', { class: 'event-list' }, ...(opts.venues.length ? opts.venues.map((v) => h('article', { class: 'event-row', 'data-venue': v.id },
      h('div', { class: 'event-main' }, h('a', { href: `#/venues/${v.id}`, class: 'event-title' }, v.name),
        h('div', { class: 'muted small' }, `${provinceName(v.provinceCode)} · ${seatMapSummary(v)}`)),
      h('a', { class: 'button secondary', href: `#/venues/${v.id}` }, hasSeatMap(v) ? 'Xem / thay sơ đồ' : 'Tải sơ đồ ghế'))) : [h('p', { class: 'empty' }, 'Chưa có địa điểm.')])),
    create,
  );
}

async function renderVenue(id: string): Promise<void> {
  const opts = await loadOptions();
  const venue = opts.venues.find((v) => v.id === id);
  let map = null;
  try {
    map = await fetchSeatMap(api, id);
  } catch (e) {
    flash('err', errorMessage(e));
  }
  const seats = map ? map.sections.reduce((n, s) => n + (s.rows ?? []).reduce((m, r) => m + r.seats.length, 0), 0) : 0;
  const zones = map ? map.sections.filter((s) => s.zone).length : 0;
  const current = map
    ? h('section', { class: 'card', 'aria-label': 'Sơ đồ hiện tại' },
      h('div', { class: 'show-head' },
        h('div', {}, h('h3', {}, 'Sơ đồ hiện tại'), h('div', { class: 'muted small' }, countsText({ sections: map.sections.length, seats, zones }))),
        downloadLink(map, `so-do-ghe-${id.slice(0, 8)}.json`)),
      seatMapPreview(map))
    : h('p', { class: 'empty' }, 'Địa điểm chưa có sơ đồ ghế.');
  const upload = seatMapUploader(api, id, () => { flash('ok', 'Đã thay sơ đồ ghế.'); void renderVenue(id); });
  shell(
    h('p', {}, h('a', { href: '#/venues' }, '← Địa điểm')),
    h('div', { class: 'page-head' }, h('h1', {}, venue?.name ?? 'Địa điểm')),
    current,
    upload.el,
  );
}

// ---------- checkout anti-bot flags ----------

const RISK_TABS: [string, string][] = [['OPEN', 'Chờ xử lý'], ['DISMISSED', 'Đã bỏ qua'], ['ACTIONED', 'Đã chặn'], ['', 'Tất cả']];
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

async function renderRisk(): Promise<void> {
  const params = new URLSearchParams(location.hash.split('?')[1] ?? '');
  const status = params.get('status') ?? 'OPEN';
  const showId = (params.get('showId') ?? '').toLowerCase();
  const filter = { showId: UUID_RE.test(showId) ? showId : '', status };
  const link = (st: string, show: string) => {
    const q = new URLSearchParams();
    q.set('status', st);
    if (show) q.set('showId', show);
    return `#/risk?${q.toString()}`;
  };
  const list = await attempt(() => riskFlagsView(api, filter, {
    onChange: () => { flash('ok', 'Đã cập nhật cờ.'); void renderRisk(); },
    confirm: (m) => window.confirm(m),
    onError: (m) => flash('err', m),
  }));
  const showInput = h('input', { name: 'showId', value: filter.showId, placeholder: 'Mã suất (UUID), để trống = mọi suất',
    'aria-label': 'Lọc theo suất', spellcheck: 'false' });
  const form = h('form', { class: 'row' }, showInput, h('button', { type: 'submit', class: 'secondary' }, 'Lọc'));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = showInput.value.trim().toLowerCase();
    if (v && !UUID_RE.test(v)) {
      flash('err', 'Mã suất phải là một UUID.');
      return;
    }
    go(link(status, v));
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Cờ chống bot ở checkout'), form),
    h('nav', { class: 'tabs', 'aria-label': 'Lọc theo trạng thái' },
      ...RISK_TABS.map(([v, label]) => h('a', { href: link(v, filter.showId), class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, label))),
    list,
  );
}

// ---------- sales reconciliation ----------

async function renderSales(): Promise<void> {
  const filter = salesFilterFromParams(new URLSearchParams(location.hash.split('?')[1] ?? ''));
  // the selects: the staff's events, and the shows of the chosen one (a failure leaves the select with the id only)
  const [list, ev] = await Promise.all([
    api.call<{ items: ListItem[] }>('GET', '/v1/admin/events').catch(() => null),
    filter.eventId ? api.call<EventView>('GET', `/v1/admin/events/${filter.eventId}`).catch(() => null) : null,
  ]);
  const form = salesFilterForm(filter, { events: list?.items ?? [], shows: ev?.shows ?? [], onSubmit: (f) => go(salesHash(f)) });
  const view = salesView(api, filter, { onUnauthenticated: () => { api.setStaff(null); go('#/login'); } });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Đối soát bán vé')),
    h('p', { class: 'muted small' }, 'Danh sách vé đã bán kèm người mua và giao dịch thanh toán, để đối chiếu với sao kê của cổng thanh toán.'),
    form, view.el,
  );
}

// ---------- event trace ----------

function renderTrace(): void {
  const filter = traceFilterFromParams(new URLSearchParams(location.hash.split('?')[1] ?? ''));
  const view = traceView(api, filter, { onUnauthenticated: () => { api.setStaff(null); go('#/login'); } });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Truy vết')),
    h('p', { class: 'muted small' }, 'Dòng sự kiện của một đơn hàng, khách hàng hay giao dịch qua các dịch vụ (đơn hàng, thanh toán, vé, email, phòng chờ), để tìm nguyên nhân khi có sự cố. Chỉ để tra cứu: số liệu tiền xem ở Đối soát bán vé.'),
    traceForm(filter, (f) => go(traceHash(f))), view.el,
  );
}

// ---------- ticket e-mails ----------

async function renderEmails(): Promise<void> {
  const params = new URLSearchParams(location.hash.split('?')[1] ?? '');
  const lower = (k: string) => (params.get(k) ?? '').trim().toLowerCase();
  const orderId = UUID_RE.test(lower('orderId')) ? lower('orderId') : '';
  const eventId = UUID_RE.test(lower('eventId')) ? lower('eventId') : '';
  const status = ['QUEUED', 'SENT', 'LOGGED', 'FAILED'].includes(params.get('status') ?? '') ? params.get('status')! : '';
  const link = (st: string, order: string, event: string) => {
    const q = new URLSearchParams();
    if (st) q.set('status', st);
    if (order) q.set('orderId', order);
    if (event) q.set('eventId', event);
    const qs = q.toString();
    return qs ? `#/emails?${qs}` : '#/emails';
  };
  const table = await attempt(() => emailsTable(api, { status, orderId, eventId }, (id) => `#/emails/${id}`));
  const orderInput = h('input', { name: 'orderId', value: orderId, placeholder: 'Mã đơn (UUID)', 'aria-label': 'Tìm theo mã đơn', spellcheck: 'false' });
  const form = h('form', { class: 'row' }, orderInput, h('button', { type: 'submit', class: 'secondary' }, 'Tìm'));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = orderInput.value.trim().toLowerCase();
    if (v && !UUID_RE.test(v)) {
      flash('err', 'Mã đơn phải là một UUID.');
      return;
    }
    go(link(status, v, eventId));
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, 'Email đã gửi'), form),
    eventId ? h('p', { class: 'muted small' }, `Chỉ email của sự kiện ${eventId.slice(0, 8)}. `, h('a', { href: link(status, orderId, '') }, 'Bỏ lọc sự kiện')) : null,
    h('nav', { class: 'tabs', 'aria-label': 'Lọc theo trạng thái' },
      ...EMAIL_FILTERS.map(([v, label]) => h('a', { href: link(v, orderId, eventId), class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, label))),
    table,
  );
}

async function renderEmail(id: string): Promise<void> {
  const view = await attempt(() => emailDetailView(api, id, {
    onResent: () => { flash('ok', 'Đã xếp lịch gửi lại email.'); void renderEmail(id); },
    onError: (m) => flash('err', m),
  }));
  shell(
    h('p', { class: 'small' }, h('a', { href: '#/emails' }, '← Email đã gửi')),
    view,
  );
}

// ---------- router ----------

async function route(): Promise<void> {
  pageStop?.();
  pageStop = null;
  const path = location.hash.replace(/^#/, '').split('?')[0] || '/events';
  if (!api.staff() && path !== '/login') {
    go('#/login');
    return;
  }
  if (path === '/login') return renderLogin();
  if (path === '/events') return renderEvents();
  if (path === '/events/new') return renderNewEvent();
  if (path === '/venues') return renderVenues();
  if (path === '/risk') return renderRisk();
  if (path === '/sales') return renderSales();
  if (path === '/trace') return renderTrace();
  if (path === '/emails') return renderEmails();
  const em = /^\/emails\/([0-9a-f-]{36})$/.exec(path);
  if (em) return renderEmail(em[1]!);
  const v = /^\/venues\/([0-9a-f-]{36})$/.exec(path);
  if (v) return renderVenue(v[1]!);
  const m = /^\/events\/([0-9a-f-]{36})$/.exec(path);
  if (m) return renderEvent(m[1]!);
  go('#/events');
}

window.addEventListener('hashchange', () => void route());
void route();
