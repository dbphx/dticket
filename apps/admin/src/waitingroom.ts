// The event page's "Phòng chờ" tab (spec 06 §4.1, §7.7): the waiting-room session that sells this event, on
// queue-http's admin API (/admin/v1/waiting-room/*, proxied by the backoffice listener). Each event has its own
// queue (queue id = event id) with at most one live (non-ENDED) session; sessions of other events do not matter here.
// Pure helpers first (unit-tested), then the view.
import { ApiError, type AdminApi } from './api.js';
import { askInPage, field, h } from './dom.js';
import { errorMessage, formatVnTime, fromVnInput, toVnInput } from './format.js';

export const WR_BASE = '/admin/v1/waiting-room/sessions';

export interface WrSession {
  id: string; epoch: number; state: string; prequeueAt: string; opensAt: string; closesAt: string | null;
  rate: number; maxActive: number | null; burst: number | null; holdBudget: number; admissionTtlS: number;
  redeemWindowS: number; hardPause: boolean; messageVi: string | null; eventId: string | null;
}

export interface WrLive {
  live: boolean; state: string; waiting?: number; preCount?: number; activeAdmissions?: number; maxActive?: number;
  effectiveRate?: number; rate?: number; brakeFactor?: number; etaLastSeconds?: number | null; hardPause?: boolean;
  redeemsPerSec?: number;
}

const STATES: Record<string, string> = {
  SCHEDULED: 'Đã lên lịch', PREQUEUE: 'Đang nhận người vào hàng', OPENING: 'Đang mở cửa',
  ACTIVE: 'Đang gọi khách vào mua', PAUSED: 'Tạm dừng', DRAINING: 'Đang đóng dần (không nhận người mới)',
  RECOVERING: 'Đang khôi phục', ENDED: 'Đã kết thúc',
};

export function wrStateLabel(state: string): string {
  return STATES[state] ?? state;
}

/** This event's sessions, newest first. */
export function sessionsOf(all: WrSession[], eventId: string): WrSession[] {
  return all.filter((s) => s.eventId === eventId).sort((a, b) => b.epoch - a.epoch);
}

/** The live (non-ENDED) session among these, if any (one per queue). */
export function liveSession(all: WrSession[]): WrSession | null {
  return all.find((s) => s.state !== 'ENDED') ?? null;
}

export interface WrAction { action: string; label: string; danger?: boolean; confirm?: string }

/** The buttons a session offers in its state (the service's transitionFor). */
export function actionsFor(state: string, hardPause: boolean): WrAction[] {
  const end: WrAction = { action: 'end', label: 'Kết thúc phiên', danger: true,
    confirm: 'Kết thúc phiên phòng chờ? Người đang chờ sẽ không được gọi vào nữa.' };
  switch (state) {
    case 'SCHEDULED': return [{ action: 'open-prequeue', label: 'Mở hàng chờ ngay' }, end];
    case 'PREQUEUE': return [{ action: 'open', label: 'Mở cửa ngay (bắt đầu gọi khách)' }, end];
    case 'ACTIVE': return [
      ...(hardPause ? [{ action: 'resume', label: 'Tiếp tục' }] : [{ action: 'pause', label: 'Tạm dừng gọi khách' }]),
      { action: 'drain', label: 'Ngừng nhận người mới', confirm: 'Ngừng nhận người mới vào hàng? Người đang chờ vẫn được gọi.' }, end];
    case 'PAUSED': return [{ action: 'resume', label: 'Tiếp tục' },
      { action: 'drain', label: 'Ngừng nhận người mới', confirm: 'Ngừng nhận người mới vào hàng? Người đang chờ vẫn được gọi.' }, end];
    case 'DRAINING': return [...(hardPause ? [{ action: 'resume', label: 'Tiếp tục' }] : []), end];
    case 'ENDED': return [];
    default: return [end];
  }
}

export interface WrCreateInput {
  opensAt: string; // datetime-local, Vietnam time
  prequeueMin: string; rate: string; maxActive: string; ttlMin: string; message: string;
}

