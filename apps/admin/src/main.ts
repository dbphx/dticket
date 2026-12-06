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
import { applyDocumentLang, locale, onLangChange, setLang, t } from './i18n.js';
import { devStaffSource, focusLang, topBar } from './topbar.js';
import { pageLife } from './pagelife.js';
import { MAX_COVER_BYTES, uploadCover, validSlug } from './media.js';
import { checkinTab } from './checkin.js';
import { flagStatusLabel, riskFlagsView } from './risk.js';
import { emailDetailView, emailFilters, emailsTable } from './emails.js';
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

/** Who is signed in: the dev mock for now; a real staff login swaps this source only (topbar.ts). */
const staffSource = devStaffSource(api);

function signOut(): void {
  api.setStaff(null);
  go('#/login');
}

/** The top bar for the current page (no tabs / user on the sign-in page). */
function bar(): HTMLElement {
  return topBar({
    here: location.hash,
    user: location.hash.startsWith('#/login') ? null : staffSource.current(),
    onLang: (l) => setLang(l),
    onSwitchUser: () => go('#/login?switch=1'),
    onLogout: signOut,
  });
}

function shell(...content: (Node | null)[]): void {
  const box = h('div', { id: 'flash' });
  paintFlash(box);
  flashMsg = null;
  app.replaceChildren(
    h('div', { class: 'layout' },
      bar(),
      h('main', { id: 'main' }, box, ...content.filter((c): c is Node => c !== null))),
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
  const current = api.staff();
  const switching = !!current && location.hash.includes('switch=1');
  const input = h('input', { name: 'staff', required: true, placeholder: DEV_STAFF, autocomplete: 'off', spellcheck: 'false' });
  const form = h('form', { class: 'card login' },
    h('h1', {}, switching ? t('login.switchTitle') : t('login.title')),
    h('p', { class: 'muted' }, t('login.lead')),
    switching ? h('p', { class: 'small', 'data-current-staff': '' }, t('login.current', current!)) : null,
    field(t('login.staffId'), input),
    h('div', { class: 'row' },
      h('button', { type: 'submit' }, t('login.submit')),
      h('button', { type: 'button', class: 'secondary', onclick: () => { input.value = DEV_STAFF; } }, t('login.useDev')),
      switching ? h('a', { href: '#/events', class: 'button secondary' }, t('login.back')) : null),
  );
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const id = input.value.trim().toLowerCase();
    if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(id)) {
      flash('err', t('login.badId'));
      return;
    }
    api.setStaff(id);
    go('#/events');
  });
  const box = h('div', { id: 'flash' });
  paintFlash(box);
  flashMsg = null;
  app.replaceChildren(h('div', { class: 'layout' }, bar(), h('main', { class: 'center', id: 'main' }, box, form)));
}

// ---------- list ----------

const LIST_TABS = ['', 'ON_SALE', 'PUBLISHED', 'DRAFT', 'SOLD_OUT', 'ENDED', 'CANCELLED'] as const;
const listTabLabel = (v: (typeof LIST_TABS)[number]) => t(v ? `events.tab.${v}` : 'events.tab.all');

function dateBlock(iso: string | null): HTMLElement {
  const v = toVnInput(iso);
  if (!v) return h('div', { class: 'date-block empty-date' }, h('b', {}, '—'), h('span', {}, t('events.noShow')));
  const [date] = v.split('T');
  const [y, m, d] = date!.split('-');
  return h('div', { class: 'date-block' }, h('b', {}, d!), h('span', {}, t('events.monthYear', m!, y!)));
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
        h('div', { class: 'muted small' }, t('events.rowLine', formatVnTime(e.firstShowAt), formatVnTime(e.saleOpensAt), e.showCount))),
      h('div', { class: 'event-stats' },
        badge(e.status),
        h('div', { class: 'small muted' }, t('events.sold', e.sold, e.capacity)),
        meter(e.capacity ? Math.min(100, Math.round((e.sold / e.capacity) * 100)) : 0)),
      h('a', { class: 'button secondary', href: `#/events/${e.id}` }, t('events.manage')),
    )) : [h('p', { class: 'empty' }, n ? t('events.noMatch') : t('events.emptyTab'))]));
  };
  const search = h('input', { type: 'search', placeholder: t('events.search'), 'aria-label': t('events.search'),
    oninput: (e: Event) => paint((e.target as HTMLInputElement).value) });
  paint('');
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, t('events.title')),
      h('div', { class: 'row' }, search, h('a', { href: '#/events/new', class: 'button create' }, t('events.create')))),
    h('nav', { class: 'tabs', 'aria-label': t('common.filterByStatus') },
      ...LIST_TABS.map((v) => h('a', { href: v ? `#/events?status=${v}` : '#/events', class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, listTabLabel(v)))),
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
  slug.addEventListener('input', () => slug.setCustomValidity(validSlug(slug.value) ? '' : t('slug.invalid')));
  let slugTouched = false;
  slug.addEventListener('input', () => { slugTouched = true; });
  title.addEventListener('input', () => { if (!slugTouched) slug.value = slugify(title.value); });
  const form = h('form', { class: 'card' },
    h('h1', {}, t('new.title')),
    field(t('field.eventName'), title),
    field(t('field.slug'), slug, t('new.slugHint')),
    field(t('field.category'), optionSelect('categoryId', opts.categories)),
    field(t('field.organizer'), h('input', { name: 'organizerName', required: true, maxlength: 200 })),
    field(t('field.summary'), h('textarea', { name: 'summary', rows: 2, maxlength: 500 })),
    field(t('new.saleOpens'), h('input', { name: 'saleOpensAt', type: 'datetime-local' })),
    h('div', { class: 'row' }, h('button', { type: 'submit' }, t('new.submit')), h('a', { href: '#/events', class: 'button secondary' }, t('common.abort'))),
  );
  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const body: Record<string, unknown> = {
      title: val(form, 'title'), slug: val(form, 'slug'), categoryId: val(form, 'categoryId'),
      organizerName: val(form, 'organizerName'), summary: val(form, 'summary'),
    };
    const opens = fromVnInput(val(form, 'saleOpensAt'));
    if (opens) body.saleOpensAt = opens;
    const ev2 = await attempt(() => api.call<EventView>('POST', '/v1/admin/events', body), t('new.created'));
    if (ev2) go(`#/events/${ev2.id}`);
  });
  shell(form);
}

// ---------- the event page: one workspace per event, a tab per kind of setting ----------

const EVENT_TABS: EventTab[] = ['overview', 'info', 'schedule', 'tickets', 'seats', 'waiting', 'limits', 'risk', 'checkin'];

/** What the current page keeps running (the waiting room's / check-in's live poll): see pagelife.ts. */
const life = pageLife();

function tabOf(hash: string): EventTab {
  const tab = new URLSearchParams(hash.split('?')[1] ?? '').get('tab') ?? '';
  return EVENT_TABS.find((k) => k === tab) ?? 'overview';
}

