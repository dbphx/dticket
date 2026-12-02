// The check-in PWA: enroll once with the code from the backoffice, bootstrap the show, then scan with or without
// network. Scans are decided on the device (scan.ts), written to IndexedDB at once and uploaded in the background.
import './style.css';
import { parse } from '@dticket/qr';
import { ApiError, DeviceApi, NetworkError, enroll, generateDeviceKey, sha256Hex, b64urlDecode } from './api.js';
import { SAVE_FAILED, commitScan } from './commit.js';
import { Camera } from './camera.js';
import { APP_VERSION } from './config.js';
import { Debounce, decide, decideManual, normalizeCode, uuidv7, type Ctx, type Result } from './scan.js';
import { idbStore, openDb, type Store } from './store.js';
import { Clock, Syncer, TicketIndex } from './sync.js';
import type { DeviceInfo, GateRec, KeyRec, LocalScan, OutScan, TicketRec } from './types.js';
import { ResultView, beep, fmtClock, h, syncLevel } from './ui.js';

const ENROLL_PREFIX = 'DTENROLL:';
const LOCAL_KEEP_MS = 24 * 3600_000;
const LOOKUP_TIMEOUT_MS = 800;

class App {
  private store!: Store;
  private clock = new Clock();
  private index = new TicketIndex();
  private newId = uuidv7();
  private debounce = new Debounce(3000);
  private device: DeviceInfo | null = null;
  private syncer: Syncer | null = null;
  private api: DeviceApi | null = null;
  private gate: GateRec | null = null;
  private gates: GateRec[] = [];
  private keys = new Map<number, Uint8Array>();
  private camera: Camera | null = null;
  private result!: ResultView;
  private queue: Promise<unknown> = Promise.resolve();
  private tick: ReturnType<typeof setInterval> | null = null;
  private revokedRetry: ReturnType<typeof setInterval> | null = null;
  private root = document.getElementById('app')!;
  private video = h('video', { playsinline: true, muted: true, autoplay: true });
  private camNote = h('div', { class: 'cam-note', hidden: true });

  async boot(): Promise<void> {
    this.store = idbStore(await openDb());
    void navigator.storage?.persist?.().catch(() => undefined);
    this.clock.offsetMs = (await this.store.getMeta<number>('offsetMs')) ?? 0;
    const device = await this.store.getMeta<DeviceInfo>('device');
    const key = await this.store.getMeta<CryptoKey>('cryptoKey');
    if (device && key) await this.startShift(device, key);
    else this.showEnroll();
    document.addEventListener('visibilitychange', () => { if (!document.hidden) void this.camera?.relock(); });
  }

  // ------------------------------------------------------------------ enroll

  private showEnroll(message = ''): void {
    this.stopShift();
    if (this.revokedRetry) clearInterval(this.revokedRetry);
    this.revokedRetry = null;
    document.body.dataset.screen = 'enroll';
    const err = h('p', { id: 'enroll-error', role: 'alert' }, message);
    const input = h('input', { id: 'enroll-code', autocomplete: 'off', autocapitalize: 'characters', spellcheck: 'false', inputmode: 'text', 'aria-label': 'Mã ghép máy', maxlength: '24' });
    const btn = h('button', { class: 'primary', type: 'submit' }, 'Ghép máy');
    const form = h('form', { onsubmit: (e: Event) => {
      e.preventDefault();
      void this.enrollWith(input.value, err, btn);
    } }, h('label', {}, 'Mã ghép máy', input), btn);
    this.root.replaceChildren(h('main', { id: 'enroll' },
      h('h1', {}, 'Ghép máy soát vé'),
      h('p', {}, 'Quét mã QR ghép máy trong trang quản trị, hoặc nhập mã 8 ký tự.'),
      h('div', { class: 'viewport', style: 'flex:none;height:240px' }, this.video, this.camNote),
      form, err));
    this.camera = new Camera(this.video, { onText: (t) => this.onCameraText(t), onIdle: () => this.camIdle() });
    void this.startCamera();
  }