/** The POST body of a new session for this event, or the reason it cannot be sent. */
export function createBody(i: WrCreateInput, eventId: string, now = Date.now()): { body: Record<string, unknown> } | { error: string } {
  const opens = fromVnInput(i.opensAt);
  if (!opens) return { error: 'Nhập giờ mở cửa phòng chờ.' };
  const opensMs = Date.parse(opens);
  if (opensMs <= now) return { error: 'Giờ mở cửa phải ở tương lai.' };
  const int = (s: string) => (/^\d+$/.test(s.trim()) ? Number(s.trim()) : NaN);
  const pre = int(i.prequeueMin);
  if (!(pre >= 0 && pre <= 24 * 60)) return { error: 'Thời gian mở hàng chờ trước phải từ 0 đến 1440 phút.' };
  const rate = int(i.rate);
  if (!(rate >= 1 && rate <= 2000)) return { error: 'Số người vào mỗi giây phải từ 1 đến 2000.' };
  const ttl = int(i.ttlMin);
  if (!(ttl >= 1 && ttl <= 1440)) return { error: 'Thời gian ở trong trang mua vé phải từ 1 đến 1440 phút.' };
  const body: Record<string, unknown> = {
    eventId, opensAt: new Date(opensMs).toISOString(), prequeueAt: new Date(Math.max(now, opensMs - pre * 60_000)).toISOString(),
    rate, admissionTtlS: ttl * 60,
  };
  if (i.maxActive.trim()) {
    const m = int(i.maxActive);
    if (!(m >= 1)) return { error: 'Số người tối đa đang mua cùng lúc phải là số nguyên dương (để trống = tự tính).' };
    body.maxActive = m;
  }
  const msg = i.message.trim();
  if (msg.length > 2000) return { error: 'Thông báo tối đa 2000 ký tự.' };
  if (msg) body.messageVi = msg;
  return { body };
}

/** "khoảng 3 phút" / "dưới 1 phút" / "—". */
export function formatEta(s: number | null | undefined): string {
  if (s === null || s === undefined || !Number.isFinite(s)) return '—';
  if (s < 60) return 'dưới 1 phút';
  if (s < 3600) return `khoảng ${Math.round(s / 60)} phút`;
  return `khoảng ${Math.floor(s / 3600)} giờ ${Math.round((s % 3600) / 60)} phút`;
}

/** maxActive as the session runs it (NULL = rate × 300, §4.1). */
export function effectiveMaxActive(s: Pick<WrSession, 'maxActive' | 'rate'>): number {
  return s.maxActive ?? s.rate * 300;
}

/** The queue's CONFLICT / BAD_REQUEST reasons in plain words. */
export function wrError(e: unknown): string {
  if (e instanceof ApiError) {
    const r = typeof e.details.reason === 'string' ? e.details.reason : '';
    switch (r) {
      case 'LIVE_SESSION_EXISTS': return 'Sự kiện này đang có một phiên phòng chờ khác chưa kết thúc. Kết thúc phiên đó trước.';
      case 'RATE_CHANGE_NEEDS_CONFIRM': return 'Đổi tốc độ quá 50% một lần: xác nhận lại để áp dụng.';
      case 'QUEUE_NOT_EMPTY': return `Vẫn còn ${String(e.details.waiting ?? 0)} người đang chờ. Kết thúc bắt buộc sẽ bỏ họ lại.`;
      case 'BAD_STATE': return `Không làm được thao tác này khi phiên đang ở trạng thái "${wrStateLabel(String(e.details.state ?? ''))}".`;
      case 'CAUSE_PERSISTS': return 'Hệ thống ghi dữ liệu đang trễ, chưa tiếp tục được. Thử lại sau ít giây.';
      case 'CHECK_VIOLATION': return 'Thời gian không hợp lệ: giờ mở hàng chờ phải trước giờ mở cửa.';
    }
    if (e.code === 'NOT_FOUND') return 'Không tìm thấy phiên phòng chờ.';
  }
  return errorMessage(e);
}

// ---------- view ----------

export interface WrHooks {
  ok: (msg: string) => void;
  err: (msg: string) => void;
  reload: () => void;
  confirm: (msg: string) => boolean;
}