async function renderEvent(id: string): Promise<void> {
  const gen = life.begin(); // a reload is a new render too: the previous poller stops, a stale one never takes the slot
  const tab = tabOf(location.hash);
  const [ev, opts, wr] = await Promise.all([
    attempt(() => api.call<EventView>('GET', `/v1/admin/events/${id}`)), loadOptions(),
    tab === 'overview' || tab === 'waiting' || tab === 'tickets' ? loadGate(api, id) : Promise.resolve(null),
  ]);
  if (!ev) {
    shell(h('p', {}, h('a', { href: '#/events' }, t('event.backList'))));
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
  if (ev.status === 'DRAFT') actions.append(act(t('event.publish'), 'publish', t('event.published')));
  if (ev.status === 'PUBLISHED') actions.append(act(t('event.startSale'), 'start-sale', t('event.saleStarted')));
  const sale = saleAction(ev);
  if (sale) {
    const run = async () => {
      if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/${sale.path}`), sale.ok)) reload();
    };
    actions.append(h('button', { type: 'button', class: sale.confirm ? 'secondary' : '', 'data-sale-action': sale.path,
      onclick: () => sale.confirm ? askInPage(document.querySelector<HTMLElement>('nav.tabs') ?? actions, sale.confirm, t('sale.stopGo'), () => void run(), 'stop-sale') : void run() },
    sale.label));
  }
  if (ev.status !== 'DRAFT') actions.append(h('a', { class: 'button secondary', href: publicEventUrl(ev.slug, location, import.meta.env.VITE_PUBLIC_WEB_URL), target: '_blank', rel: 'noopener' }, t('event.viewPublic')));
  if (!final) {
    const reason = h('input', { name: 'cancelReason', placeholder: t('event.cancelReason'), 'aria-label': t('event.cancelReason'), maxlength: 500 });
    const cancelBox = h('div', { class: 'row danger-zone', hidden: true }, reason,
      h('button', { type: 'button', class: 'danger', onclick: async () => {
        if (!reason.value.trim()) { flash('err', t('event.cancelReasonRequired')); return; }
        if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/cancel`, { reason: reason.value.trim() }), t('event.cancelled'))) reload();
      } }, t('event.cancelConfirm')));
    actions.append(h('button', { type: 'button', class: 'danger secondary', onclick: () => { cancelBox.hidden = !cancelBox.hidden; } }, t('event.cancel')), cancelBox);
  }

  let body: HTMLElement;
  switch (tab) {
    case 'info': body = h('div', {}, coverCard(ev, reload), infoForm(ev, opts, final, reload)); break;
    case 'schedule': body = scheduleTab(ev, opts, final, reload); break;
    case 'tickets': body = ticketsTab(ev, final, reload, wr); break;
    case 'seats': body = seatsTab(ev, opts, final, reload); break;
    case 'waiting': {
      const pane = waitingRoomTab(api, ev, wr ?? { gate: null, error: null }, {
        ok: (m) => flash('ok', m), err: (m) => flash('err', m), reload,
      });
      life.claim(gen, pane.stop);
      body = pane.el;
      break;
    }
    case 'checkin': {
      const pane = checkinTab(api, ev, { ok: (m) => flash('ok', m), err: (m) => flash('err', m) });
      life.claim(gen, pane.stop);
      body = pane.el;
      break;
    }
    case 'limits': body = limitsTab(ev, final, reload); break;
    case 'risk': body = await riskTab(ev); break;
    default: body = await overviewTab(ev, wr);
  }

  shell(
    h('p', {}, h('a', { href: '#/events' }, t('event.backMine'))),
    h('div', { class: 'page-head' }, h('h1', {}, ev.title, ' ', badge(ev.status)), actions),
    ev.cancelReason ? h('p', { class: 'flash flash-err' }, t('event.cancelReasonLine', ev.cancelReason)) : null,
    h('nav', { class: 'tabs steps', 'aria-label': t('event.tabsLabel') },
      ...EVENT_TABS.map((v) => h('a', { href: `#/events/${id}?tab=${v}`, class: v === tab ? 'active' : '',
        'aria-current': v === tab ? 'page' : null }, t(`tab.${v}`)))),
    body,
  );
}

// ---------- tab: Tổng quan ----------

async function overviewTab(ev: EventView, wr: WrViewData | null): Promise<HTMLElement> {
  const live = ev.shows.filter((s) => s.status !== 'CANCELLED');
  const sold = live.reduce((n, s) => n + s.ticketTypes.reduce((m, t) => m + t.sold, 0), 0);
  const cap = live.reduce((n, s) => n + s.ticketTypes.reduce((m, t) => m + (t.capacity ?? sectionSeats(s, t.code)), 0), 0);
  const facts = h('section', { class: 'card', 'aria-label': t('ov.facts') },
    h('div', { class: 'tiles' },
      h('div', { class: 'tile', 'data-fact': 'sold' }, h('span', { class: 'tile-label' }, t('ov.sold')), h('strong', {}, `${sold} / ${cap}`),
        h('small', { class: 'muted' }, t('ov.soldHint'))),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, t('ov.saleOpens')), h('strong', {}, formatVnTime(ev.saleOpensAt)),
        h('small', { class: 'muted' }, t('ov.vnTime'))),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, t('ov.perAccount')), h('strong', {}, t('ov.perShow', ev.maxTicketsPerCustomerPerShow)),
        h('small', { class: 'muted' }, h('a', { href: `#/events/${ev.id}?tab=limits` }, t('ov.changeInLimits')))),
      h('div', { class: 'tile' }, h('span', { class: 'tile-label' }, t('ov.hold')), h('strong', {}, t('ov.minutes', Math.round(ev.holdTtlSeconds / 60))),
        h('small', { class: 'muted' }, t('ov.holdHint')))));
  const shows = h('section', { class: 'card', 'aria-label': t('ov.shows') },
    h('h3', {}, t('ov.shows')),
    ...(ev.shows.length ? ev.shows.map((s) => h('div', { class: 'ov-show', 'data-show': s.id },
      h('div', {}, h('strong', {}, s.name ?? t('common.show')), ' ', badge(s.status),
        h('div', { class: 'muted small' }, `${formatVnTime(s.startsAt)} → ${formatVnTime(s.endsAt)} · ${s.venueName}`
          + mapLine(s))),
      s.ticketTypes.length
        ? h('table', { class: 'grid' },
          h('thead', {}, h('tr', {}, ...[t('col.ticketType'), t('col.price'), t('col.sold'), t('col.held'), t('col.left'), t('common.status')].map((x) => h('th', {}, x)))),
          h('tbody', {}, ...s.ticketTypes.map((t) => h('tr', { 'data-ticket-type': t.code },
            h('td', {}, `${t.name} `, h('code', { class: 'tt-code small' }, t.code)),
            h('td', {}, formatVnd(t.price)),
            h('td', { class: 'num' }, t.sold),
            h('td', { class: 'num' }, t.held),
            h('td', { class: 'num' }, t.available ?? '—'),
            h('td', {}, statusLabel(t.status))))))
        : h('p', { class: 'muted small' }, t('ov.noTypes'), h('a', { href: `#/events/${ev.id}?tab=tickets` }, t('ov.addTypes')))))
      : [h('p', { class: 'muted' }, t('ov.noShows'), h('a', { href: `#/events/${ev.id}?tab=schedule` }, t('ov.addShows')))]));
  // the waiting room, in one card (the tab has the controls)
  let wrCard: HTMLElement;
  if (!wr || wr.error || !wr.gate) {
    wrCard = h('section', { class: 'card', 'aria-label': t('wr.title') }, h('h3', {}, t('wr.title')),
      h('p', { class: 'muted small' }, wr?.error ? t('wr.readFailed', wr.error) : ''));
  } else {
    const mine = wr.gate.on ? wr.gate.session : null;
    wrCard = h('section', { class: 'card', 'aria-label': t('wr.title'), 'data-wr-overview': mine ? 'ON' : 'OFF' },
      h('div', { class: 'show-head' }, h('h3', {}, gateLabel(!!mine)), h('a', { class: 'button secondary', href: `#/events/${ev.id}?tab=waiting` }, t('ov.wrManage'))),
      mine
        ? h('p', { class: 'small' }, t('ov.wrOn', mine.rate, effectiveMaxActive(mine), Math.round(mine.admissionTtlS / 60)))
        : h('p', { class: 'muted small' }, t('ov.wrOff')),
      mine ? liveBox(wr.gate.live, mine) : null);
  }
  return h('div', {},
    ev.status === 'DRAFT' || ev.status === 'PUBLISHED' ? readinessCard(ev) : null,
    stoppedLine(ev) ? h('p', { class: 'flash flash-warn', 'data-fact': 'sale-stopped' }, `${stoppedLine(ev)}. `,
      t('ov.stoppedTail')) : null,
    facts, shows, wrCard,
    h('p', { class: 'small' }, h('a', { href: salesHash({ eventId: ev.id }), 'data-link': 'sales' }, t('ov.linkSales')), ' · ',
      h('a', { href: `#/emails?eventId=${ev.id}`, 'data-link': 'emails' }, t('ov.linkEmails'))));
}

