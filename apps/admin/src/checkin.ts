// The event page's "Soát vé" tab (spec 03 §4.2 enroll, §5 dashboard), per show: the gates (which ticket types and
// zones each lets in), the scanner devices (a new one shows its 15-minute enroll code and QR; revoke), the live
// numbers (stats, anomalies, re-read every 5 s while the tab is on screen) and the two CSV downloads.
// Staff routes of ticketing: /v1/admin/shows/{showId}/checkin/*, /v1/admin/checkin/devices/{id}.
import qrcode from 'qrcode-generator';
import { ApiError, type AdminApi } from './api.js';
import { askInPage, h } from './dom.js';
import { errorMessage, formatVnTime } from './format.js';

export const ENROLL_PREFIX = 'DTENROLL:';
/** The live numbers are re-read this often while the tab is on screen. */
export const STATS_POLL_MS = 5_000;
/** A device that reported less than this long ago has the green dot. */
export const ONLINE_MS = 30_000;
/** Rounds the poll waits for the tab to reach the page before it gives up. */
export const DETACHED_ROUNDS = 3;
export const REVOKE_REASON = 'Thu hồi từ trang quản lý';

export interface CheckinShow {
  id: string; name?: string | null; startsAt: string; status?: string;
  ticketTypes: { id: string; name: string; zoneCode?: string | null }[];
  sections: { code: string; name: string }[];
}
export interface CheckinHooks {
  ok: (m: string) => void; err: (m: string) => void;
  /** Saves a downloaded file (default: Blob + a download link). */
  save?: (name: string, blob: Blob) => void;
}

interface Gate { id: string; name: string; allowedTicketTypeIds: string[]; allowedZoneCodes: string[] }
interface Device {
  id: string; label: string; gateId: string | null; gateName: string | null; status: string; lastSeenAt: string | null;
  batteryLevel: number | null; pendingScanCount: number | null;
}
interface Stats {
  valid: number; checkedIn: number;
  byGate: { gateId: string; name: string; checkedIn: number; scans: number }[];
  byTicketType: { ticketTypeId: string | null; ticketTypeName: string | null; valid: number; checkedIn: number }[];
  scansPerMinute15: { minute: string; count: number }[];
  errors: Record<string, number>;
}
interface Anomaly {
  kind: string; scanId: string; ticketCode: string | null; ticketTypeName: string | null; gateName: string | null;
  deviceLabel: string | null; scannedAt: string;
}

export const ANOMALY_KIND: Record<string, string> = {
  DUPLICATE: 'Quét trùng', VOID: 'Vé đã huỷ', UNKNOWN_TICKET: 'Vé không có trong danh sách', WRONG_SHOW: 'Sai suất', STALE_VERSION: 'Mã QR cũ',
};
const STATUS: Record<string, string> = { PENDING: 'Chờ ghép máy', ACTIVE: 'Đang dùng', REVOKED: 'Đã thu hồi', EXPIRED: 'Hết hạn' };

export const revokeConfirm = (label: string) => `Thu hồi thiết bị ${label}? Máy sẽ không quét được nữa.`;

export function isOnline(lastSeenAt: string | null | undefined, now = Date.now()): boolean {
  if (!lastSeenAt) return false;
  const t = Date.parse(lastSeenAt);
  return Number.isFinite(t) && now - t < ONLINE_MS;
}

export function checkinError(e: unknown): string {
  if (e instanceof ApiError) {
    switch (e.code) {
      case 'GATE_NAME_TAKEN': return 'Tên cổng đã có trong suất này.';
      case 'GATE_IN_USE': return 'Cổng đang có thiết bị dùng: thu hồi thiết bị trước khi xoá cổng.';
      case 'DEVICE_NOT_ACTIVE': return 'Thiết bị đã bị thu hồi hoặc hết hạn.';
      case 'VALIDATION_FAILED': return 'Thông tin chưa hợp lệ.';
    }
  }
  return errorMessage(e);
}