/** mainLive: the main queue's live session (null: none, or unknown); the tab warns before taking buyers off it. */
export interface WrViewData { sessions: WrSession[]; error: string | null; mainLive?: WrSession | null }

/** The sessions of this event (the server filters by `?eventId=`), and the main queue's live one. */
export async function loadSessions(api: AdminApi, eventId: string): Promise<WrViewData> {
  const main = api.call<{ sessions: WrSession[] }>('GET', `${WR_BASE}?queueId=main`)
    .then((r) => liveSession(r.sessions ?? []), () => null); // unknown: no warning, the tab still works
  try {
    const r = await api.call<{ sessions: WrSession[] }>('GET', `${WR_BASE}?eventId=${encodeURIComponent(eventId)}`);
    return { sessions: r.sessions ?? [], error: null, mainLive: await main };
  } catch (e) {
    await main;
    return { sessions: [], error: wrError(e) };
  }
}

export const MAIN_LIVE_WARNING = 'Phòng chờ chung đang chạy. Khi hàng chờ riêng của sự kiện này mở, khách của sự kiện này '
  + 'đã vào trang mua vé qua phòng chờ chung sẽ phải xếp hàng lại trong hàng chờ của sự kiện (đơn đang đặt dở sẽ báo lượt '
  + 'mua không còn hiệu lực).';

/** A ticket type as the early-sale check needs it. */
export interface SaleWindow { name: string; saleStartsAt: string }

/** "Vé loại X mở bán trước giờ mở hàng chờ…": informational, never blocks a save (GO-API-58). */
export function earlySaleWarning(name: string): string {
  return `Vé loại ${name} mở bán trước giờ mở hàng chờ — khách chỉ mua được sau khi hàng chờ mở.`;
}

/**
 * The ticket types whose sale starts before the event queue's opensAt, as warnings (one per name). The api
 * refuses every order of the event until its own queue opens (SALES_CLOSED QUEUE_NOT_OPEN), so the sale
 * really starts with the queue. Only a non-ENDED session counts; no session → none.
 */
export function earlySaleWarnings(types: SaleWindow[], session: Pick<WrSession, 'state' | 'opensAt'> | null): string[] {
  if (!session || session.state === 'ENDED') return [];
  const opens = Date.parse(session.opensAt);
  if (!Number.isFinite(opens)) return [];
  const names = new Set<string>();
  for (const t of types) {
    const starts = Date.parse(t.saleStartsAt);
    if (Number.isFinite(starts) && starts < opens) names.add(t.name);
  }
  return [...names].map(earlySaleWarning);
}

/** The early-sale warnings as one notice (null when there are none). */
export function earlySaleNotice(types: SaleWindow[], session: Pick<WrSession, 'state' | 'opensAt'> | null): HTMLElement | null {
  const ws = earlySaleWarnings(types, session);
  if (!ws.length) return null;
  return h('div', { class: 'flash flash-warn', 'data-warn': 'early-sale' }, ...ws.map((w) => h('p', {}, w)));
}

/** One live-number tile. */
function tile(label: string, value: string, hint: string, key: string): HTMLElement {
  return h('div', { class: 'tile', 'data-live': key }, h('span', { class: 'tile-label' }, label), h('strong', {}, value),
    h('small', { class: 'muted' }, hint));
}

export function liveTiles(l: WrLive, s: WrSession): HTMLElement {
  if (!l.live) {
    return h('p', { class: 'muted small', 'data-live': 'off' },
      'Phiên chưa chạy trên hàng chờ (chưa tới giờ mở hàng chờ, hoặc đã kết thúc): chưa có số liệu trực tiếp.');
  }
  const max = l.maxActive ?? effectiveMaxActive(s);
  return h('div', { class: 'tiles' },
    tile('Đang chờ', String(l.waiting ?? 0), 'Người đã có số, chưa tới lượt vào.', 'waiting'),
    tile('Đang trong trang mua', `${l.activeAdmissions ?? 0} / ${max}`, 'Người đang được phép mua / trần cùng lúc. Đủ trần thì người sau phải chờ.', 'active'),
    tile('Tốc độ gọi vào', `${(l.effectiveRate ?? 0).toFixed(0)} người/giây`,
      (l.brakeFactor ?? 1) < 1 ? `Đang tự giảm tốc (${Math.round((l.brakeFactor ?? 1) * 100)}%) vì hệ thống chậm.` : 'Theo cấu hình "Số người vào mỗi giây".', 'rate'),
    tile('Người cuối vào sau', formatEta(l.etaLastSeconds), 'Ước tính theo tốc độ hiện tại.', 'eta'),
    tile('Đã vào hàng sớm', String(l.preCount ?? 0), 'Vào trước giờ mở cửa; sẽ được xáo trộn công bằng khi mở.', 'pre'));
}

