// /events: "Sự kiện hot" and "Sắp diễn ra" rails (event-picks.ts), then every event on sale drawn as a ticket.
// One catalog read (GET /v1/events: PUBLISHED, ON_SALE, SOLD_OUT); the full list keeps only ON_SALE, in the
// api's order. The waiting room's status (GET /wr/v1/status, CDN-cached) adds "Sắp hết vé" when it lists the
// event as LOW; when it cannot be read the rails are built without it.
import { availabilityMap, hot, upcoming, type Availability, type HotReason, type ListedEvent } from './event-picks.js';
import { formatDateTime, formatPrice, stubDate } from './format.js';
import { errorMessage } from './i18n.js';
import { mascotEl } from './mascot.js';
import { $, el, shell } from './shell.js';

interface EventSummary extends ListedEvent {
  summary: string;
  organizerName: string;
  provinceCode: string | null;
  coverUrl: string | null;
  coverSrcset: string | null;
}

const { t, api } = shell('events', 'Sự kiện');
document.title = `${t.events.title} — DTicket`;
$('title').textContent = t.events.title;
$('lead').textContent = t.events.lead;
const status = $('status');
const list = $('list');
const state = $('state');
status.textContent = t.loading;

function card(e: EventSummary): HTMLLIElement {
  const d = e.firstShowAt ? stubDate(e.firstShowAt, t.lang) : null;
  const boardSide = el('div', { class: 'board', 'aria-hidden': 'true' },
    el('span', { class: 'month', text: d ? d.weekday : '' }),
    el('span', { class: 'day led', text: d ? d.day : '—' }),
    el('span', { class: 'month', text: d ? d.month : '' }));
  const foot = el('div', { class: 'foot' },
    el('span', { class: 'price', text: e.minPrice !== null ? t.events.from(formatPrice(e.minPrice, t.lang)) : '' }),
    el('span', { class: 'badge', text: t.events.onSale }));
  const cover = e.coverUrl
    ? el('img', { class: 'card-cover', src: e.coverUrl, srcset: e.coverSrcset ?? undefined, sizes: '(min-width: 40rem) 480px, 100vw',
      alt: '', loading: 'lazy', width: '480', height: '270' })
    : null;
  const stub = el('div', { class: 'stub' },
    ...(cover ? [cover] : []),
    el('h2', { text: e.title }),
    el('p', { class: 'meta', text: [e.firstShowAt ? formatDateTime(e.firstShowAt, t.lang) : '', e.organizerName].filter(Boolean).join(' · ') }),
    el('p', { class: 'meta', text: e.summary }),
    foot);
  const a = el('a', { class: 'event-card', href: `/events/${e.slug}`, 'data-slug': e.slug }, boardSide, stub);
  return el('li', {}, a);
}

/** A compact card for the rails: cover, title, date, price and one badge. */
function mini(e: EventSummary, badge: { text: string; cls: string } | null): HTMLLIElement {
  const cover = e.coverUrl
    ? el('img', { class: 'card-cover', src: e.coverUrl, srcset: e.coverSrcset ?? undefined, sizes: '(min-width: 64rem) 300px, 78vw',
      alt: '', loading: 'lazy', width: '480', height: '270' })
    : el('div', { class: 'cover-ph', 'aria-hidden': 'true' });
  const foot = el('div', { class: 'foot' },
    el('span', { class: 'price', text: e.minPrice !== null ? t.events.from(formatPrice(e.minPrice, t.lang)) : '' }),
    ...(badge ? [el('span', { class: `badge ${badge.cls}`, text: badge.text })] : []));
  return el('li', {}, el('a', { class: 'mini', href: `/events/${e.slug}`, 'data-slug': e.slug },
    cover,
    el('h3', { text: e.title }),
    el('p', { class: 'meta', text: e.firstShowAt ? formatDateTime(e.firstShowAt, t.lang) : '' }),
    foot));
}

const HOT_BADGE: Record<HotReason, () => { text: string; cls: string }> = {
  low: () => ({ text: t.events.badge.low, cls: 'hot' }),
  new: () => ({ text: t.events.badge.new, cls: 'hot' }),
  soon: () => ({ text: t.events.badge.soon, cls: 'soon' }),
};

function statusBadge(e: EventSummary): { text: string; cls: string } | null {
  if (e.status === 'SOLD_OUT') return { text: t.events.badge.soldOut, cls: 'out' };
  if (e.status === 'PUBLISHED') return { text: t.events.badge.notOnSale, cls: 'soon' };
  return null;
}

function rail(sec: string, ul: string, lead: string, leadText: string, items: HTMLLIElement[]): void {
  $(ul).replaceChildren(...items);
  $(lead).textContent = leadText;
  $(sec).hidden = items.length === 0;
}

function friendly(text: string, pose: 'confused' | 'sleepy', isError: boolean): void {
  status.textContent = text;
  status.className = isError ? 'error' : 'muted';
  status.hidden = false;
  state.replaceChildren(mascotEl(document, pose), status);
  state.hidden = false;
}

async function wrAvailability(): Promise<Map<string, Availability>> {
  try {
    const r = await api.call<{ events?: unknown }>('GET', '/wr/v1/status');
    return availabilityMap(r.data?.events);
  } catch {
    return new Map();
  }
}

async function load(): Promise<void> {
  const avail = wrAvailability();
  try {
    const r = await api.call<{ items: EventSummary[] }>('GET', '/v1/events');
    const all = r.data.items ?? [];
    const onSale = all.filter((e) => e.status === 'ON_SALE');
    list.replaceChildren(...onSale.map(card));
    const now = Date.now();
    const picks = hot(all, await avail, now);
    rail('hot-sec', 'hot', 'hot-lead', t.events.hotLead, picks.map((p) => mini(p.event as EventSummary, HOT_BADGE[p.reason]())));
    const soon = upcoming(all, now, undefined, undefined, new Set(picks.map((p) => p.event.slug))) as EventSummary[];
    rail('soon-sec', 'soon', 'soon-lead', t.events.upcomingLead, soon.map((e) => mini(e, statusBadge(e))));
    const all_h = $('all-h');
    all_h.textContent = t.events.allTitle;
    all_h.hidden = onSale.length === 0 || (picks.length === 0 && soon.length === 0);
    if (onSale.length === 0) friendly(t.events.empty, 'sleepy', false);
    else {
      status.textContent = '';
      status.hidden = true;
    }
  } catch (e) {
    friendly(errorMessage(t, e), 'confused', true);
  }
}

$('hot-h').textContent = t.events.hotTitle;
$('soon-h').textContent = t.events.upcomingTitle;
void load();