const NS = 'http://www.w3.org/2000/svg';
/** The QR of the enroll code: `DTENROLL:{code}`, as an SVG (no data: images, so the backoffice CSP stays tight). */
export function enrollQrSvg(code: string): SVGSVGElement | null {
  const text = ENROLL_PREFIX + code;
  if (!/^[0-9A-Z $%*+\-./:]+$/.test(text)) return null;
  let q: ReturnType<typeof qrcode>;
  try { q = qrcode(0, 'M'); q.addData(text, 'Alphanumeric'); q.make(); } catch { return null; }
  const n = q.getModuleCount();
  const pad = 4;
  let d = '';
  for (let r = 0; r < n; r++) for (let c = 0; c < n; c++) if (q.isDark(r, c)) d += `M${c + pad} ${r + pad}h1v1h-1z`;
  const svg = document.createElementNS(NS, 'svg');
  svg.setAttribute('class', 'qr enroll-qr');
  svg.setAttribute('viewBox', `0 0 ${n + 2 * pad} ${n + 2 * pad}`);
  svg.setAttribute('shape-rendering', 'crispEdges');
  svg.setAttribute('role', 'img');
  svg.setAttribute('aria-label', 'Mã QR ghép thiết bị');
  svg.setAttribute('data-qr', text);
  svg.setAttribute('width', '220');
  svg.setAttribute('height', '220');
  const bg = document.createElementNS(NS, 'rect');
  bg.setAttribute('width', String(n + 2 * pad)); bg.setAttribute('height', String(n + 2 * pad)); bg.setAttribute('fill', '#fff');
  const path = document.createElementNS(NS, 'path');
  path.setAttribute('d', d); path.setAttribute('fill', '#000');
  svg.append(bg, path);
  return svg;
}

/** Saves a file through a link made in script (the backoffice is a normal page: downloads work). */
export function saveBlob(name: string, blob: Blob): void {
  const url = URL.createObjectURL(blob);
  const a = h('a', { href: url, download: name });
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10_000);
}

const base = (show: string) => `/v1/admin/shows/${encodeURIComponent(show)}/checkin`;
const showLabel = (s: CheckinShow, i: number) => `${s.name?.trim() || `Suất ${i + 1}`} · ${formatVnTime(s.startsAt)}`;
const mmss = (ms: number) => { const s = Math.max(0, Math.ceil(ms / 1000)); return `${String(Math.floor(s / 60)).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}`; };

export function checkinTab(api: AdminApi, ev: { id: string; shows: CheckinShow[] }, hooks: CheckinHooks): { el: HTMLElement; stop: () => void } {
  const wrap = h('section', { 'aria-label': 'Soát vé' });
  const save = hooks.save ?? saveBlob;
  const shows = ev.shows.filter((s) => s.status !== 'CANCELLED');
  let stopPanel: () => void = () => {};
  const stop = () => stopPanel();
  wrap.append(h('p', { class: 'muted small' },
    'Soát vé theo từng suất: tạo cổng, ghép điện thoại làm máy quét bằng mã hoặc QR, theo dõi số người đã vào.'));
  if (!shows.length) {
    wrap.append(h('p', { class: 'empty' }, 'Sự kiện chưa có suất diễn.'));
    return { el: wrap, stop };
  }
  const sel = h('select', { name: 'show', 'aria-label': 'Suất diễn' },
    ...shows.map((s, i) => h('option', { value: s.id }, showLabel(s, i))));
  const panel = h('div', { 'data-checkin-panel': true });
  const open = (id: string) => {
    stopPanel();
    const p = showPanel(api, shows.find((s) => s.id === id)!, hooks, save, panel);
    stopPanel = p.stop;
  };
  sel.addEventListener('change', () => open(sel.value));
  wrap.append(h('label', { class: 'field' }, h('span', { class: 'field-label' }, 'Suất diễn'), sel), panel);
  open(sel.value);
  return { el: wrap, stop };
}