/**
 * The tab. `stop()` ends the 2 s live poll (the page calls it when it navigates away; the poll also stops by
 * itself once the element leaves the document).
 */
export function waitingRoomTab(api: AdminApi, ev: { id: string; title: string; saleOpensAt: string | null;
  shows?: { ticketTypes: SaleWindow[] }[] }, data: WrViewData,
  hooks: WrHooks): { el: HTMLElement; stop: () => void } {
  const wrap = h('section', { 'aria-label': 'Phòng chờ' });
  let timer: ReturnType<typeof setInterval> | undefined;
  const stop = () => { if (timer) clearInterval(timer); timer = undefined; };
  const intro = h('p', { class: 'muted small' },
    'Phòng chờ xếp hàng khách khi mở bán đông người: mỗi giây chỉ cho một số người vào trang mua vé, và không quá một số người đang mua cùng lúc. ',
    'Mỗi người được ở trong trang mua vé một thời gian giới hạn; hết thời gian mà chưa đặt vé thì phải xếp hàng lại. ',
    'Sự kiện này có hàng chờ riêng, mỗi lúc chạy một phiên.');
  if (data.error) {
    wrap.append(intro, h('p', { class: 'flash flash-err', role: 'alert' }, `Không đọc được phòng chờ: ${data.error}`));
    return { el: wrap, stop };
  }
  const mine = sessionsOf(data.sessions, ev.id);
  const current = liveSession(mine);
  wrap.append(intro);

  if (current) {
    const early = earlySaleNotice((ev.shows ?? []).flatMap((x) => x.ticketTypes), current);
    if (early) wrap.append(early);
    wrap.append(sessionCard(api, current, hooks, data.mainLive ?? null, (el) => {
      let shown = false;
      const poll = async () => {
        if (el.isConnected) shown = true;
        else if (shown) { stop(); return; } // the page moved on
        else return; // not on the page yet
        try {
          const l = await api.call<WrLive>('GET', `${WR_BASE}/${current.id}/live`);
          el.replaceChildren(liveTiles(l, current));
        } catch {
          /* next round */
        }
      };
      setTimeout(() => void poll(), 0); // once the page has attached the tab
      timer = setInterval(() => void poll(), 2000);
    }));
  } else {
    wrap.append(createForm(api, ev, hooks, data.mainLive ?? null));
  }

  const past = mine.filter((s) => s.state === 'ENDED');
  if (past.length) {
    wrap.append(h('section', { class: 'card', 'aria-label': 'Phiên đã kết thúc' }, h('h3', {}, 'Các phiên đã kết thúc'),
      h('ul', { class: 'small' }, ...past.map((s) => h('li', {},
        `Phiên #${s.epoch}: mở cửa ${formatVnTime(s.opensAt)}, ${s.rate} người/giây, tối đa ${effectiveMaxActive(s)} người cùng lúc`)))));
  }
  return { el: wrap, stop };
}

