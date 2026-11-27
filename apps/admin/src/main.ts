// dticket backoffice: event management (spec 01 §1.3, §5.3; spec 04 §5). Hash routes:
//   #/login            staff sign-in (dev: a staff UUID sent as X-Dev-Staff)
//   #/events           list, filter by status
//   #/events/new       create (DRAFT)
//   #/events/{id}      edit content (link / slug with a 301 from the old one once published, cover image), shows,
//                      ticket types (GA / SEATED), seats of a show; publish / open the sale / cancel
//   #/venues           venues; #/venues/{id}: upload / download the seat map (JSON), preview
//   #/risk             checkout anti-bot flags (07 §8.1): score per customer, dismiss / block the customer
import './style.css';
import { AdminApi, ApiError } from './api.js';
import { downloadLink, fetchSeatMap, seatMapPreview, seatMapUploader } from './seatmap.js';
import { field, h, slugify, val } from './dom.js';
import { MAX_COVER_BYTES, uploadCover, validSlug } from './media.js';
import { riskFlagsView } from './risk.js';
import { PROVINCES, hasSeatMap, provinceName, seatMapSummary, venueLabel, type VenueOption } from './venues.js';
import { errorMessage, formatVnTime, formatVnd, fromVnInput, parseVnd, statusLabel, toVnInput } from './format.js';