/** " · sơ đồ 272 ghế" / " · 12 khu đứng" / both, for a show line. */
function mapLine(s: Show): string {
  const seats = s.sections.reduce((n, x) => n + x.seats, 0);
  const zones = s.sections.filter((x) => x.zone).length;
  const parts = [seats ? t('map.seats', seats) : '', zones ? t('map.zones', zones) : ''].filter(Boolean);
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
  slugInput.addEventListener('input', () => slugInput.setCustomValidity(validSlug(slugInput.value) ? '' : t('slug.invalid')));
  const slugHint = final ? t('info.slugFinal')
    : ev.status === 'DRAFT' ? t('info.slugDraft') : t('info.slugRedirect');
  const info = h('form', { class: 'card', 'aria-label': t('info.label') },
    field(t('field.eventName'), h('input', { name: 'title', value: ev.title, required: true, minlength: 3, maxlength: 200, disabled: ev.status === 'CANCELLED' })),
    field(t('field.slug'), slugInput),
    h('small', { id: 'slug-warn', class: ev.status !== 'DRAFT' && !final ? 'warn' : 'muted', 'data-slug-hint': '' }, slugHint),
    h('div', { class: 'cols' },
      field(t('field.category'), optionSelect('categoryId', opts.categories, ev.categoryId)),
      field(t('field.organizer'), h('input', { name: 'organizerName', value: ev.organizerName, maxlength: 200 }))),
    field(t('field.summary'), h('textarea', { name: 'summary', rows: 2, maxlength: 500 }, ev.summary)),
    field(t('info.description'), h('textarea', { name: 'descriptionHtml', rows: 8 }, ev.descriptionHtml)),
    h('label', { class: 'check' }, h('input', { name: 'isListed', type: 'checkbox', checked: ev.isListed, disabled: final }), t('info.listed')),
    final ? null : h('button', { type: 'submit' }, t('info.save')),
  );
  info.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = { title: val(info, 'title'), summary: val(info, 'summary'), descriptionHtml: val(info, 'descriptionHtml'),
      isListed: info.querySelector<HTMLInputElement>('[name="isListed"]')!.checked };
    if (ev.status !== 'ENDED') Object.assign(body, { categoryId: val(info, 'categoryId'), organizerName: val(info, 'organizerName') });
    const newSlug = val(info, 'slug');
    if (!final && newSlug !== ev.slug) {
      if (!validSlug(newSlug)) { flash('err', t('info.slugBad')); return; }
      if (ev.status !== 'DRAFT' && !confirm(t('info.slugConfirm', newSlug, ev.slug))) return;
      body.slug = newSlug;
    }
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, body), t('common.saved'))) reload();
  });
  return info;
}

// ---------- tab: Thời gian & suất diễn ----------

function scheduleTab(ev: EventView, opts: { venues: Option[] }, final: boolean, reload: () => void): HTMLElement {
  const sale = h('form', { class: 'card', 'aria-label': t('sch.saleOpens') },
    h('h3', {}, t('sch.saleOpens')),
    field(t('sch.saleOpensField'), h('input', { name: 'saleOpensAt', type: 'datetime-local', value: toVnInput(ev.saleOpensAt), disabled: final }),
      t('sch.saleOpensHint')),
    final ? null : h('button', { type: 'submit' }, t('sch.save')));
  sale.addEventListener('submit', async (e) => {
    e.preventDefault();
    const at = fromVnInput(val(sale, 'saleOpensAt'));
    if (!at) { flash('err', t('sch.required')); return; }
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, { saleOpensAt: at }), t('sch.saved'))) reload();
  });
  return h('section', { 'aria-label': t('common.show') },
    sale,
    ...(ev.shows.length ? ev.shows.map((s) => h('article', { class: 'card show', 'data-show': s.id }, showHead(s, reload, final)))
      : [h('p', { class: 'empty' }, t('sch.noShows'))]),
    final ? null : addShowForm(ev.id, opts.venues, reload));
}

