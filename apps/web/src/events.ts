// /events: events on sale (GET /v1/events?status=on_sale), each drawn as a ticket.
import { formatDateTime, formatPrice, stubDate } from './format.js';
import { errorMessage } from './i18n.js';
import { $, el, shell } from './shell.js';

interface EventSummary {
  slug: string;
  title: string;
  summary: string;
  organizerName: string;
  saleOpensAt: string | null;
  firstShowAt: string | null;
  provinceCode: string | null;
  status: string;
  minPrice: number | null;
  coverUrl: string | null;
  coverSrcset: string | null;
}

const { t, api } = shell('events', 'Sự kiện');
document.title = `${t.events.title} — DTicket`;
$('title').textContent = t.events.title;
$('lead').textContent = t.events.lead;
const status = $('status');
const list = $('list');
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

async function load(): Promise<void> {
  try {
    const r = await api.call<{ items: EventSummary[] }>('GET', '/v1/events?status=on_sale');
    const items = r.data.items ?? [];
    list.replaceChildren(...items.map(card));
    status.textContent = items.length ? '' : t.events.empty;
    status.hidden = items.length > 0;
  } catch (e) {
    status.textContent = errorMessage(t, e);
    status.className = 'error empty';
  }
}

void load();