  private async enrollWith(raw: string, err: HTMLElement, btn: HTMLButtonElement): Promise<void> {
    const code = normalizeCode(raw.trim().replace(/^DTENROLL:/i, ''));
    if (!code) {
      err.textContent = 'Nhập mã ghép máy (8 ký tự).';
      return;
    }
    btn.disabled = true;
    err.textContent = '';
    try {
      const pair = await generateDeviceKey();
      const a = await enroll(code, pair.publicKey, APP_VERSION);
      const device: DeviceInfo = { token: a.deviceToken, deviceId: a.device.id, label: a.device.label, showId: a.show.id, enrolledAt: Date.now() };
      await this.store.wipe();
      await this.store.setMeta('device', device);
      await this.store.setMeta('cryptoKey', pair.privateKey);
      if (a.gate) await this.store.setMeta('gate', a.gate);
      const t = Date.parse(a.serverTime);
      if (!Number.isNaN(t)) {
        this.clock.offsetMs = t - Date.now();
        await this.store.setMeta('offsetMs', this.clock.offsetMs);
      }
      this.camera?.stop();
      await this.startShift(device, pair.privateKey);
    } catch (e) {
      btn.disabled = false;
      err.textContent = e instanceof ApiError
        ? (e.code === 'ENROLL_CODE_INVALID' ? 'Mã ghép máy không đúng hoặc đã hết hạn.' : e.code === 'RATE_LIMITED' ? 'Thử quá nhiều lần, chờ 1 phút rồi thử lại.' : `Không ghép được máy (${e.code}).`)
        : e instanceof NetworkError ? 'Không kết nối được máy chủ.' : 'Không ghép được máy.';
    }
  }

  // ------------------------------------------------------------------ shift

  private ctx(): Ctx {
    const online = this.syncer?.state.online ?? false;
    const api = this.api;
    return {
      showId: this.device!.showId, gate: this.gate, gates: this.gates, keys: this.keys,
      byId: (id) => this.index.byId(id), byCode: (c) => this.index.byCode(c),
      fetchTicket: online && api ? async (id) => ((await api.request('GET', `/v1/checkin/tickets/${id}`, undefined, { timeoutMs: LOOKUP_TIMEOUT_MS })).json?.ticket ?? null) : undefined,
      fetchByCode: online && api ? async (c) => ((await api.request('GET', `/v1/checkin/lookup?code=${encodeURIComponent(c)}`, undefined, { timeoutMs: 5_000 })).json?.ticket ?? null) : undefined,
    };
  }

  private async loadConfig(): Promise<void> {
    this.gate = (await this.store.getMeta<GateRec | null>('gate')) ?? null;
    this.gates = (await this.store.getMeta<GateRec[]>('gates')) ?? [];
    const keys: KeyRec[] = await this.store.getKeys();
    this.keys = new Map(keys.filter((k) => k.status !== 'REVOKED').map((k) => [k.kid, b64urlDecode(k.publicKey)]));
  }