function showHead(s: Show, reload: () => void, final: boolean): HTMLElement {
  const editable = !final && s.status === 'SCHEDULED';
  return h('div', { class: 'show-head' },
    h('div', {},
      h('strong', {}, s.name ?? t('common.show')), ' ', badge(s.status),
      h('div', { class: 'muted' }, `${formatVnTime(s.startsAt)} → ${formatVnTime(s.endsAt)} · ${s.venueName}`),
      s.rescheduledFrom ? h('div', { class: 'muted small' }, t('show.rescheduled', formatVnTime(s.rescheduledFrom))) : null),
    editable ? h('button', { type: 'button', class: 'danger secondary', onclick: async () => {
      if (!confirm(t('show.cancelConfirm'))) return;
      if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/cancel`), t('show.cancelled'))) reload();
    } }, t('show.cancel')) : null,
  );
}

function noShows(ev: EventView): HTMLElement {
  return h('p', { class: 'empty' }, t('ov.noShows'), h('a', { href: `#/events/${ev.id}?tab=schedule` }, t('show.addFirst')));
}

// ---------- tab: Loại vé & giá ----------

function ticketsTab(ev: EventView, final: boolean, reload: () => void, wr: WrViewData | null = null): HTMLElement {
  if (!ev.shows.length) return noShows(ev);
  // informational: a ticket type on sale before the event queue opens sells only once it opens (GO-API-58)
  const mine = wr?.gate?.on ? wr.gate.session : null;
  const early = earlySaleNotice(ev.shows.flatMap((s) => s.ticketTypes), mine);
  return h('section', { 'aria-label': t('common.ticketType') }, early, ...ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const rows = s.ticketTypes.map((t) => ticketRow(ev, t, reload, editable));
    return h('article', { class: 'card show', 'data-show': s.id },
      showHead(s, reload, final),
      h('table', { class: 'grid' },
        h('thead', {}, h('tr', {}, ...[t('col.code'), t('col.name'), t('col.priceVnd'), t('col.quantity'), t('col.held'), t('col.sold'), t('col.left'), t('common.status'), ''].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...rows)),
      rows.length ? null : h('p', { class: 'muted small' }, t('tt.none')),
      editable ? addTicketForm(s, reload) : null,
      s.sections.length && s.ticketTypes.some((t) => t.mode === 'SEATED')
        ? h('p', { class: 'small' }, t('tt.assignHint'), h('a', { href: `#/events/${ev.id}?tab=seats` }, t('tt.seatsTabLink')), '.')
        : null);
  }));
}

// ---------- tab: Sơ đồ ghế ----------

function seatsTab(ev: EventView, opts: { venues: Option[] }, final: boolean, reload: () => void): HTMLElement {
  if (!ev.shows.length) return noShows(ev);
  return h('section', { 'aria-label': t('tab.seats') }, ...ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const venue = opts.venues.find((v) => v.id === s.venueId);
    let panel: HTMLElement;
    if (!s.sections.length && !hasSeatMap(venue)) {
      panel = h('p', { class: 'muted small', 'data-no-seatmap': '' }, t('seats.noMap', s.venueName),
        h('a', { href: `#/venues/${s.venueId}` }, t('seats.uploadForVenue')));
    } else if (editable) {
      panel = seatsPanel(s, ev.status === 'DRAFT', reload);
    } else {
      panel = h('p', { class: 'muted small' }, t('seats.locked'));
    }
    return h('article', { class: 'card show', 'data-show': s.id }, showHead(s, reload, final), panel);
  }));
}

// ---------- tab: Giới hạn mua ----------

function limitsTab(ev: EventView, final: boolean, reload: () => void): HTMLElement {
  const account = h('form', { class: 'card', 'aria-label': t('lim.accountLabel') },
    h('h3', {}, t('lim.account')),
    h('div', { class: 'cols' },
      field(t('lim.maxPerShow'), h('input', { name: 'maxPerShow', type: 'number', min: 1, max: 100, value: ev.maxTicketsPerCustomerPerShow, disabled: final }),
        t('lim.maxPerShowHint')),
      field(t('lim.hold'), h('input', { name: 'holdTtlSeconds', type: 'number', min: 120, max: 1800, value: ev.holdTtlSeconds, disabled: final }),
        t('lim.holdHint'))),
    final ? null : h('button', { type: 'submit' }, t('lim.save')));
  account.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body = { maxTicketsPerCustomerPerShow: Number(val(account, 'maxPerShow')), holdTtlSeconds: Number(val(account, 'holdTtlSeconds')) };
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, body), t('lim.saved'))) reload();
  });
  const perShow = ev.shows.map((s) => {
    const editable = !final && s.status === 'SCHEDULED';
    const own = h('input', { name: 'maxTicketsPerCustomer', type: 'number', min: 1, max: 100, value: s.maxTicketsPerCustomer ?? '',
      placeholder: t('lim.byEvent', ev.maxTicketsPerCustomerPerShow), disabled: !editable, 'aria-label': t('lim.showAria', s.name ?? formatVnTime(s.startsAt)) });
    const saveShow = h('button', { type: 'button', class: 'secondary', disabled: !editable, onclick: async () => {
      const v = own.value.trim() ? Number(own.value) : null;
      if (await attempt(() => api.call('PATCH', `/v1/admin/shows/${s.id}`, { maxTicketsPerCustomer: v }), t('lim.showSaved'))) reload();
    } }, t('common.save'));
    const rows = s.ticketTypes.map((tt) => {
      const ttEditable = editable && tt.status !== 'DELETED';
      const maxPer = h('input', { name: 'maxPerOrder', type: 'number', min: tt.minPerOrder, max: 50, value: tt.maxPerOrder, disabled: !ttEditable,
        'aria-label': t('lim.orderAria', tt.code) });
      return h('tr', { 'data-ticket-type': tt.code },
        h('td', {}, `${tt.name} `, h('code', { class: 'tt-code small' }, tt.code)),
        h('td', {}, String(tt.minPerOrder)),
        h('td', {}, maxPer),
        h('td', {}, ttEditable ? h('button', { type: 'button', class: 'secondary', onclick: async () => {
          if (await attempt(() => api.call('PATCH', `/v1/admin/ticket-types/${tt.id}`, { maxPerOrder: Number(maxPer.value) }), t('lim.ttSaved', tt.code))) reload();
        } }, t('common.save')) : null));
    });
    return h('article', { class: 'card show', 'data-show': s.id },
      showHead(s, reload, true),
      h('div', { class: 'row' }, h('span', { class: 'small' }, t('lim.showLine')), own, saveShow,
        h('small', { class: 'muted' }, t('lim.blank'))),
      rows.length
        ? h('table', { class: 'grid' },
          h('thead', {}, h('tr', {}, ...[t('col.ticketType'), t('col.minPerOrder'), t('col.maxPerOrder'), ''].map((x) => h('th', {}, x)))),
          h('tbody', {}, ...rows))
        : h('p', { class: 'muted small' }, t('lim.noTypes')));
  });
  return h('section', { 'aria-label': t('tab.limits') },
    h('p', { class: 'muted small' }, t('lim.intro1'), t('lim.intro2'),
      h('a', { href: `#/events/${ev.id}?tab=waiting` }, t('lim.introLink')), '.'),
    account, ...perShow);
}

// ---------- tab: Chống bot ----------