function createForm(api: AdminApi, ev: { id: string; saleOpensAt: string | null }, hooks: WrHooks,
  mainLive: WrSession | null): HTMLElement {
  const opens = h('input', { name: 'opensAt', type: 'datetime-local', required: true, value: toVnInput(ev.saleOpensAt) });
  const pre = h('input', { name: 'prequeueMin', type: 'number', min: 0, max: 1440, value: 15 });
  const rate = h('input', { name: 'rate', type: 'number', min: 1, max: 2000, value: 70 });
  const maxActive = h('input', { name: 'maxActive', type: 'number', min: 1, placeholder: 'để trống = số người/giây × 300' });
  const ttl = h('input', { name: 'ttlMin', type: 'number', min: 1, max: 1440, value: 15 });
  const msg = h('textarea', { name: 'messageVi', rows: 2, maxlength: 2000, placeholder: 'Ví dụ: Vé mở bán lúc 20:00, vui lòng không tải lại trang.' });
  const form = h('form', { class: 'card', 'aria-label': 'Tạo phiên phòng chờ' },
    h('h3', {}, 'Tạo phiên phòng chờ cho sự kiện này'),
    h('div', { class: 'cols' },
      field('Giờ mở cửa phòng chờ (giờ VN)', opens, 'Lúc bắt đầu gọi khách vào mua.'),
      field('Mở hàng chờ trước (phút)', pre, 'Khách vào hàng sớm từ lúc này; ai vào trước giờ mở cửa được xáo trộn công bằng.'),
      field('Số người vào mỗi giây', rate, 'Tốc độ cho khách vào trang mua vé.'),
      field('Số người tối đa đang mua cùng lúc', maxActive, 'Đủ số này thì người tới lượt sau phải chờ cho tới khi có người mua xong hoặc hết thời gian.'),
      field('Thời gian được ở trong trang mua vé (phút)', ttl, 'Hết thời gian mà chưa đặt vé thì khách quay lại phòng chờ.')),
    field('Thông báo cho người chờ', msg),
    h('button', { type: 'submit' }, 'Tạo phiên phòng chờ'));
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const r = createBody({ opensAt: opens.value, prequeueMin: pre.value, rate: rate.value, maxActive: maxActive.value,
      ttlMin: ttl.value, message: msg.value }, ev.id);
    if ('error' in r) { hooks.err(r.error); return; }
    const create = async () => {
      try {
        await api.call('POST', WR_BASE, r.body);
        hooks.ok('Đã tạo phiên phòng chờ.');
        hooks.reload();
      } catch (err) {
        hooks.err(wrError(err));
      }
    };
    if (mainLive) askInPage(form, MAIN_LIVE_WARNING, 'Vẫn tạo phiên', () => void create());
    else await create();
  });
  return form;
}

