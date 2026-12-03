// /events/{slug}: event detail, shows with ticket types, "Mua vé" → /waiting?return=/checkout/{slug}.
import { ApiError } from './api.js';
import { formatDateTime, formatPrice } from './format.js';
import { errorMessage } from './i18n.js';
import { loginUrl, movedEventPath, slugFrom, waitingUrl } from './nav.js';
import { sanitizeHtml } from './sanitize.js';
import { mascotEl } from './mascot.js';
import { $, el, shell } from './shell.js';

interface TicketType { id: string; code: string; mode: string; onSale: boolean; name: string; price: number; available: number | null }
interface Show { id: string; name: string | null; startsAt: string; venueName: string; ticketTypes: TicketType[] }
interface EventDetail {
  id?: string;
  slug: string; title: string; summary: string; organizerName: string; saleOpensAt: string | null;
  coverUrl: string | null; coverSrcset: string | null;
  firstShowAt: string | null; status: string; minPrice: number | null; descriptionHtml: string; tags: string[];
  ageMin: number | null; shows: Show[];
}

const { t, api, signedIn } = shell('event', 'Sự kiện');
$('back').textContent = t.event.back;
$('shows-h').textContent = t.event.shows;
$('about-h').textContent = t.event.about;
const main = $('main');
const slug = slugFrom(location.pathname, '/events/');
// ?expired=1: the checkout sent the buyer back here when the time to buy ran out; say so once, never rejoin the
// queue by itself (the buyer presses "Mua vé" to queue again). The flag leaves the URL so a reload is clean.
const lapsed = new URLSearchParams(location.search).get('expired') === '1';
if (lapsed) {
  const u = new URL(location.href);
  u.searchParams.delete('expired');
  history.replaceState(history.state, '', u.pathname + u.search + u.hash);
}

function notFound(): void {
  document.title = `${t.event.notFound} — DTicket`;
  $('title').textContent = t.event.notFound;
  const err = $('error');
  err.className = 'lead';
  err.replaceChildren(t.event.notFoundLead, ' ', el('a', { href: '/events', text: t.event.seeOthers }));
  err.hidden = false;
  err.before(mascotEl(document, 'confused', 'result-mascot'));
  main.setAttribute('aria-busy', 'false');
}

function show(s: Show, eventSoldOut: boolean): HTMLElement {
  const head = el('div', { class: 'show-head' },
    el('span', { class: 'show-when', text: formatDateTime(s.startsAt, t.lang) }),
    el('span', { class: 'muted', text: [s.name, s.venueName].filter(Boolean).join(' · ') }));
  const rows = s.ticketTypes.map((tt) => {
    const out = tt.available === 0 || eventSoldOut; // SOLD_OUT (staff stopped the sale): every type reads "Hết vé"
    // GA: how many are left (the counters the checkout gives back on cancel / expiry); seated: just "Còn vé"
    const badge = out ? t.event.soldOut : tt.available !== null ? t.event.left(tt.available) : t.event.available;
    return el('li', { 'data-code': tt.code, 'data-mode': tt.mode, ...(tt.available !== null ? { 'data-available': String(tt.available) } : {}) },
      el('span', { text: tt.name }),
      el('span', { class: out ? 'badge soldout' : 'badge', text: badge }),
      el('span', { class: 'price', text: formatPrice(tt.price, t.lang) }));
  });
  return el('div', { class: 'show', 'data-show': s.id }, head, el('ul', { class: 'tt', 'aria-label': t.event.tickets }, ...rows));
}

function render(e: EventDetail): void {
  document.title = `${e.title} — DTicket`;
  const cover = $('cover') as HTMLImageElement;
  if (e.coverUrl) {
    if (e.coverSrcset) {
      cover.srcset = e.coverSrcset;
      cover.sizes = '(min-width: 60rem) 960px, 100vw';
    }
    cover.src = e.coverUrl;
    cover.alt = e.title;
    cover.hidden = false;
  }
  $('eyebrow').textContent = e.tags[0] ?? e.organizerName;
  $('title').textContent = e.title;
  const facts: string[] = [];
  if (e.firstShowAt) facts.push(`📅 ${formatDateTime(e.firstShowAt, t.lang)}`);
  if (e.shows[0]) facts.push(`📍 ${e.shows[0].venueName}`);
  facts.push(t.event.by(e.organizerName));
  if (e.ageMin) facts.push(`${e.ageMin}+`);
  $('facts').replaceChildren(...facts.map((f) => el('li', { text: f })));

  const shows = $('shows');
  shows.replaceChildren(...e.shows.map((s) => show(s, e.status === 'SOLD_OUT')));
  $('shows-sec').hidden = e.shows.length === 0;

  const about = $('about');
  const desc = e.descriptionHtml?.trim() ? sanitizeHtml(e.descriptionHtml, document) : el('p', { text: e.summary });
  about.replaceChildren(desc);
  $('about-sec').hidden = !about.textContent?.trim();

  const buy = $('buy') as HTMLAnchorElement;
  buy.textContent = t.event.buy;
  $('from-lbl').textContent = e.minPrice !== null ? t.event.from('').trim() : '';
  $('from').textContent = e.minPrice !== null ? formatPrice(e.minPrice, t.lang) : '';
  const note = $('buy-note');
  if (e.status === 'ON_SALE') {
    // buying needs an account (02 D11): a signed-out buyer signs in (or signs up) first, then goes on
    const toBuy = (ok: boolean) => {
      buy.href = ok ? waitingUrl(e.slug, e.id) : loginUrl(waitingUrl(e.slug, e.id));
      buy.textContent = ok ? t.event.buy : t.event.buyLogin;
      note.textContent = lapsed ? t.event.lapsed : ok ? t.event.queueNote : t.event.loginNote;
    };
    toBuy(!!api.token());
    buy.removeAttribute('aria-disabled');
    void signedIn.then(toBuy);
  } else {
    buy.removeAttribute('href');
    buy.setAttribute('aria-disabled', 'true');
    buy.textContent = e.status === 'SOLD_OUT' ? t.event.soldOutAll : t.event.notOnSale;
    note.textContent = e.saleOpensAt && e.status !== 'SOLD_OUT' ? t.event.opensAt(formatDateTime(e.saleOpensAt, t.lang)) : '';
  }
  $('buybar').hidden = false;
  document.body.classList.add('has-buybar');
  main.setAttribute('aria-busy', 'false');
}

async function load(): Promise<void> {
  if (!slug) return notFound();
  try {
    const r = await api.call<EventDetail>('GET', `/v1/events/${slug}`);
    // an old link: the api answered 301 to the current slug and fetch followed it; show the new URL
    const moved = movedEventPath(slug, r.data.slug, location.search, location.hash);
    if (moved) history.replaceState(history.state, '', moved);
    render(r.data);
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return notFound();
    document.title = `${t.event.loadFailed} — DTicket`;
    $('title').textContent = t.event.loadFailed;
    const err = $('error');
    err.textContent = errorMessage(t, e);
    err.hidden = false;
    main.setAttribute('aria-busy', 'false');
  }
}

void load();