async function riskTab(ev: EventView): Promise<HTMLElement> {
  if (!ev.shows.length) return noShows(ev);
  const params = new URLSearchParams(location.hash.split('?')[1] ?? '');
  const showId = ev.shows.some((s) => s.id === params.get('show')) ? params.get('show')! : ev.shows[0]!.id;
  const status = (RISK_TABS as readonly string[]).includes(params.get('status') ?? '-') ? params.get('status')! : 'OPEN';
  const link = (show: string, st: string) => `#/events/${ev.id}?tab=risk&show=${show}&status=${st}`;
  const list = await attempt(() => riskFlagsView(api, { showId, status }, {
    onChange: () => { flash('ok', t('risk.updated')); void renderEvent(ev.id); },
    confirm: (m) => window.confirm(m),
    onError: (m) => flash('err', m),
  }));
  const pick = h('select', { 'aria-label': t('risk.pickShow'), onchange: (e: Event) => go(link((e.target as HTMLSelectElement).value, status)) },
    ...ev.shows.map((s) => h('option', { value: s.id, selected: s.id === showId }, `${s.name ?? t('common.showShort')} · ${formatVnTime(s.startsAt)}`)));
  return h('section', { 'aria-label': t('tab.risk') },
    h('p', { class: 'muted small' }, t('risk.intro')),
    h('div', { class: 'row' }, ev.shows.length > 1 ? pick : null,
      h('nav', { class: 'tabs', 'aria-label': t('common.filterByStatus') },
        ...RISK_TABS.map((v) => h('a', { href: link(showId, v), class: v === status ? 'active' : '', 'aria-current': v === status ? 'page' : null }, riskTabLabel(v))))),
    list);
}

/** Cover image: pick a file → upload to the store → processed → preview → saved on the event. */
/** "Chuẩn bị mở bán": what is done, what is left, each item linking to the step that fixes it. */
function readinessCard(ev: EventView): HTMLElement {
  const items = readiness(ev);
  const done = items.filter((i) => i.done).length;
  const all = done === items.length;
  const next = ev.status === 'DRAFT'
    ? (all ? t('ready.allDraft') : t('ready.missingDraft'))
    : t('ready.published');
  return h('section', { class: `card ready${all ? ' ready-all' : ''}`, 'aria-label': t('ready.title') },
    h('div', { class: 'ready-head' },
      h('h3', {}, t('ready.title')),
      h('span', { class: 'ready-count' }, t('ready.count', done, items.length))),
    h('div', { class: 'meter' }, (() => { const i = h('i', {}); i.style.width = `${Math.round((100 * done) / items.length)}%`; return i; })()),
    h('ul', { class: 'ready-list' }, ...items.map((i) => h('li', { 'data-ready': i.key, 'data-done': String(i.done) },
      h('span', { class: 'tick', 'aria-hidden': 'true' }, i.done ? '✓' : '○'),
      h('span', {}, h('strong', {}, i.label), i.done ? null : h('span', { class: 'muted small' }, ' — ', i.hint, ' ',
        h('a', { href: `#/events/${ev.id}?tab=${i.tab}` }, t('ready.doIt')))),
      h('span', { class: 'sr-only' }, i.done ? t('ready.done') : t('ready.notDone'))))),
    h('p', { class: 'small muted' }, next));
}

function coverCard(ev: EventView, reload: () => void): HTMLElement {
  const preview = ev.coverUrl
    ? h('img', { class: 'cover-preview', src: ev.coverUrl, srcset: ev.coverSrcset, sizes: '480px', alt: t('cover.current'), 'data-cover': '' })
    : h('div', { class: 'cover-preview cover-empty' }, t('cover.none'));
  const state = h('p', { class: 'muted small', role: 'status', 'aria-live': 'polite' }, t('cover.rules'));
  const input = h('input', { type: 'file', name: 'cover', accept: 'image/jpeg,image/png,image/webp', 'aria-label': t('cover.pick'),
    class: 'file-hidden', disabled: ev.status === 'CANCELLED' });
  input.addEventListener('change', async () => {
    const file = input.files?.[0];
    if (!file) return;
    if (file.size > MAX_COVER_BYTES) { flash('err', errorMessage(new ApiError(413, 'MEDIA_TOO_LARGE'))); return; }
    input.disabled = true;
    try {
      const media = await uploadCover(file, { api, onStage: (s) => {
        state.textContent = s === 'uploading' ? t('cover.uploading') : t('cover.processing');
      } });
      if (media.url) preview.replaceWith(h('img', { class: 'cover-preview', src: media.url, alt: t('cover.new') }));
      if (await attempt(() => api.call('PATCH', `/v1/admin/events/${ev.id}`, { coverMediaId: media.id }), t('cover.updated'))) reload();
    } catch (e) {
      flash('err', errorMessage(e));
      state.textContent = '';
    } finally {
      input.disabled = false;
    }
  });
  return h('section', { class: 'card cover-card', 'aria-label': t('cover.title') },
    h('h3', {}, t('cover.title')),
    h('div', { class: 'cover-row' }, preview, h('div', {},
      h('p', { class: 'small' }, t('cover.where')),
      h('label', { class: `button secondary file-button${ev.status === 'CANCELLED' ? ' disabled' : ''}` }, input,
        ev.coverUrl ? t('cover.change') : t('cover.choose')),
      state)));
}

function addShowForm(eventId: string, venues: Option[], reload: () => void): HTMLFormElement {
  // the seat map comes with the venue: pick it here, see it, and the show's seats are made from it at once
  const first = venues[0];
  const venue = h('select', { name: 'venueId', required: true },
    ...venues.map((o) => h('option', { value: o.id, selected: o.id === first?.id }, venueLabel(o))));
  const preview = h('div', { class: 'venue-preview', 'aria-live': 'polite' });
  const makeSeats = h('input', { type: 'checkbox', name: 'materialize', checked: true });
  const makeSeatsRow = h('label', { class: 'check' }, makeSeats, t('addShow.makeSeats'));
  let seq = 0;
  const showPreview = async () => {
    const v = venues.find((o) => o.id === venue.value);
    const mine = ++seq;
    makeSeatsRow.hidden = !hasSeatMap(v);
    if (!v) { preview.replaceChildren(); return; }
    if (!hasSeatMap(v)) {
      preview.replaceChildren(h('p', { class: 'muted small' }, t('addShow.noMap', v.name),
        h('a', { href: `#/venues/${v.id}` }, t('seats.uploadForVenue'))));
      return;
    }
    preview.replaceChildren(h('p', { class: 'muted small' }, t('addShow.loadingMap')));
    const map = await fetchSeatMap(api, v.id).catch(() => null);
    if (mine !== seq) return; // another venue was picked meanwhile
    preview.replaceChildren(
      h('p', { class: 'small' }, h('strong', {}, t('addShow.mapOf', v.name)), ` — ${seatMapSummary(v)}`,
        map ? ` (${map.sections.map((x) => `${x.code} ${x.name}`).join(', ')})` : ''),
      map ? seatMapPreview(map) : h('p', { class: 'muted small' }, t('addShow.mapUnreadable')));
  };
  venue.addEventListener('change', () => void showPreview());
  void showPreview();
  const form = h('form', { class: 'card', 'aria-label': t('addShow.title') },
    h('h3', {}, t('addShow.title')),
    h('div', { class: 'cols' },
      field(t('addShow.venue'), venue, t('addShow.venueHint')),
      field(t('addShow.name'), h('input', { name: 'name', maxlength: 200, placeholder: t('addShow.namePh') })),
      field(t('addShow.starts'), h('input', { name: 'startsAt', type: 'datetime-local', required: true })),
      field(t('addShow.ends'), h('input', { name: 'endsAt', type: 'datetime-local', required: true }))),
    preview,
    makeSeatsRow,
    h('p', { class: 'small' }, h('a', { href: '#/venues' }, t('addShow.venuesLink'))),
    h('button', { type: 'submit' }, t('addShow.submit')),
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
        ? (r.seats ? t('addShow.doneSeats', r.seats, r.zones ?? 0) : t('addShow.doneZones', r.zones ?? 0))
        : t('addShow.seatsFailed'));
    } else {
      flash('ok', t('addShow.done'));
    }
    reload();
  });
  return form;
}