function sessionCard(api: AdminApi, s: WrSession, hooks: WrHooks, mainLive: WrSession | null,
  startLive: (box: HTMLElement) => void): HTMLElement {
  const liveBox = h('div', { class: 'live-box', 'aria-live': 'polite' }, h('p', { class: 'muted small' }, 'Đang tải số liệu…'));
  const act = async (a: WrAction, btn: HTMLButtonElement, warned = false) => {
    // opening the pre-queue is when the event's queue takes its buyers off main
    if (a.action === 'open-prequeue' && mainLive && !warned) {
      askInPage(card, MAIN_LIVE_WARNING, a.label, () => void act(a, btn, true));
      return;
    }
    if (a.confirm && !hooks.confirm(a.confirm)) return;
    btn.disabled = true;
    try {
      await api.call('POST', `${WR_BASE}/${s.id}/actions/${a.action}`, {});
      hooks.ok(`Đã thực hiện: ${a.label}.`);
      hooks.reload();
    } catch (e) {
      btn.disabled = false;
      if (a.action === 'end' && e instanceof ApiError && e.details.reason === 'QUEUE_NOT_EMPTY'
        && hooks.confirm(`${wrError(e)} Vẫn kết thúc?`)) {
        try {
          await api.call('POST', `${WR_BASE}/${s.id}/actions/end`, { force: true, reason: 'Kết thúc từ trang sự kiện' });
          hooks.ok('Đã kết thúc phiên.');
          hooks.reload();
        } catch (e2) {
          hooks.err(wrError(e2));
        }
        return;
      }
      hooks.err(wrError(e));
    }
  };
  const buttons = actionsFor(s.state, s.hardPause).map((a) => h('button', { type: 'button', class: a.danger ? 'danger secondary' : 'secondary',
    'data-wr-action': a.action, onclick: (e: Event) => void act(a, e.currentTarget as HTMLButtonElement) }, a.label));

  const rate = h('input', { name: 'rate', type: 'number', min: 1, max: 2000, value: s.rate });
  const maxActive = h('input', { name: 'maxActive', type: 'number', min: 1, value: s.maxActive ?? '', placeholder: `tự tính: ${s.rate * 300}` });
  const holdBudget = h('input', { name: 'holdBudget', type: 'number', min: 1, max: 1000, value: s.holdBudget });
  const ttl = h('input', { name: 'ttlMin', type: 'number', min: 1, max: 1440, value: Math.round(s.admissionTtlS / 60) });
  const msg = h('textarea', { name: 'messageVi', rows: 2, maxlength: 2000 }, s.messageVi ?? '');
  const edit = h('form', { class: 'wr-edit', 'aria-label': 'Sửa phiên phòng chờ' },
    h('div', { class: 'cols' },
      field('Số người vào mỗi giây', rate),
      field('Số người tối đa đang mua cùng lúc', maxActive, 'Để trống = số người/giây × 300.'),
      field('Số lần đặt vé tối đa mỗi lượt vào', holdBudget, 'Chống giữ chỗ liên tục bằng script.'),
      field('Thời gian được ở trong trang mua vé (phút)', ttl, 'Hết giờ mà chưa đặt vé thì khách được đưa lại phòng chờ. Áp dụng cho người vào từ bây giờ.')),
    field('Thông báo cho người chờ', msg),
    h('button', { type: 'submit' }, 'Lưu thay đổi'));
  edit.addEventListener('submit', async (e) => {
    e.preventDefault();
    const body: Record<string, unknown> = {};
    const n = (x: HTMLInputElement) => Number(x.value);
    if (n(rate) !== s.rate) body.rate = n(rate);
    const ma = maxActive.value.trim() ? n(maxActive) : null;
    if (ma !== s.maxActive) body.maxActive = ma;
    if (n(holdBudget) !== s.holdBudget) body.holdBudget = n(holdBudget);
    if (n(ttl) * 60 !== s.admissionTtlS) body.admissionTtlS = n(ttl) * 60;
    const m = msg.value.trim() || null;
    if (m !== (s.messageVi ?? null)) body.messageVi = m;
    if (!Object.keys(body).length) { hooks.ok('Không có gì thay đổi.'); return; }
    const send = async (b: Record<string, unknown>) => api.call('PATCH', `${WR_BASE}/${s.id}`, b);
    try {
      await send(body);
    } catch (err) {
      if (err instanceof ApiError && err.details.reason === 'RATE_CHANGE_NEEDS_CONFIRM'
        && hooks.confirm(`Đổi tốc độ từ ${String(err.details.from)} lên ${String(err.details.to)} người/giây (hơn 50%)?`)) {
        try { await send({ ...body, confirm: true }); } catch (e2) { hooks.err(wrError(e2)); return; }
      } else {
        hooks.err(wrError(err));
        return;
      }
    }
    hooks.ok('Đã lưu phiên phòng chờ.');
    hooks.reload();
  });
  const card = h('section', { class: 'card wr-session', 'aria-label': 'Phiên phòng chờ', 'data-wr-state': s.state },
    h('div', { class: 'show-head' },
      h('div', {},
        h('h3', {}, `Phiên phòng chờ #${s.epoch}`),
        h('div', {}, h('span', { class: 'badge', 'data-wr-badge': s.state }, wrStateLabel(s.state)),
          s.hardPause ? h('span', { class: 'badge badge-cancelled' }, ' Đang dừng khẩn cấp') : null),
        h('div', { class: 'muted small' }, `Mở hàng chờ: ${formatVnTime(s.prequeueAt)} · Mở cửa: ${formatVnTime(s.opensAt)}`
          + ` · Mỗi người được ở trong trang mua vé ${Math.round(s.admissionTtlS / 60)} phút`)),
      h('div', { class: 'row' }, ...buttons)),
    liveBox,
    s.state === 'ENDED' ? null : edit);
  startLive(liveBox);
  return card;
}