  private async startShift(device: DeviceInfo, key: CryptoKey): Promise<void> {
    this.device = device;
    this.api = new DeviceApi({ token: device.token, key, now: () => this.clock.now() });
    this.index.load(await this.store.allTickets());
    await this.loadConfig();
    void this.store.pruneLocal(Date.now() - LOCAL_KEEP_MS);

    document.body.dataset.screen = 'scan';
    const bar = h('header', { id: 'bar' },
      h('span', { class: 'gate', id: 'gate-name' }), h('span', { id: 'sync-status' }), h('span', { id: 'pending' }), h('span', { id: 'net' }), h('span', { class: 'grow' }),
      h('span', { id: 'device-label' }, device.label));
    const banner = h('div', { id: 'banner', hidden: true });
    const counts = h('div', { id: 'counts' });
    const torch = h('button', { id: 'torch', type: 'button', hidden: true }, 'Đèn');
    const resultEl = h('div', { id: 'result', role: 'alert', hidden: true },
      h('h1', { 'data-r': 'title' }), h('p', { 'data-r': 'detail' }), h('small', { 'data-r': 'code' }));
    this.root.replaceChildren(bar,
      h('main', { id: 'scan' }, h('div', { class: 'viewport' }, this.video, h('div', { class: 'frame' }), this.camNote), banner, counts,
        h('nav', { class: 'actions' }, torch,
          h('button', { id: 'manual', type: 'button', onclick: () => this.openManual() }, 'Nhập mã'),
          h('button', { id: 'history', type: 'button', onclick: () => void this.openHistory() }, 'Lịch sử'))),
      resultEl);
    this.result = new ResultView(resultEl);

    this.syncer = new Syncer({
      api: this.api, store: this.store, index: this.index, clock: this.clock, appVersion: APP_VERSION,
      battery: async () => {
        try {
          const b = await (navigator as unknown as { getBattery?: () => Promise<{ level: number }> }).getBattery?.();
          return b ? Math.round(b.level * 100) : null;
        } catch { return null; }
      },
      onRevoked: () => { this.showEnroll('Thiết bị đã bị thu hồi. Các lượt quét đã gửi lên máy chủ; dữ liệu trên máy đã được xoá.'); },
      onRevokedPending: (n) => { this.showRevokedPending(n); },
      onChange: (e) => {
        if (e === 'gate' || e === 'keys') void this.loadConfig().then(() => this.paint());
        this.paint();
        if (e === 'state') this.checkConflicts();
      },
    });
    // first start: the whole show must be on the device before scanning
    if (!(await this.store.getMeta('syncSeq'))) {
      this.setBanner('Đang tải danh sách vé…');
      let ok = await this.syncer.bootstrap();
      while (!ok && this.device) {
        this.setBanner('Chưa tải được danh sách vé — kiểm tra mạng. Đang thử lại…');
        await new Promise((r) => setTimeout(r, 3000));
        ok = await this.syncer.bootstrap();
      }
      if (!this.device) return;
      await this.loadConfig();
      this.setBanner('');
    } else {
      this.syncer.state.lastSyncAt = (await this.store.getMeta<number>('lastSyncAt')) ?? null;
    }
    await this.syncer.loadUnsent();
    this.syncer.start();
    this.tick = setInterval(() => this.paint(), 1000);
    this.camera = new Camera(this.video, { onText: (t) => this.onCameraText(t), onIdle: () => this.camIdle() });
    torch.addEventListener('click', () => { void this.camera?.setTorch(torch.dataset.on !== '1').then((ok) => { if (ok) torch.dataset.on = torch.dataset.on === '1' ? '0' : '1'; }); });
    this.viewportTap();
    await this.startCamera();
    torch.hidden = !this.camera.torchSupported;
    this.paint();
  }

  /**
   * Revoked / expired with scans the server has not got yet: a blocking screen, nothing wiped. The hand-over is
   * retried every 10 s and by the button; when it gets through the device is wiped (onRevoked → enroll screen).
   * A reload comes back here too (the first call answers DEVICE_REVOKED again).
   */
  private showRevokedPending(n: number): void {
    const text = `Thiết bị đã bị thu hồi — còn ${n} lượt quét chưa gửi.`;
    const existing = document.getElementById('revoked-pending');
    if (existing && document.body.dataset.screen === 'revoked') {
      existing.textContent = text;
      return;
    }
    const syncer = this.syncer;
    this.stopShift();
    if (!syncer) return;
    document.body.dataset.screen = 'revoked';
    const btn = h('button', { class: 'primary', type: 'button', onclick: () => { void syncer.revoke(); } }, 'Gửi lại ngay');
    this.root.replaceChildren(h('main', { id: 'revoked' },
      h('h1', {}, 'Thiết bị đã bị thu hồi'),
      h('p', { id: 'revoked-pending', role: 'alert' }, text),
      h('p', {}, 'Không quét thêm được. Giữ máy mở và có mạng: các lượt quét còn lại sẽ tự gửi lên máy chủ, sau đó dữ liệu trên máy mới được xoá. Không xoá dữ liệu trình duyệt, không gỡ ứng dụng.'),
      btn));
    if (this.revokedRetry) clearInterval(this.revokedRetry);
    this.revokedRetry = setInterval(() => { void syncer.revoke(); }, 10_000);
  }

  private stopShift(): void {
    this.syncer?.stop();
    this.syncer = null;
    this.camera?.stop();
    this.camera = null;
    if (this.tick) clearInterval(this.tick);
    this.tick = null;
    this.device = null;
    this.api = null;
  }

  private viewportTap(): void {
    this.video.parentElement?.addEventListener('click', () => { if (this.camera && !this.camera.running) void this.startCamera(); });
  }

  private async startCamera(): Promise<void> {
    if (!this.camera) return;
    const r = await this.camera.start();
    this.camNote.hidden = r === 'ok';
    if (r === 'denied') this.camNote.textContent = 'Không mở được camera. Cho phép camera cho trang này, hoặc dùng "Nhập mã".';
    else if (r === 'unsupported') this.camNote.textContent = 'Trình duyệt không hỗ trợ camera (cần HTTPS). Dùng "Nhập mã".';
  }