/** "272 ghế (đang chặn tới khi gán loại vé)" / "12 khu đứng" / both, after materialize. */
function materializedText(r: { seats: number; zones?: number }): string {
  const parts = [r.seats ? t('mat.seats', r.seats) : '', r.zones ? t('mat.zones', r.zones) : ''].filter(Boolean);
  return parts.join(t('mat.and')) || t('mat.none');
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
    if (made && !confirm(t('sp.remakeConfirm'))) return;
    const r = await attempt(() => api.call<{ seats: number; zones?: number }>('POST', `/v1/admin/shows/${s.id}/seats/materialize`));
    if (r) { flash('ok', t('sp.made', materializedText(r))); reload(); }
  } }, made ? t('sp.remake') : t('sp.make'));
  const head = h('div', { class: 'row' },
    draft ? materialize : h('span', { class: 'muted small' }, t('sp.draftOnly')),
    h('a', { class: 'small', href: `#/venues/${s.venueId}` }, t('sp.venueMap', s.venueName)));
  if (!made) {
    return h('div', { class: 'seats-panel' }, h('h4', {}, t('sp.title')), head,
      h('p', { class: 'muted small' }, t('sp.noSeats')));
  }
  const seatSecs = s.sections.filter((x) => !x.zone);
  const zoneTT = (code: string) => s.ticketTypes.find((t) => t.zoneCode === code);
  const zoneText = (code: string) => { const tt = zoneTT(code); return tt ? `${tt.code} · ${formatVnd(tt.price)}` : t('sp.noTicketType'); };
  const boxes = seatSecs.map((sec) => h('input', { type: 'checkbox', name: 'section', value: sec.code,
    'aria-label': t('sp.pickSection', sec.code), checked: sec.assigned === 0 }));
  const box = (code: string) => boxes.find((b) => b.value === code);
  const map = drawable(s.sections, s.seatmapViewBox)
    ? sectionMap(s.sections, s.seatmapViewBox!, (c) => !!box(c)?.checked, (c) => { const b = box(c); if (b) { b.checked = !b.checked; map?.refresh(); } }, zoneText)
    : null;
  for (const b of boxes) b.addEventListener('change', () => map?.refresh());
  const left = seatSecs.reduce((n, x) => n + x.seats - x.assigned, 0);
  const ticketsLink = h('a', { href: `#/events/${s.eventId}?tab=tickets` }, t('tab.tickets'));
  const table = h('table', { class: 'grid sections' },
    h('thead', {}, h('tr', {}, ...['', t('col.section'), t('col.seats'), t('col.assigned'), t('col.ticketType')].map((x) => h('th', {}, x)))),
    h('tbody', {}, ...s.sections.map((sec) => sec.zone
      ? h('tr', { 'data-section': sec.code, 'data-zone': sec.code },
        h('td', {}),
        h('td', {}, swatch(sec.color), ` ${sec.code} · ${sec.name}`),
        h('td', {}, h('span', { class: 'zone-tag' }, t('sp.zoneTag'))),
        h('td', { class: 'muted' }, '—'),
        h('td', {}, zoneTT(sec.code) ? zoneText(sec.code) : h('span', { class: 'muted' }, t('sp.noTypeAddIn'), ticketsLink.cloneNode(true))))
      : h('tr', { 'data-section': sec.code },
        h('td', {}, box(sec.code)!),
        h('td', {}, swatch(sec.color), ` ${sec.code} · ${sec.name}`),
        h('td', {}, String(sec.seats)),
        h('td', {}, `${sec.assigned}/${sec.seats}`),
        h('td', {}, sec.ticketTypes.length ? sec.ticketTypes.join(', ') : h('span', { class: 'muted' }, t('sp.unassigned')))))));
  const ttSel = h('select', { name: 'ticketTypeId', 'aria-label': t('sp.seatedType') },
    ...seated.map((x) => h('option', { value: x.id }, `${x.code} · ${x.name}`)));
  const assign = h('form', { class: 'row assign-bar', 'aria-label': t('sp.assignLabel') },
    h('span', {}, t('sp.assignText')), ttSel, h('button', { type: 'submit', disabled: seated.length === 0 }, t('sp.assign')));
  assign.addEventListener('submit', async (e) => {
    e.preventDefault();
    const sectionCodes = boxes.filter((b) => b.checked).map((b) => b.value);
    if (!sectionCodes.length) { flash('err', t('sp.pickOne')); return; }
    const r = await attempt(() => api.call<{ updated: number; skipped: number }>('POST', `/v1/admin/shows/${s.id}/seats/assign`,
      { ticketTypeId: ttSel.value, sectionCodes }));
    if (r) {
      flash('ok', t('sp.assigned', r.updated, r.skipped));
      reload();
    }
  });
  const zonesNote = s.sections.some((x) => x.zone)
    ? h('p', { class: 'small muted' }, t('sp.zonesNote'), ticketsLink, '.')
    : null;
  return h('div', { class: 'seats-panel' },
    h('h4', {}, t('sp.title')),
    seatSecs.length ? h('p', { class: `small ${left ? 'warn' : 'muted'}` }, left ? t('sp.left', left) : t('sp.allPriced')) : null,
    zonesNote,
    map ? h('div', { class: 'section-map-wrap' }, map.el,
      h('div', { class: 'legend small muted' }, h('span', { class: 'lg lg-done' }), t('sp.lgDone'), h('span', { class: 'lg lg-none' }), t('sp.unassigned'),
        h('span', { class: 'lg lg-picked' }), t('sp.lgPicked'))) : null,
    head, table,
    !seatSecs.length ? null : seated.length ? assign : h('p', { class: 'muted small' }, t('sp.addSeatedFirst')));
}