type Option = VenueOption;
interface ShowSection { code: string; name: string; color: string | null; seats: number; assigned: number; ticketTypes: string[] }
interface TicketType {
  id: string; code: string; name: string; price: number; mode: 'GA' | 'SEATED'; capacity: number | null; held: number; sold: number;
  available: number | null; minPerOrder: number; maxPerOrder: number; saleStartsAt: string; saleEndsAt: string; status: string;
}
interface Show {
  id: string; venueId: string; venueName: string; name: string | null; startsAt: string; endsAt: string; status: string;
  rescheduledFrom: string | null; ticketTypes: TicketType[]; sections: ShowSection[];
}
interface EventView {
  id: string; slug: string; title: string; summary: string; descriptionHtml: string; categoryId: string; organizerName: string;
  status: string; isListed: boolean; saleOpensAt: string | null; firstShowAt: string | null; holdTtlSeconds: number;
  maxTicketsPerCustomerPerShow: number; cancelReason: string | null; shows: Show[];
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

function shell(...content: (Node | null)[]): void {
  const box = h('div', { id: 'flash' });
  paintFlash(box);
  flashMsg = null;
  const here = location.hash.split('?')[0] ?? '';
  app.replaceChildren(
    h('div', { class: 'layout' },
      h('aside', { class: 'side' },
        h('a', { href: '#/events', class: 'brand' }, 'dticket', h('span', {}, 'Ban tổ chức')),
        h('a', { href: '#/events/new', class: 'button create' }, '+ Tạo sự kiện'),
        h('nav', {},
          h('a', { href: '#/events', class: here === '#/events' || here.startsWith('#/events/') && here !== '#/events/new' ? 'active' : '' }, 'Sự kiện của tôi'),
          h('a', { href: '#/venues', class: here.startsWith('#/venues') ? 'active' : '' }, 'Địa điểm & sơ đồ ghế'),
          h('a', { href: '#/risk', class: here.startsWith('#/risk') ? 'active' : '' }, 'Cờ chống bot')),
        h('div', { class: 'who' },
          h('span', { class: 'small muted' }, 'Nhân viên'),
          h('code', {}, api.staff() ?? ''),
          h('button', { type: 'button', class: 'link', onclick: () => { api.setStaff(null); go('#/login'); } }, 'Đăng xuất'))),
      h('main', {}, box, ...content.filter((c): c is Node => c !== null))),
  );
}

/** Runs a write, shows its error, returns null on failure. */
async function attempt<T>(fn: () => Promise<T>, ok?: string): Promise<T | null> {
  try {
    const v = await fn();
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

// ---------- edit ----------

async function renderEvent(id: string): Promise<void> {
  const [ev, opts] = await Promise.all([attempt(() => api.call<EventView>('GET', `/v1/admin/events/${id}`)), loadOptions()]);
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
  if (ev.status !== 'DRAFT') actions.append(h('a', { class: 'button secondary', href: `/events/${ev.slug}`, target: '_blank', rel: 'noopener' }, 'Xem trang công khai'));
  if (!final) {
    const reason = h('input', { name: 'cancelReason', placeholder: 'Lý do huỷ', maxlength: 500 });
    const cancelBox = h('div', { class: 'row danger-zone', hidden: true }, reason,
      h('button', { type: 'button', class: 'danger', onclick: async () => {
        if (!reason.value.trim()) { flash('err', 'Nhập lý do huỷ.'); return; }
        if (await attempt(() => api.call('POST', `/v1/admin/events/${id}/cancel`, { reason: reason.value.trim() }), 'Đã huỷ sự kiện.')) reload();
      } }, 'Xác nhận huỷ'));
    actions.append(h('button', { type: 'button', class: 'danger secondary', onclick: () => { cancelBox.hidden = !cancelBox.hidden; } }, 'Huỷ sự kiện…'), cancelBox);
  }

  // step 1: content; step 3: settings. Each form saves only its own fields.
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
    final ? null : h('button', { type: 'submit' }, 'Lưu thông tin'),
  );
  info.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = { title: val(info, 'title'), summary: val(info, 'summary'), descriptionHtml: val(info, 'descriptionHtml') };
    if (ev.status !== 'ENDED') Object.assign(body, { categoryId: val(info, 'categoryId'), organizerName: val(info, 'organizerName') });
    const newSlug = val(info, 'slug');
    if (!final && newSlug !== ev.slug) {
      if (!validSlug(newSlug)) { flash('err', 'Đường dẫn chỉ gồm chữ thường không dấu, số và dấu gạch giữa các từ.'); return; }
      if (ev.status !== 'DRAFT' && !confirm(`Đổi link thành /events/${newSlug}? Link cũ /events/${ev.slug} sẽ tự chuyển sang link mới.`)) return;
      body.slug = newSlug;
    }
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${id}`, body), 'Đã lưu.')) reload();
  });
  const settings = h('form', { class: 'card', 'aria-label': 'Cài đặt sự kiện' },
    h('div', { class: 'cols' },
      field('Giờ mở bán (giờ VN)', h('input', { name: 'saleOpensAt', type: 'datetime-local', value: toVnInput(ev.saleOpensAt) })),
      field('Giữ chỗ khi thanh toán (giây)', h('input', { name: 'holdTtlSeconds', type: 'number', min: 120, max: 1800, value: ev.holdTtlSeconds })),
      field('Tối đa vé / khách / suất', h('input', { name: 'maxPerShow', type: 'number', min: 1, max: 100, value: ev.maxTicketsPerCustomerPerShow }))),
    h('label', { class: 'check' }, h('input', { name: 'isListed', type: 'checkbox', checked: ev.isListed }), ' Hiện trong danh sách công khai'),
    final ? null : h('button', { type: 'submit' }, 'Lưu cài đặt'),
  );
  settings.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body = {
      saleOpensAt: fromVnInput(val(settings, 'saleOpensAt')), holdTtlSeconds: Number(val(settings, 'holdTtlSeconds')),
      maxTicketsPerCustomerPerShow: Number(val(settings, 'maxPerShow')),
      isListed: settings.querySelector<HTMLInputElement>('[name="isListed"]')!.checked,
    };
    if (await attempt(() => api.call('PATCH', `/v1/admin/events/${id}`, body), 'Đã lưu cài đặt.')) reload();
  });

  const shows = ev.shows.map((s) => showCard(ev, s, reload, final));
  const addShow = final ? null : addShowForm(id, opts.venues, reload);
  const tab = new URLSearchParams(location.hash.split('?')[1] ?? '').get('tab') ?? 'info';
  const steps: [string, string][] = [['info', '1. Thông tin sự kiện'], ['tickets', '2. Thời gian & Loại vé'], ['settings', '3. Cài đặt']];
  const body = tab === 'tickets'
    ? h('section', { 'aria-label': 'Suất diễn' }, ...(shows.length ? shows : [h('p', { class: 'empty' }, 'Chưa có suất diễn.')]), addShow)
    : tab === 'settings' ? settings : h('div', {}, coverCard(ev, reload), info);

  shell(
    h('p', {}, h('a', { href: '#/events' }, '← Sự kiện của tôi')),
    h('div', { class: 'page-head' }, h('h1', {}, ev.title, ' ', badge(ev.status)), actions),
    ev.cancelReason ? h('p', { class: 'flash flash-err' }, `Lý do huỷ: ${ev.cancelReason}`) : null,
    h('nav', { class: 'tabs steps', 'aria-label': 'Các bước' },
      ...steps.map(([v, label]) => h('a', { href: `#/events/${id}?tab=${v}`, class: v === tab ? 'active' : '',
        'aria-current': v === tab ? 'page' : null }, label))),
    body,
  );
}