  private camIdle(): void {
    this.camNote.hidden = false;
    this.camNote.textContent = 'Camera đã tắt để tiết kiệm pin. Chạm để bật lại.';
  }

  private paint(): void {
    const st = this.syncer?.state;
    if (!st || document.body.dataset.screen !== 'scan') return;
    const q = (id: string) => document.getElementById(id);
    const gate = q('gate-name');
    if (gate) gate.textContent = this.gate?.name ?? 'Chưa gán cổng';
    const sync = q('sync-status');
    if (sync) {
      const level = syncLevel(this.clock.now(), st.lastSyncAt);
      sync.textContent = st.lastSyncAt === null ? 'Chưa đồng bộ' : `Đồng bộ lúc ${fmtClock(st.lastSyncAt)}`;
      sync.dataset.level = level;
    }
    const pending = q('pending');
    if (pending) {
      pending.textContent = st.pending > 0 ? `${st.pending} quét chờ gửi` : 'Đã gửi hết';
      if (st.unsent > 0) this.setBanner(`Có lượt quét không gửi được (${st.unsent})`, 'unsent');
      else if (document.getElementById('banner')?.dataset.kind === 'unsent') this.setBanner('');
      pending.dataset.count = String(st.pending);
    }
    const net = q('net');
    if (net) {
      net.textContent = st.online ? 'Có mạng' : 'Mất mạng';
      net.dataset.online = String(st.online);
    }
    const c = this.index.counts();
    const counts = q('counts');
    if (counts) {
      counts.textContent = `Đã vào ${c.checkedIn} / ${c.checkedIn + c.valid} vé`;
      counts.dataset.checkedIn = String(c.checkedIn);
    }
    if (Math.abs(this.clock.offsetMs) > 120_000) this.setBanner(`Đồng hồ máy lệch ${Math.round(Math.abs(this.clock.offsetMs) / 60_000)} phút so với máy chủ.`);
    else if (document.getElementById('banner')?.dataset.kind === 'clock') this.setBanner('');
  }

  private setBanner(text: string, kind = ''): void {
    const b = document.getElementById('banner');
    if (!b) return;
    b.hidden = text === '';
    b.textContent = text;
    if (kind) b.dataset.kind = kind;
    else delete b.dataset.kind;
    if (text.startsWith('Đồng hồ')) b.dataset.kind = 'clock';
  }

  /** The server decided another device checked the ticket in first: tell staff at once (spec 03 §4.5). */
  private checkConflicts(): void {
    const st = this.syncer?.state;
    if (!st || st.syncing || st.conflicts.length === 0) return;
    const c = st.conflicts.shift()!;
    const t = this.index.byId(c.ticketId);
    const where = t?.checkedInGateName ? ` với ${t.checkedInGateName}${t.checkedInAt ? ` lúc ${fmtClock(Date.parse(t.checkedInAt)).slice(0, 5)}` : ''}` : '';
    this.setBanner(`Vé ${t?.code ?? c.ticketId} vừa được xác định là trùng${where}`, 'dup');
    beep(2);
  }

  // ------------------------------------------------------------------ scanning

  private onCameraText(text: string): void {
    if (text.startsWith(ENROLL_PREFIX) && document.body.dataset.screen === 'enroll') {
      const input = document.getElementById('enroll-code') as HTMLInputElement | null;
      if (input) input.value = text.slice(ENROLL_PREFIX.length);
      void this.enrollWith(text, document.getElementById('enroll-error')!, document.querySelector<HTMLButtonElement>('#enroll button')!);
      return;
    }
    if (document.body.dataset.screen !== 'scan' || this.result.blocking) return;
    void this.handleText(text);
  }

  /** Serialised: two frames of one ticket never decide against the same state. Resolves once the scan is on screen and stored. */
  handleText(text: string): Promise<void> {
    if (document.body.dataset.screen === 'enroll') {
      this.onCameraText(text); // an enroll QR (DTENROLL:code)
      return Promise.resolve();
    }
    const run = this.queue.then(() => this.scanText(text)).catch((e) => console.error('scan failed', e));
    this.queue = run;
    return run;
  }

  private async scanText(text: string): Promise<void> {
    if (!this.device) return;
    const p = parse(text);
    const key = p.ok ? p.payload.ticketId : `raw:${text}`;
    if (this.debounce.ignore(key, Date.now())) return;
    const r = await decide(text, this.ctx());
    await this.finish(r, 'QR', text);
  }