function ticketRow(ev: EventView, tt: TicketType, reload: () => void, editable: boolean): HTMLTableRowElement {
  const price = h('input', { name: 'price', value: tt.price.toLocaleString(locale()), inputmode: 'numeric', size: 10, disabled: !editable, 'aria-label': t('tt.priceAria', tt.code) });
  price.addEventListener('input', () => { const p = parseVnd(price.value); price.value = p === null ? '' : p.toLocaleString(locale()); });
  const cap = h('input', { name: 'capacity', type: 'number', min: tt.held + tt.sold, value: tt.capacity ?? '', size: 6,
    disabled: !editable || tt.mode === 'SEATED', placeholder: tt.mode === 'SEATED' ? t('tt.bySeat') : null, 'aria-label': t('tt.capAria', tt.code) });
  const status = h('select', { name: 'status', disabled: !editable, 'aria-label': t('tt.statusAria', tt.code) },
    ...['ACTIVE', 'PAUSED', 'HIDDEN'].map((s) => h('option', { value: s, selected: s === tt.status }, statusLabel(s))));
  const save = async () => {
    const p = parseVnd(price.value);
    if (p === null) { flash('err', t('tt.badPrice')); return; }
    const body: Record<string, unknown> = { price: p, status: status.value };
    if (tt.mode === 'GA') body.capacity = Number(cap.value);
    if (await attempt(() => api.call('PATCH', `/v1/admin/ticket-types/${tt.id}`, body), t('tt.saved', tt.code))) reload();
  };
  const canDelete = editable && tt.held + tt.sold === 0 && (ev.status === 'DRAFT' || ev.status === 'PUBLISHED');
  return h('tr', { 'data-ticket-type': tt.code },
    h('td', {}, h('code', { class: 'tt-code' }, tt.code), h('div', { class: 'small muted' },
      tt.mode === 'SEATED' ? t('tt.seated') : tt.zoneCode ? h('span', { class: 'zone-tag', 'data-zone-code': tt.zoneCode }, t('tt.zone', tt.zoneCode)) : t('tt.ga'))),
    h('td', {}, tt.name, h('div', { class: 'muted small' }, t('tt.line', tt.minPerOrder, tt.maxPerOrder, formatVnTime(tt.saleStartsAt), formatVnTime(tt.saleEndsAt)))),
    h('td', {}, price, h('div', { class: 'muted small' }, formatVnd(tt.price))),
    h('td', {}, cap),
    h('td', { class: 'num' }, tt.held),
    h('td', { class: 'num' }, tt.sold),
    h('td', { class: 'num' }, tt.available ?? '—'),
    h('td', {}, status),
    h('td', { class: 'row' },
      editable ? h('button', { type: 'button', onclick: save }, t('common.save')) : null,
      canDelete ? h('button', { type: 'button', class: 'danger secondary', onclick: async () => {
        if (await attempt(() => api.call('DELETE', `/v1/admin/ticket-types/${tt.id}`), t('tt.deleted', tt.code))) reload();
      } }, t('common.delete')) : null),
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
  const name = h('input', { name: 'name', required: true, maxlength: 200, placeholder: t('att.namePh'), 'aria-label': t('att.nameAria') });
  const price = h('input', { name: 'price', required: true, inputmode: 'numeric', placeholder: '500.000', 'aria-label': t('att.priceAria') });
  const priceSay = h('span', { class: 'small muted', 'aria-live': 'polite' }, '');
  price.addEventListener('input', () => {
    const p = parseVnd(price.value);
    price.value = p === null ? '' : p.toLocaleString(locale());
    priceSay.textContent = p === null ? '' : formatVnd(p);
  });
  const cap = h('input', { name: 'capacity', type: 'number', min: 1, placeholder: '100', 'aria-label': t('att.capAria') });
  const kindGA = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'GA', checked: !hasSeats && !hasZones });
  const kindSeated = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'SEATED', checked: hasSeats && !hasZones, disabled: !hasSeats });
  const kindZone = h('input', { type: 'radio', name: `kind-${s.id}`, value: 'ZONE', checked: hasZones, disabled: !hasZones });
  const zone = h('select', { name: 'zoneCode', 'aria-label': t('att.zoneAria') },
    ...freeZones.map((z) => h('option', { value: z.code }, `${z.code} · ${z.name}`)));
  const zoneField = field(t('att.zone'), zone, t('att.zoneHint'));
  const capField = field(t('att.qty'), cap);
  const code = h('input', { name: 'code', maxlength: 20, placeholder: t('att.codePh'), 'aria-label': t('att.codeAria') });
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
  const maxPer = h('input', { name: 'maxPerOrder', type: 'number', min: 1, max: 50, value: 10, 'aria-label': t('att.maxPerOrder') });
  const saleStarts = h('input', { name: 'saleStartsAt', type: 'datetime-local', value: toVnInput(new Date().toISOString()), 'aria-label': t('att.saleStart') });
  const saleEnds = h('input', { name: 'saleEndsAt', type: 'datetime-local', value: toVnInput(s.startsAt), 'aria-label': t('att.saleEnd') });
  const form = h('form', { class: 'add-tt', 'aria-label': t('att.title') },
    h('h4', {}, t('att.title')),
    h('div', { class: 'cols' },
      field(t('att.name'), name),
      h('div', {}, field(t('att.price'), price), priceSay)),
    h('fieldset', { class: 'kinds' },
      h('legend', {}, t('att.how')),
      h('label', { class: 'kind' }, kindGA, h('span', {}, h('strong', {}, t('att.gaTitle')), h('small', {}, t('att.gaHint')))),
      h('label', { class: `kind${hasSeats ? '' : ' disabled'}` }, kindSeated, h('span', {}, h('strong', {}, t('att.seatedTitle')),
        h('small', {}, hasSeats ? t('att.seatedHint') : t('att.seatedNeed')))),
      h('label', { class: `kind${hasZones ? '' : ' disabled'}` }, kindZone, h('span', {}, h('strong', {}, t('att.zoneTitle')),
        h('small', {}, hasZones ? t('att.zoneHintOn')
          : s.sections.some((x) => x.zone) ? t('att.zoneAllTaken') : t('att.zoneNeed'))))),
    zoneField,
    capField,
    h('details', { class: 'more' },
      h('summary', {}, t('att.more')),
      h('div', { class: 'cols' },
        field(t('att.code'), code, t('att.codeHint')),
        field(t('att.maxPerOrder'), maxPer),
        field(t('att.saleStartVn'), saleStarts),
        field(t('att.saleEndVn'), saleEnds))),
    h('button', { type: 'submit' }, t('att.title')));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const p = parseVnd(price.value);
    if (p === null) { flash('err', t('att.needPrice')); return; }
    const c = (code.value.trim() || codeFromName(name.value)).toUpperCase();
    if (!c) { flash('err', t('att.needName')); return; }
    const mode = kindSeated.checked ? 'SEATED' : 'GA';
    const body: Record<string, unknown> = {
      code: c, name: name.value.trim(), price: p, mode,
      maxPerOrder: Number(maxPer.value), saleStartsAt: fromVnInput(saleStarts.value), saleEndsAt: fromVnInput(saleEnds.value),
    };
    if (kindZone.checked) {
      if (!zone.value) { flash('err', t('att.needZone')); return; }
      body.zoneCode = zone.value;
    }
    if (mode === 'GA') {
      if (!(Number(cap.value) > 0)) { flash('err', t('att.needQty')); return; }
      body.capacity = Number(cap.value);
    }
    const ok = mode === 'SEATED' ? t('att.addedSeated', c, formatVnd(p))
      : kindZone.checked ? t('att.addedZone', c, zone.value) : t('att.added', c);
    if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/ticket-types`, body), ok)) reload();
  });
  return form;
}

// ---------- venues & seat maps ----------

async function renderVenues(): Promise<void> {
  const opts = await loadOptions();
  const create = h('form', { class: 'card', 'aria-label': t('venues.add') },
    h('h3', {}, t('venues.add')),
    h('div', { class: 'cols' },
      field(t('venues.name'), h('input', { name: 'name', required: true, maxlength: 200, placeholder: t('venues.namePh') })),
      field(t('venues.province'), h('select', { name: 'provinceCode', required: true },
        ...PROVINCES.map(([c, n]) => h('option', { value: c }, n))))),
    h('button', { type: 'submit' }, t('venues.add')));
  const venueId = new CreateId(); // a retried submit sends the same id: the server answers the venue it made
  create.addEventListener('submit', async (e) => {
    e.preventDefault();
    const v = await attempt(() => venueId.run((id) => api.call<{ id: string }>('POST', '/v1/admin/venues',
      { id, name: val(create, 'name'), provinceCode: val(create, 'provinceCode') })), t('venues.added'));
    if (v) go(`#/venues/${v.id}`);
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, t('venues.title'))),
    h('div', { class: 'event-list' }, ...(opts.venues.length ? opts.venues.map((v) => h('article', { class: 'event-row', 'data-venue': v.id },
      h('div', { class: 'event-main' }, h('a', { href: `#/venues/${v.id}`, class: 'event-title' }, v.name),
        h('div', { class: 'muted small' }, `${provinceName(v.provinceCode)} · ${seatMapSummary(v)}`)),
      h('a', { class: 'button secondary', href: `#/venues/${v.id}` }, hasSeatMap(v) ? t('venues.viewMap') : t('venues.uploadMap')))) : [h('p', { class: 'empty' }, t('venues.empty'))])),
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
    ? h('section', { class: 'card', 'aria-label': t('venue.current') },
      h('div', { class: 'show-head' },
        h('div', {}, h('h3', {}, t('venue.current')), h('div', { class: 'muted small' }, countsText({ sections: map.sections.length, seats, zones }))),
        downloadLink(map, `so-do-ghe-${id.slice(0, 8)}.json`)),
      seatMapPreview(map))
    : h('p', { class: 'empty' }, t('venue.noMap'));
  const upload = seatMapUploader(api, id, () => { flash('ok', t('venue.replaced')); void renderVenue(id); });
  shell(
    h('p', {}, h('a', { href: '#/venues' }, t('venue.back'))),
    h('div', { class: 'page-head' }, h('h1', {}, venue?.name ?? t('venue.default'))),
    current,
    upload.el,
  );
}