function showPanel(api: AdminApi, show: CheckinShow, hooks: CheckinHooks, save: (n: string, b: Blob) => void,
  panel: HTMLElement): { stop: () => void } {
  const B = base(show.id);
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let tick: ReturnType<typeof setInterval> | undefined;
  const stop = () => { stopped = true; if (timer) clearTimeout(timer); if (tick) clearInterval(tick); timer = tick = undefined; };
  let gates: Gate[] = [];
  const fail = (e: unknown) => hooks.err(checkinError(e));

  // ----- gates -----
  const gateList = h('div', { 'data-gates': true });
  const gateForm = (g: Gate | null): HTMLFormElement => {
    const types = show.ticketTypes, zones = show.sections;
    const checks = (name: string, items: { v: string; label: string }[], on: string[]) =>
      h('div', { class: 'row checks' }, ...items.map((i) => h('label', { class: 'check' },
        h('input', { type: 'checkbox', name, value: i.v, checked: on.includes(i.v) }), ' ', i.label)));
    const form = h('form', { class: 'card', 'aria-label': g ? `Sửa cổng ${g.name}` : 'Thêm cổng' },
      h('label', { class: 'field' }, h('span', { class: 'field-label' }, 'Tên cổng'),
        h('input', { name: 'name', value: g?.name ?? '', maxlength: 60, required: true })),
      h('p', { class: 'field-label' }, 'Loại vé được vào (không chọn = tất cả)'),
      checks('ticketType', types.map((t) => ({ v: t.id, label: t.name })), g?.allowedTicketTypeIds ?? []),
      h('p', { class: 'field-label' }, 'Khu được vào (không chọn = tất cả)'),
      checks('zone', zones.map((z) => ({ v: z.code, label: z.name || z.code })), g?.allowedZoneCodes ?? []),
      h('div', { class: 'row' }, h('button', { type: 'submit' }, g ? 'Lưu cổng' : 'Thêm cổng'),
        g ? h('button', { type: 'button', class: 'secondary', onclick: () => renderGates() }, 'Thôi') : null));
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      const picked = (n: string) => [...form.querySelectorAll<HTMLInputElement>(`input[name="${n}"]:checked`)].map((i) => i.value);
      const body = { name: form.querySelector<HTMLInputElement>('input[name="name"]')!.value.trim(),
        allowedTicketTypeIds: picked('ticketType'), allowedZoneCodes: picked('zone') };
      if (!body.name) { hooks.err('Nhập tên cổng.'); return; }
      try {
        if (g) await api.call('PATCH', `${B}/gates/${encodeURIComponent(g.id)}`, body);
        else await api.call('POST', `${B}/gates`, body);
        hooks.ok(g ? 'Đã lưu cổng.' : 'Đã thêm cổng.');
        await loadGates();
        await loadDevices();
      } catch (err) { fail(err); }
    });
    return form;
  };
  const scope = (g: Gate) => {
    const t = g.allowedTicketTypeIds.map((id) => show.ticketTypes.find((x) => x.id === id)?.name ?? id);
    return `Vé: ${t.length ? t.join(', ') : 'tất cả'} · Khu: ${g.allowedZoneCodes.length ? g.allowedZoneCodes.join(', ') : 'tất cả'}`;
  };
  const renderGates = () => {
    const addForm = gateForm(null);
    gateList.replaceChildren(
      ...gates.map((g) => {
        const row = h('div', { class: 'card gate-row', 'data-gate': g.id },
          h('div', { class: 'show-head' }, h('strong', {}, g.name),
            h('div', { class: 'row' },
              h('button', { type: 'button', class: 'secondary', 'data-edit': true, onclick: () => row.replaceWith(gateForm(g)) }, 'Sửa'),
              h('button', { type: 'button', class: 'secondary danger', 'data-delete': true, onclick: () =>
                askInPage(row, `Xoá cổng ${g.name}?`, 'Xoá cổng', () => void delGate(g), 'gate-delete') }, 'Xoá'))),
          h('p', { class: 'small muted' }, scope(g)));
        return row;
      }),
      ...(gates.length ? [] : [h('p', { class: 'empty' }, 'Chưa có cổng nào. Thêm cổng rồi ghép thiết bị vào cổng.')]),
      addForm);
  };
  const delGate = async (g: Gate) => {
    try { await api.call('DELETE', `${B}/gates/${encodeURIComponent(g.id)}`); hooks.ok('Đã xoá cổng.'); await loadGates(); await loadDevices(); } catch (e) { fail(e); }
  };
  const loadGates = async () => {
    try { gates = (await api.call<{ gates: Gate[] }>('GET', `${B}/gates`)).gates ?? []; } catch (e) { fail(e); }
    if (stopped) return;
    renderGates();
    renderGateSelect();
  };

  // ----- devices -----
  const enrollBox = h('div', { 'data-enroll-slot': true });
  const devBody = h('tbody', {});
  const devTable = h('table', { class: 'grid', 'data-devices': true },
    h('thead', {}, h('tr', {}, ...['', 'Thiết bị', 'Cổng', 'Trạng thái', 'Lần cuối', 'Pin', 'Chưa gửi', ''].map((x) => h('th', {}, x)))), devBody);
  const gateSelect = h('select', { name: 'gate', 'aria-label': 'Cổng của thiết bị' });
  const renderGateSelect = () => {
    const cur = gateSelect.value;
    gateSelect.replaceChildren(...gates.map((g) => h('option', { value: g.id }, g.name)));
    if (gates.some((g) => g.id === cur)) gateSelect.value = cur;
  };
  const deviceForm = h('form', { class: 'card row', 'aria-label': 'Thêm thiết bị' },
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, 'Nhãn thiết bị'),
      h('input', { name: 'label', maxlength: 40, placeholder: 'Ví dụ: A-01', required: true })),
    h('label', { class: 'field' }, h('span', { class: 'field-label' }, 'Cổng'), gateSelect),
    h('button', { type: 'submit' }, 'Thêm thiết bị'));
  deviceForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const label = deviceForm.querySelector<HTMLInputElement>('input[name="label"]')!.value.trim();
    if (!label) { hooks.err('Nhập nhãn thiết bị.'); return; }
    if (!gateSelect.value) { hooks.err('Tạo cổng trước, rồi chọn cổng cho thiết bị.'); return; }
    try {
      const r = await api.call<{ deviceId: string; enrollCode: string; expiresAt: string }>('POST', `${B}/devices`, { label, gateId: gateSelect.value });
      showEnroll(label, r.enrollCode, Date.parse(r.expiresAt));
      deviceForm.querySelector<HTMLInputElement>('input[name="label"]')!.value = '';
      await loadDevices();
    } catch (err) { fail(err); }
  });
  const showEnroll = (label: string, code: string, expiresAt: number) => {
    if (tick) clearInterval(tick);
    const left = h('p', { 'data-countdown': true, 'aria-live': 'polite' });
    const paint = () => {
      const ms = expiresAt - Date.now();
      left.textContent = ms > 0 ? `Mã còn hiệu lực: ${mmss(ms)}` : 'Mã đã hết hạn. Thêm thiết bị lại để lấy mã mới.';
      if (ms <= 0 && tick) { clearInterval(tick); tick = undefined; }
    };
    paint();
    tick = setInterval(paint, 1000);
    const qr = enrollQrSvg(code);
    enrollBox.replaceChildren(h('div', { class: 'card', 'data-enroll': true },
      h('h3', {}, `Ghép thiết bị ${label}`),
      h('p', {}, 'Mở ứng dụng soát vé trên điện thoại, chọn "Ghép thiết bị", rồi quét QR hoặc nhập mã. Mã dùng được một lần.'),
      h('p', { class: 'enroll-code', 'data-enroll-code': true, style: 'font-size:2.2rem;font-weight:700;letter-spacing:.2em;font-family:monospace' }, code),
      qr, left,
      h('button', { type: 'button', class: 'secondary', onclick: () => { enrollBox.replaceChildren(); if (tick) clearInterval(tick); tick = undefined; } }, 'Đóng')));
  };
  const renderDevices = (list: Device[]) => {
    const now = Date.now();
    devBody.replaceChildren(...list.map((d) => {
      const on = d.status === 'ACTIVE' && isOnline(d.lastSeenAt, now);
      const live = d.status === 'ACTIVE' || d.status === 'PENDING';
      return h('tr', { 'data-device': d.id },
        h('td', {}, h('span', { 'data-online': on ? 'true' : 'false', title: on ? 'Đang trực tuyến' : 'Không có tín hiệu',
          'aria-label': on ? 'Trực tuyến' : 'Ngoại tuyến', style: `display:inline-block;width:10px;height:10px;border-radius:50%;background:${on ? '#16a34a' : '#9ca3af'}` })),
        h('td', {}, d.label), h('td', {}, d.gateName ?? '—'), h('td', {}, STATUS[d.status] ?? d.status),
        h('td', { class: 'small' }, d.lastSeenAt ? formatVnTime(d.lastSeenAt) : '—'),
        h('td', { class: 'num' }, d.batteryLevel == null ? '—' : `${d.batteryLevel}%`),
        h('td', { class: 'num' }, d.pendingScanCount ?? '—'),
        h('td', {}, live ? h('button', { type: 'button', class: 'secondary danger', 'data-revoke': true, onclick: () =>
          askInPage(devTable, revokeConfirm(d.label), 'Thu hồi', () => void revoke(d), 'revoke') }, 'Thu hồi') : null));
    }));
    if (!list.length) devBody.append(h('tr', {}, h('td', { colspan: 8, class: 'empty' }, 'Chưa có thiết bị nào.')));
  };
  const revoke = async (d: Device) => {
    try { await api.call('POST', `/v1/admin/checkin/devices/${encodeURIComponent(d.id)}/revoke`, { reason: REVOKE_REASON }); hooks.ok(`Đã thu hồi thiết bị ${d.label}.`); await loadDevices(); } catch (e) { fail(e); }
  };
  const loadDevices = async () => {
    try {
      const r = await api.call<{ devices: Device[] }>('GET', `${B}/devices`);
      if (!stopped) renderDevices(r.devices ?? []);
    } catch (e) { fail(e); }
  };

  // ----- live numbers -----
  const statsBox = h('div', { 'data-stats': true, 'aria-live': 'polite' });
  const anomBox = h('div', { 'data-anomalies': true });
  const updated = h('p', { class: 'small muted', 'data-updated': true, role: 'status' });
  const renderStats = (s: Stats) => {
    const errs = Object.entries(s.errors ?? {});
    statsBox.replaceChildren(
      h('p', { class: 'stat-big' }, h('strong', { 'data-checked-in': true }, s.checkedIn), ' / ', h('span', { 'data-valid': true }, s.valid), ' vé đã vào'),
      h('table', { class: 'grid' }, h('thead', {}, h('tr', {}, ...['Cổng', 'Đã vào', 'Lượt quét'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...s.byGate.map((g) => h('tr', {}, h('td', {}, g.name), h('td', { class: 'num' }, g.checkedIn), h('td', { class: 'num' }, g.scans))))),
      h('table', { class: 'grid' }, h('thead', {}, h('tr', {}, ...['Loại vé', 'Đã vào', 'Tổng'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...s.byTicketType.map((t) => h('tr', {}, h('td', {}, t.ticketTypeName ?? '—'), h('td', { class: 'num' }, t.checkedIn), h('td', { class: 'num' }, t.valid))))),
      h('p', { class: 'small muted' }, `15 phút qua: ${(s.scansPerMinute15 ?? []).reduce((n, m) => n + m.count, 0)} lượt quét`),
      ...(errs.length ? [h('p', { class: 'small' }, 'Lượt quét lỗi: ', errs.map(([k, v]) => `${ANOMALY_KIND[k] ?? k} ${v}`).join(' · '))] : []));
  };
  const renderAnomalies = (list: Anomaly[]) => {
    anomBox.replaceChildren(list.length
      ? h('table', { class: 'grid' }, h('thead', {}, h('tr', {}, ...['Loại', 'Thời gian', 'Mã vé', 'Cổng', 'Máy'].map((x) => h('th', {}, x)))),
        h('tbody', {}, ...list.map((a) => h('tr', { 'data-anomaly': a.scanId },
          h('td', {}, ANOMALY_KIND[a.kind] ?? a.kind), h('td', { class: 'small' }, formatVnTime(a.scannedAt)),
          h('td', {}, h('code', {}, a.ticketCode ?? '—')), h('td', {}, a.gateName ?? '—'), h('td', {}, a.deviceLabel ?? '—')))))
      : h('p', { class: 'empty' }, 'Chưa có bất thường.'));
  };
  const poll = async () => {
    timer = undefined;
    if (stopped) return;
    if (!panel.isConnected && ++detached >= DETACHED_ROUNDS) { stop(); return; }
    if (panel.isConnected) detached = 0;
    if (typeof document === 'undefined' || document.visibilityState !== 'hidden') {
      const [s, a, d] = await Promise.allSettled([
        api.call<Stats>('GET', `${B}/stats`), api.call<{ anomalies: Anomaly[] }>('GET', `${B}/anomalies`),
        api.call<{ devices: Device[] }>('GET', `${B}/devices`)]);
      if (stopped) return;
      if (s.status === 'fulfilled') renderStats(s.value);
      if (a.status === 'fulfilled') renderAnomalies(a.value.anomalies ?? []);
      if (d.status === 'fulfilled') renderDevices(d.value.devices ?? []);
      const at = new Date().toLocaleTimeString('vi-VN', { hour12: false, timeZone: 'Asia/Ho_Chi_Minh' });
      const failed = [s, a, d].some((x) => x.status === 'rejected');
      updated.textContent = failed ? `Không tải được số liệu lúc ${at}, đang thử lại` : `Cập nhật lúc ${at}`;
      updated.setAttribute('data-stale', failed ? 'true' : 'false');
      updated.className = failed ? 'small err-text' : 'small muted';
    }
    if (!stopped) timer = setTimeout(() => void poll(), STATS_POLL_MS);
  };
  let detached = 0;

  // ----- csv -----
  const csvBtn = (label: string, path: string, name: string) => h('button', { type: 'button', class: 'secondary', onclick: async (e: Event) => {
    const b = e.currentTarget as HTMLButtonElement;
    b.disabled = true;
    try { save(name, await api.blob(path)); } catch (err) { fail(err); } finally { b.disabled = false; }
  } }, label);

  panel.replaceChildren(
    h('h3', {}, 'Cổng'), gateList,
    h('h3', {}, 'Thiết bị'), deviceForm, enrollBox, devTable,
    h('h3', {}, 'Số liệu trực tiếp'), updated, statsBox,
    h('h3', {}, 'Bất thường'), anomBox,
    h('h3', {}, 'Xuất dữ liệu'),
    h('div', { class: 'row' },
      csvBtn('Tải danh sách khách (CSV)', `/v1/admin/shows/${encodeURIComponent(show.id)}/attendees.csv`, `khach-${show.id}.csv`),
      csvBtn('Tải lịch sử quét (CSV)', `${B}/scans.csv`, `lich-su-quet-${show.id}.csv`)));
  void (async () => { await loadGates(); await poll(); })();
  return { stop };
}