  /** Writes the scan first, then shows the result: a scan that could not be saved is never admitted (commit.ts). */
  private async finish(r: Result, method: 'QR' | 'MANUAL_CODE', rawText: string | null): Promise<void> {
    const now = this.clock.now();
    const c = await commitScan({
      r, method, rawText, nowMs: now, scanId: this.newId(now), gate: this.gate, deviceLabel: this.device!.label,
      offsetMs: this.clock.offsetMs, wasOffline: !(this.syncer?.state.online ?? false), store: this.store, index: this.index,
    });
    if (!c.ok) {
      this.result.show(SAVE_FAILED);
      beep(2);
      return;
    }
    this.result.show(r);
    beep(r.kind === 'OK' ? 1 : 2);
    this.paint();
    this.syncer?.kick();
  }

  // ------------------------------------------------------------------ manual code, history

  private sheet(title: string, ...kids: Node[]): HTMLElement {
    const el = h('div', { class: 'sheet', role: 'dialog', 'aria-label': title },
      h('h2', {}, title), ...kids, h('button', { type: 'button', 'data-close': '', onclick: () => el.remove() }, 'Đóng'));
    this.root.append(el);
    return el;
  }

  private openManual(): void {
    const input = h('input', { id: 'manual-code', autocomplete: 'off', autocapitalize: 'characters', spellcheck: 'false', 'aria-label': 'Mã vé' });
    const out = h('div', { id: 'manual-out' });
    const go = h('button', { class: 'primary', type: 'submit' }, 'Tra mã');
    const form = h('form', { class: 'row', onsubmit: (e: Event) => { e.preventDefault(); void lookup(); } }, input, go);
    const sheet = this.sheet('Nhập mã vé', form, out);
    const lookup = async () => {
      out.replaceChildren();
      const online = this.syncer?.state.online ?? false;
      const r = await decideManual(input.value, this.ctx(), { online });
      if (r.kind !== 'OK') {
        sheet.remove();
        this.result.show(r, r.ticket?.code ?? null);
        beep(2);
        return;
      }
      const confirm = h('button', { class: 'primary', type: 'button', id: 'manual-confirm', onclick: () => {
        sheet.remove();
        void this.finish({ ...r, needsConfirm: false }, 'MANUAL_CODE', null);
      } }, 'Cho vào');
      if (r.unsynced) out.append(h('div', { class: 'warn' }, 'Dữ liệu chưa đồng bộ — kiểm tra kỹ'));
      out.append(h('div', { class: 'card', 'data-tone': r.tone }, h('strong', {}, `${r.title} · ${r.ticket?.code ?? ''}`), h('div', {}, r.detail)), confirm);
    };
    input.focus();
  }

  private async openHistory(): Promise<void> {
    const [local, rejected] = await Promise.all([this.store.local(Date.now() - LOCAL_KEEP_MS), this.store.rejected()]);
    const pending = (await this.store.outbox()).length;
    this.sheet('Lịch sử quét',
      h('p', { id: 'history-pending' }, `${pending} quét chờ gửi`),
      h('h2', {}, `Bị từ chối (${rejected.length})`),
      h('ul', { id: 'rejected-list' }, ...rejected.map((r) => h('li', { class: 'bad', 'data-scan': r.id }, h('span', {}, r.code ?? r.scan.ticketId ?? r.id), h('span', {}, r.reason)))),
      h('h2', {}, 'Máy này, 24 giờ gần nhất'),
      h('ul', { id: 'local-list' }, ...local.slice(-100).reverse().map((l) => h('li', { 'data-scan': l.id }, h('span', {}, `${fmtClock(l.at)} ${l.code ?? ''}`), h('span', {}, l.result)))));
  }
}

const app = new App();
void app.boot();

// e2e only: the production bundle has neither this hook nor the flag that sets it (test/bundle.test.ts)
if (import.meta.env.MODE !== 'production' || __DT_TEST_HOOK__) {
  (window as unknown as { __dtScan: (text: string) => Promise<void> }).__dtScan = (text) => app.handleText(text);
}

if ('serviceWorker' in navigator && import.meta.env.PROD) {
  void navigator.serviceWorker.register('/checkin/sw.js', { scope: '/checkin/' }).catch(() => undefined);
}