// ---------- checkout anti-bot flags ----------

const RISK_TABS = ['OPEN', 'DISMISSED', 'ACTIONED', ''] as const;
const riskTabLabel = (v: string) => (v ? flagStatusLabel(v) : t('common.all'));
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
    onChange: () => { flash('ok', t('risk.updated')); void renderRisk(); },
    confirm: (m) => window.confirm(m),
    onError: (m) => flash('err', m),
  }));
  const showInput = h('input', { name: 'showId', value: filter.showId, placeholder: t('riskPage.showPh'),
    'aria-label': t('riskPage.showAria'), spellcheck: 'false' });
  const form = h('form', { class: 'row' }, showInput, h('button', { type: 'submit', class: 'secondary' }, t('common.filter')));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = showInput.value.trim().toLowerCase();
    if (v && !UUID_RE.test(v)) {
      flash('err', t('riskPage.badShow'));
      return;
    }
    go(link(status, v));
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, t('riskPage.title')), form),
    h('nav', { class: 'tabs', 'aria-label': t('common.filterByStatus') },
      ...RISK_TABS.map((v) => h('a', { href: link(v, filter.showId), class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, riskTabLabel(v)))),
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
    h('div', { class: 'page-head' }, h('h1', {}, t('salesPage.title'))),
    h('p', { class: 'muted small' }, t('salesPage.lead')),
    form, view.el,
  );
}

// ---------- event trace ----------

function renderTrace(): void {
  const filter = traceFilterFromParams(new URLSearchParams(location.hash.split('?')[1] ?? ''));
  const view = traceView(api, filter, { onUnauthenticated: () => { api.setStaff(null); go('#/login'); } });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, t('common.trace'))),
    h('p', { class: 'muted small' }, t('tracePage.lead')),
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
  const orderInput = h('input', { name: 'orderId', value: orderId, placeholder: t('emailsPage.orderPh'), 'aria-label': t('emailsPage.orderAria'), spellcheck: 'false' });
  const form = h('form', { class: 'row' }, orderInput, h('button', { type: 'submit', class: 'secondary' }, t('common.search')));
  form.addEventListener('submit', (ev) => {
    ev.preventDefault();
    const v = orderInput.value.trim().toLowerCase();
    if (v && !UUID_RE.test(v)) {
      flash('err', t('emailsPage.badOrder'));
      return;
    }
    go(link(status, v, eventId));
  });
  shell(
    h('div', { class: 'page-head' }, h('h1', {}, t('emailsPage.title')), form),
    eventId ? h('p', { class: 'muted small' }, t('emailsPage.onlyEvent', eventId.slice(0, 8)), h('a', { href: link(status, orderId, '') }, t('emailsPage.dropEvent'))) : null,
    h('nav', { class: 'tabs', 'aria-label': t('common.filterByStatus') },
      ...emailFilters().map(([v, label]) => h('a', { href: link(v, orderId, eventId), class: v === status ? 'active' : '',
        'aria-current': v === status ? 'page' : null }, label))),
    table,
  );
}

async function renderEmail(id: string): Promise<void> {
  const view = await attempt(() => emailDetailView(api, id, {
    onResent: () => { flash('ok', t('emailsPage.resent')); void renderEmail(id); },
    onError: (m) => flash('err', m),
  }));
  shell(
    h('p', { class: 'small' }, h('a', { href: '#/emails' }, t('emailsPage.back'))),
    view,
  );
}

// ---------- router ----------

async function route(): Promise<void> {
  life.begin();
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
// switching VI / EN re-renders the current view in place (same hash, no reload; unsaved form input is dropped)
onLangChange((l) => void route().then(() => focusLang(l)));
applyDocumentLang();
void route();