/** Cover image: pick a file → upload to the store → processed → preview → saved on the event. */
function coverCard(ev: EventView, reload: () => void): HTMLElement {
  const preview = ev.coverUrl
    ? h('img', { class: 'cover-preview', src: ev.coverUrl, srcset: ev.coverSrcset, sizes: '480px', alt: 'Ảnh bìa hiện tại', 'data-cover': '' })
    : h('div', { class: 'cover-preview cover-empty' }, 'Chưa có ảnh bìa');
  const state = h('p', { class: 'muted small', role: 'status', 'aria-live': 'polite' },
    'JPEG, PNG hoặc WebP, tối đa 10 MB, tối thiểu 320×180 (khuyên dùng 1600×900).');
  const input = h('input', { type: 'file', name: 'cover', accept: 'image/jpeg,image/png,image/webp', 'aria-label': 'Chọn ảnh bìa',
    disabled: ev.status === 'CANCELLED' });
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
    h('div', { class: 'cover-row' }, preview, h('div', {}, field('Ảnh bìa (hiện ở trang sự kiện và danh sách)', input), state)));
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
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = {
      venueId: venue.value, startsAt: fromVnInput(val(form, 'startsAt')), endsAt: fromVnInput(val(form, 'endsAt')),
    };
    if (val(form, 'name')) body.name = val(form, 'name');
    const show = await attempt(() => api.call<{ id: string }>('POST', `/v1/admin/events/${eventId}/shows`, body));
    if (!show) return;
    const v = venues.find((o) => o.id === venue.value);
    if (hasSeatMap(v) && makeSeats.checked) {
      const r = await attempt(() => api.call<{ seats: number }>('POST', `/v1/admin/shows/${show.id}/seats/materialize`));
      flash(r ? 'ok' : 'err', r
        ? `Đã thêm suất và tạo ${r.seats} ghế từ sơ đồ. Thêm loại vé "Chọn ghế" rồi gán cho các khu.`
        : 'Đã thêm suất, nhưng chưa tạo được ghế: bấm "Tạo ghế cho suất" để thử lại.');
    } else {
      flash('ok', 'Đã thêm suất diễn.');
    }
    reload();
  });
  return form;
}

function showCard(ev: EventView, s: Show, reload: () => void, final: boolean): HTMLElement {
  const editable = !final && s.status === 'SCHEDULED';
  const rows = s.ticketTypes.map((t) => ticketRow(ev, t, reload, editable));
  const head = h('div', { class: 'show-head' },
    h('div', {},
      h('strong', {}, s.name ?? 'Suất diễn'), ' ', badge(s.status),
      h('div', { class: 'muted' }, `${formatVnTime(s.startsAt)} → ${formatVnTime(s.endsAt)} · ${s.venueName}`),
      s.rescheduledFrom ? h('div', { class: 'muted small' }, `Đã đổi lịch (trước: ${formatVnTime(s.rescheduledFrom)})`) : null),
    editable ? h('button', { type: 'button', class: 'danger secondary', onclick: async () => {
      if (!confirm('Huỷ suất diễn này? Khách đã mua sẽ được hoàn tiền theo quy trình huỷ suất.')) return;
      if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/cancel`), 'Đã huỷ suất.')) reload();
    } }, 'Huỷ suất') : null,
  );
  return h('article', { class: 'card show', 'data-show': s.id },
    head,
    h('table', { class: 'grid' },
      h('thead', {}, h('tr', {}, ...['Mã', 'Tên', 'Giá', 'Sức chứa', 'Giữ', 'Đã bán', 'Còn', 'Trạng thái', ''].map((x) => h('th', {}, x)))),
      h('tbody', {}, ...rows, editable ? addTicketRow(s, reload) : null)),
    editable ? seatsPanel(s, ev.status === 'DRAFT', reload) : null,
  );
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
    const r = await attempt(() => api.call<{ seats: number }>('POST', `/v1/admin/shows/${s.id}/seats/materialize`));
    if (r) { flash('ok', `Đã tạo ${r.seats} ghế cho suất (đang chặn cho tới khi gán loại vé).`); reload(); }
  } }, made ? 'Tạo lại ghế từ sơ đồ' : 'Tạo ghế cho suất');
  const head = h('div', { class: 'row' },
    draft ? materialize : h('span', { class: 'muted small' }, 'Chỉ tạo lại ghế được khi sự kiện còn là bản nháp.'),
    h('a', { class: 'small', href: `#/venues/${s.venueId}` }, `Sơ đồ ghế của ${s.venueName}`));
  if (!made) {
    return h('div', { class: 'seats-panel' }, h('h4', {}, 'Ghế ngồi'), head,
      h('p', { class: 'muted small' }, 'Suất chưa có ghế. Nếu địa điểm có sơ đồ, bấm "Tạo ghế cho suất" để dùng sơ đồ đó.'));
  }
  const boxes = s.sections.map((sec) => h('input', { type: 'checkbox', name: 'section', value: sec.code,
    'aria-label': `Chọn khu ${sec.code}`, checked: sec.assigned === 0 }));
  const table = h('table', { class: 'grid sections' },
    h('thead', {}, h('tr', {}, ...['', 'Khu', 'Số ghế', 'Đã gán', 'Loại vé'].map((x) => h('th', {}, x)))),
    h('tbody', {}, ...s.sections.map((sec, i) => h('tr', { 'data-section': sec.code },
      h('td', {}, boxes[i]!),
      h('td', {}, swatch(sec.color), ` ${sec.code} · ${sec.name}`),
      h('td', {}, String(sec.seats)),
      h('td', {}, `${sec.assigned}/${sec.seats}`),
      h('td', {}, sec.ticketTypes.length ? sec.ticketTypes.join(', ') : h('span', { class: 'muted' }, 'chưa gán'))))));
  const tt = h('select', { name: 'ticketTypeId', 'aria-label': 'Loại vé chọn ghế' },
    ...seated.map((t) => h('option', { value: t.id }, `${t.code} · ${t.name}`)));
  const assign = h('form', { class: 'row', 'aria-label': 'Gán loại vé theo khu' },
    h('span', { class: 'small muted' }, 'Gán các khu đã chọn cho'), tt, h('button', { type: 'submit', disabled: seated.length === 0 }, 'Gán'));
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
  return h('div', { class: 'seats-panel' },
    h('h4', {}, 'Ghế ngồi'), head, table,
    seated.length ? assign : h('p', { class: 'muted small' }, 'Thêm loại vé "Chọn ghế" (ở bảng trên) để gán cho các khu.'));
}

function ticketRow(ev: EventView, t: TicketType, reload: () => void, editable: boolean): HTMLTableRowElement {
  const price = h('input', { name: 'price', value: String(t.price), inputmode: 'numeric', size: 10, disabled: !editable, 'aria-label': `Giá ${t.code}` });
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
    h('td', {}, h('code', {}, t.code)),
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

function addTicketRow(s: Show, reload: () => void): HTMLTableRowElement {
  const startsDefault = toVnInput(new Date().toISOString());
  const endsDefault = toVnInput(s.startsAt);
  const code = h('input', { name: 'code', placeholder: 'VIP', size: 6, maxlength: 20, 'aria-label': 'Mã loại vé mới' });
  const name = h('input', { name: 'name', placeholder: 'Tên loại vé', 'aria-label': 'Tên loại vé mới' });
  const price = h('input', { name: 'price', placeholder: '500000', inputmode: 'numeric', size: 10, 'aria-label': 'Giá loại vé mới' });
  const cap = h('input', { name: 'capacity', type: 'number', min: 0, placeholder: '100', size: 6, 'aria-label': 'Sức chứa loại vé mới' });
  const maxPer = h('input', { name: 'maxPerOrder', type: 'number', min: 1, max: 50, value: 10, size: 3, 'aria-label': 'Tối đa vé mỗi đơn' });
  const saleStarts = h('input', { name: 'saleStartsAt', type: 'datetime-local', value: startsDefault, 'aria-label': 'Bắt đầu bán' });
  const saleEnds = h('input', { name: 'saleEndsAt', type: 'datetime-local', value: endsDefault, 'aria-label': 'Kết thúc bán' });
  const mode = h('select', { name: 'mode', 'aria-label': 'Kiểu vé',
    onchange: () => { cap.disabled = mode.value === 'SEATED'; } },
    h('option', { value: 'GA' }, 'Vé đứng (GA)'), h('option', { value: 'SEATED' }, 'Chọn ghế'));
  const add = async () => {
    const p = parseVnd(price.value);
    const body: Record<string, unknown> = {
      code: code.value.trim().toUpperCase(), name: name.value.trim(), price: p, mode: mode.value,
      maxPerOrder: Number(maxPer.value), saleStartsAt: fromVnInput(saleStarts.value), saleEndsAt: fromVnInput(saleEnds.value),
    };
    if (mode.value === 'GA') body.capacity = Number(cap.value);
    if (await attempt(() => api.call('POST', `/v1/admin/shows/${s.id}/ticket-types`, body), `Đã thêm loại vé ${body.code}.`)) reload();
  };
  return h('tr', { class: 'add-row' },
    h('td', {}, code),
    h('td', {}, name, h('div', { class: 'row small' }, saleStarts, '→', saleEnds)),
    h('td', {}, price),
    h('td', {}, cap),
    h('td', { colspan: 3, class: 'muted small' }, 'tối đa/đơn ', maxPer),
    h('td', {}, mode),
    h('td', {}, h('button', { type: 'button', onclick: add }, 'Thêm loại vé')),
  );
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
  create.addEventListener('submit', async (e) => {
    e.preventDefault();
    const v = await attempt(() => api.call<{ id: string }>('POST', '/v1/admin/venues',
      { name: val(create, 'name'), provinceCode: val(create, 'provinceCode') }), 'Đã thêm địa điểm. Tải sơ đồ ghế (JSON) nếu có chỗ ngồi.');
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
  const seats = map ? map.sections.reduce((n, s) => n + s.rows.reduce((m, r) => m + r.seats.length, 0), 0) : 0;
  const current = map
    ? h('section', { class: 'card', 'aria-label': 'Sơ đồ hiện tại' },
      h('div', { class: 'show-head' },
        h('div', {}, h('h3', {}, 'Sơ đồ hiện tại'), h('div', { class: 'muted small' }, `${map.sections.length} khu, ${seats} ghế`)),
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

// ---------- router ----------

async function route(): Promise<void> {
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
  const v = /^\/venues\/([0-9a-f-]{36})$/.exec(path);
  if (v) return renderVenue(v[1]!);
  const m = /^\/events\/([0-9a-f-]{36})$/.exec(path);
  if (m) return renderEvent(m[1]!);
  go('#/events');
}

window.addEventListener('hashchange', () => void route());
void route();
