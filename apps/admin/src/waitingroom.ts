// The event page's "Phòng chờ" tab (spec 06 §3, §4.1): the event's waiting room is one switch. ON = the event's
// own waiting-room session (queue id = event id) is live: every buyer of this event queues, with no end time;
// OFF = buyers go straight to the checkout. queue-http's admin API (/admin/v1/waiting-room/*, proxied by the
// backoffice listener): GET/POST …/events/{id}[/on|/off]; the settings of a live gate are the session PATCH.
// Pure helpers first (unit-tested), then the view.
import { ApiError, type AdminApi } from './api.js';
import { askInPage, field, h } from './dom.js';
import { errorMessage, formatVnTime } from './format.js';
import { t } from './i18n.js';

export const WR_BASE = '/admin/v1/waiting-room/sessions';
export const WR_GATE = '/admin/v1/waiting-room/events';
/** The live numbers are re-read this often while the tab is on screen. */
export const LIVE_POLL_MS = 3_000;
/** Rounds the poll waits for the tab to reach the page before it gives up. */
export const DETACHED_ROUNDS = 3;

export interface WrSession {
  id: string; epoch: number; state: string; prequeueAt: string; opensAt: string; closesAt: string | null;
  rate: number; maxActive: number | null; burst: number | null; holdBudget: number; admissionTtlS: number;
  redeemWindowS: number; hardPause: boolean; messageVi: string | null; eventId: string | null;
}

/** The gate's numbers: zeros while nothing runs in the queue yet. */
export interface GateLive {
  waiting: number; activeAdmissions: number; carried: number; maxActive: number;
  /** Redis could not be read: zeros, but the switch (PG) still works. */
  unavailable?: boolean;
}

/**
 * The queue's health (GO-API-136): the controller leader's view of PG, this API's of Redis, the ticket writers' lag,
 * the hard pause (who set it, why, since when) and, while an automatic pause's cause is healthy, when it resumes.
 */
export interface QueueHealth {
  pg: 'ok' | 'down' | 'unknown';
  redis: 'ok' | 'down';
  writerLagMs: number | null;
  hardPause: { on: boolean; auto: boolean; reason: string | null; since: string | null } | null;
  autoResume: { healthySince: string; resumesAt: string } | null;
}

/** GET …/events/{id}. */
export interface GateState { on: boolean; session: WrSession | null; live: GateLive; health?: QueueHealth }

export function gateLabel(on: boolean): string {
  return on ? t('wr.gateOn') : t('wr.gateOff');
}

/** maxActive as the session runs it (NULL = rate × 300, §4.1). */
export function effectiveMaxActive(s: Pick<WrSession, 'maxActive' | 'rate'>): number {
  return s.maxActive ?? s.rate * 300;
}

/** The three live lines: "Đang chờ: N", "Đang mua: X / max", "qua phòng chờ: A · vào trước khi bật: C". */
export function liveLines(l: GateLive, s: Pick<WrSession, 'maxActive' | 'rate'>): { waiting: string; buying: string; split: string } {
  const max = l.maxActive > 0 ? l.maxActive : effectiveMaxActive(s);
  return {
    waiting: t('wr.waiting', l.waiting),
    buying: t('wr.buying', l.activeAdmissions + l.carried, max),
    split: t('wr.split', l.activeAdmissions, l.carried),
  };
}

export interface GateSettingsInput { maxActive: string; rate: string; burst: string; ttlMin: string }

/**
 * The PATCH body for the settings that changed (maxActive / burst empty = derived by the queue), {} when none
 * did, or the reason the input cannot be sent.
 */
export function settingsPatch(i: GateSettingsInput, s: Pick<WrSession, 'maxActive' | 'rate' | 'burst' | 'admissionTtlS'>):
  { body: Record<string, unknown> } | { error: string } {
  const int = (x: string) => (/^\d+$/.test(x.trim()) ? Number(x.trim()) : NaN);
  const body: Record<string, unknown> = {};
  let maxActive: number | null = null;
  if (i.maxActive.trim()) {
    maxActive = int(i.maxActive);
    if (!(maxActive >= 1)) return { error: t('wr.errMaxActive') };
  }
  const rate = int(i.rate);
  if (!(rate >= 1 && rate <= 2000)) return { error: t('wr.errRate') };
  let burst: number | null = null;
  if (i.burst.trim()) {
    burst = int(i.burst);
    if (!(burst >= 1)) return { error: t('wr.errBurst') };
  }
  const ttl = int(i.ttlMin);
  if (!(ttl >= 1 && ttl <= 1440)) return { error: t('wr.errTtl') };
  if (maxActive !== s.maxActive) body.maxActive = maxActive;
  if (rate !== s.rate) body.rate = rate;
  if (burst !== s.burst) body.burst = burst;
  if (ttl * 60 !== s.admissionTtlS) body.admissionTtlS = ttl * 60;
  return { body };
}

/** "HH:MM:SS" in Vietnam time (UTC+7, no DST). */
export function vnClock(iso: string): string {
  const t = Date.parse(iso);
  if (!Number.isFinite(t)) return '—';
  const d = new Date(t + 7 * 3_600_000);
  const p = (n: number) => String(n).padStart(2, '0');
  return `${p(d.getUTCHours())}:${p(d.getUTCMinutes())}:${p(d.getUTCSeconds())}`;
}

/** The status line's look: ok = calling, warn = paused, err = a dependency is down. */
export type QueueTone = 'ok' | 'warn' | 'err';
export interface QueueStatus { tone: QueueTone; text: string; canResume: boolean }


/** The waiting cause of an automatic pause, in the status line. */
function pauseCause(reason: string | null): string {
  return reason === 'WRITER_LAG' ? t('wr.causeWriter') : t('wr.causePg');
}

/**
 * The status line of a live gate (GO-API-136): "Hàng chờ: Đang gọi số", "Tạm dừng — chờ Postgres ổn định, tự tiếp
 * tục lúc HH:MM:SS", "Tạm dừng thủ công", "Mất kết nối Postgres", … and whether "Tiếp tục gọi số" applies. Without a
 * health block (an older API) the session's own hardPause / state say what they can.
 */
export function queueStatus(h: QueueHealth | null | undefined, s: Pick<WrSession, 'state' | 'hardPause'>): QueueStatus {
  const hp = h ? h.hardPause : s.hardPause ? { on: true, auto: false, reason: null, since: null } : null;
  const paused = !!hp?.on;
  if (h?.pg === 'down') {
    // only the controller's own pause resumes by itself; an admin's stays until someone resumes it
    const tail = !paused ? '' : hp!.auto ? t('wr.pgAutoTail') : t('wr.pgManualTail');
    return { tone: 'err', canResume: paused, text: t('wr.pgDown', tail) };
  }
  if (h?.redis === 'down') return { tone: 'err', canResume: false, text: t('wr.redisDown') };
  if (hp?.on && !hp.auto) return { tone: 'warn', canResume: true, text: t('wr.manual') };
  // no leader report (no controller ticking this queue, or it is recovering): nobody is called and nothing resumes
  // by itself, whatever the session row says
  if (h?.pg === 'unknown') {
    return { tone: 'warn', canResume: paused, text: t('wr.noController') };
  }
  if (hp?.on) {
    const at = h?.autoResume ? t('wr.autoAt', vnClock(h.autoResume.resumesAt)) : '';
    return { tone: 'warn', canResume: true, text: t('wr.paused', pauseCause(hp.reason), at) };
  }
  switch (s.state) {
    case 'PAUSED': return { tone: 'warn', canResume: true, text: t('wr.pausedByOrganizer') };
    case 'ACTIVE': case 'DRAINING': return { tone: 'ok', canResume: false, text: t('wr.calling') };
    default: return { tone: 'ok', canResume: false, text: t('wr.notYet') };
  }
}

/** 409 CAUSE_PERSISTS of `resume`: the ticket writers still lag; resuming now would pause again at once. */
export function causePersistsText(details: Record<string, unknown>): string {
  const s = (v: unknown) => (typeof v === 'number' ? Math.round(v / 1000) : '?');
  return t('wr.causePersists', s(details.writerLagMs), s(details.limitMs));
}

/** The queue's errors in plain words. */
export function wrError(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.code === 'EVENT_NOT_SELLABLE') return t('wr.notSellable');
    if (e.code === 'EVENT_NOT_FOUND') return t('err.EVENT_NOT_FOUND');
    // the waiting room has not seen the event's latest state yet (just created / published; 503, Retry-After: 1)
    if (e.code === 'EVENT_STATE_PENDING') return t('wr.statePending');
    const r = typeof e.details.reason === 'string' ? e.details.reason : '';
    switch (r) {
      case 'GATE_SWITCHING': return t('wr.GATE_SWITCHING');
      case 'RATE_CHANGE_NEEDS_CONFIRM': return t('wr.RATE_CHANGE_NEEDS_CONFIRM');
      case 'BAD_STATE': return t('wr.BAD_STATE');
      case 'CAUSE_PERSISTS': return causePersistsText(e.details);
    }
    if (e.code === 'NOT_FOUND') return t('wr.notFound');
  }
  return errorMessage(e);
}

/** The tab's data: the gate, or why it could not be read. */
export interface WrViewData { gate: GateState | null; error: string | null }

export async function loadGate(api: AdminApi, eventId: string): Promise<WrViewData> {
  try {
    return { gate: await api.call<GateState>('GET', `${WR_GATE}/${encodeURIComponent(eventId)}`), error: null };
  } catch (e) {
    return { gate: null, error: wrError(e) };
  }
}

/** A ticket type as the early-sale check needs it. */
export interface SaleWindow { name: string; saleStartsAt: string }

/** "Vé loại X mở bán trước giờ mở hàng chờ…": informational, never blocks a save (GO-API-58). */
export function earlySaleWarning(name: string): string {
  return t('wr.earlySale', name);
}

/**
 * The ticket types whose sale starts before the gate opens, as warnings (one per name). Switching the gate on
 * opens it at the earliest sale start, so this only happens when a sale start is moved earlier while the gate
 * waits to open: the api refuses the event's orders until then (QUEUE_NOT_OPEN). An open gate (opensAt passed)
 * or none: no warning.
 */
export function earlySaleWarnings(types: SaleWindow[], session: Pick<WrSession, 'state' | 'opensAt'> | null,
  now = Date.now()): string[] {
  if (!session || session.state === 'ENDED') return [];
  const opens = Date.parse(session.opensAt);
  if (!Number.isFinite(opens) || opens <= now) return [];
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

// ---------- view ----------

export interface WrHooks {
  ok: (msg: string) => void;
  err: (msg: string) => void;
  reload: () => void;
}

/** The live numbers box (data-live="waiting|buying|split"). */
export function liveBox(l: GateLive, s: WrSession): HTMLElement {
  if (l.unavailable) return h('p', { class: 'flash flash-warn', 'data-live': 'unavailable' }, t('wr.liveUnavailable'));
  const lines = liveLines(l, s);
  return h('div', { class: 'tiles' },
    h('div', { class: 'tile', 'data-live': 'waiting' }, h('strong', {}, lines.waiting),
      h('small', { class: 'muted' }, t('wr.waitingHint'))),
    h('div', { class: 'tile', 'data-live': 'buying' }, h('strong', {}, lines.buying),
      h('small', { class: 'muted', 'data-live': 'split' }, lines.split)));
}

/** The gate's state in one line (the switch shows ON / OFF; this says when it opens). */
function openLine(s: WrSession): string {
  const opens = Date.parse(s.opensAt);
  return Number.isFinite(opens) && opens > Date.now()
    ? t('wr.opensAt', formatVnTime(s.opensAt))
    : t('wr.noEnd');
}

/**
 * The tab. `stop()` ends the live poll (the page calls it when it navigates away; the poll also stops by itself
 * once the element leaves the document, and skips its rounds while the browser tab is hidden).
 */
export function waitingRoomTab(api: AdminApi, ev: { id: string; status?: string; shows?: { ticketTypes: SaleWindow[] }[] },
  data: WrViewData, hooks: WrHooks): { el: HTMLElement; stop: () => void } {
  const wrap = h('section', { 'aria-label': t('wr.title') });
  let timer: ReturnType<typeof setTimeout> | undefined;
  const stopFns: (() => void)[] = [];
  const stop = () => { if (timer) clearTimeout(timer); timer = undefined; stopFns.forEach((f) => f()); };
  const intro = h('p', { class: 'muted small' }, t('wr.intro1'), t('wr.intro2'));
  if (data.error || !data.gate) {
    wrap.append(intro, h('p', { class: 'flash flash-err', role: 'alert' }, t('wr.readFailed', data.error ?? '')));
    return { el: wrap, stop };
  }
  const gate = data.gate;
  const on = gate.on && !!gate.session;
  const sw = h('button', { type: 'button', role: 'switch', 'aria-checked': on ? 'true' : 'false', class: on ? 'switch on' : 'switch',
    'data-gate': on ? 'on' : 'off' }, gateLabel(on));
  const head = h('section', { class: 'card wr-gate', 'aria-label': t('wr.switchLabel') }, h('div', { class: 'show-head' }, sw));
  sw.addEventListener('click', () => {
    askInPage(head, on ? t('wr.offConfirm') : t('wr.onConfirm'), on ? t('wr.turnOff') : t('wr.turnOn'), () => void flip(), 'gate');
  });
  const flip = async () => {
    sw.disabled = true;
    try {
      await api.call('POST', `${WR_GATE}/${encodeURIComponent(ev.id)}/${on ? 'off' : 'on'}`, {});
      hooks.ok(on ? t('wr.turnedOff') : t('wr.turnedOn'));
      hooks.reload();
    } catch (e) {
      hooks.err(wrError(e));
      // switched elsewhere meanwhile: this switch shows a stale state, read it again
      if (e instanceof ApiError && e.details.reason === 'GATE_SWITCHING') hooks.reload();
      else sw.disabled = false;
    }
  };
  wrap.append(intro, head);
  if (!on || !gate.session) return { el: wrap, stop };

  const s = gate.session;
  head.append(h('p', { class: 'small', 'data-gate-line': true }, openLine(s)));
  const status = h('div', { class: 'wr-status', 'aria-live': 'polite' });
  const showStatus = (health: QueueHealth | undefined, cur: WrSession) => status.replaceChildren(statusLine(api, cur, health, hooks, status));
  showStatus(gate.health, s);
  head.append(status);
  const early = earlySaleNotice((ev.shows ?? []).flatMap((x) => x.ticketTypes), s);
  if (early) wrap.append(early);
  const box = h('div', { class: 'live-box', 'aria-live': 'polite' }, liveBox(gate.live, s));
  wrap.append(h('section', { class: 'card', 'aria-label': t('wr.liveLabel') }, h('h3', {}, t('wr.live')), box));
  wrap.append(settingsForm(api, s, hooks));

  // one GET at a time: the next round is armed only after the answer, so a slow answer never lands on top of a
  // newer one; it stops once the tab has left the page (or never reached it within DETACHED_ROUNDS rounds)
  let shown = false;
  let detached = 0;
  let stopped = false;
  const arm = () => { if (!stopped) timer = setTimeout(() => void poll(), LIVE_POLL_MS); };
  const poll = async () => {
    timer = undefined;
    if (box.isConnected) { shown = true; detached = 0; } else if (shown || ++detached >= DETACHED_ROUNDS) { stop(); return; } else { arm(); return; }
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') { arm(); return; }
    try {
      const g = await api.call<GateState>('GET', `${WR_GATE}/${encodeURIComponent(ev.id)}`);
      if (stopped) return;
      if (!g.on || !g.session || g.session.id !== s.id) { stop(); hooks.reload(); return; } // switched elsewhere
      box.replaceChildren(liveBox(g.live, s));
      showStatus(g.health, g.session);
    } catch {
      /* next round */
    }
    arm();
  };
  stopFns.push(() => { stopped = true; });
  arm();
  return { el: wrap, stop };
}

/**
 * The status line (data-wr-status = ok | warn | err) and, while paused, "Tiếp tục gọi số" (the `resume` action). A 409
 * CAUSE_PERSISTS asks in the page (anchored on `anchor`, which outlives the poll's redraws) before forcing it.
 */
export function statusLine(api: AdminApi, s: WrSession, health: QueueHealth | undefined, hooks: WrHooks, anchor: HTMLElement): HTMLElement {
  const st = queueStatus(health, s);
  const line = h('div', { class: `flash flash-${st.tone} row`, role: 'status', 'data-wr-status': st.tone },
    h('strong', {}, st.text));
  if (!st.canResume) return line;
  const btn = h('button', { type: 'button', 'data-wr-resume': true }, t('wr.resume'));
  const resume = async (force: boolean) => {
    btn.disabled = true;
    try {
      await api.call('POST', `${WR_BASE}/${s.id}/actions/resume`, force ? { force: true } : {});
    } catch (e) {
      btn.disabled = false;
      if (!force && e instanceof ApiError && e.details.reason === 'CAUSE_PERSISTS') {
        askInPage(anchor, causePersistsText(e.details), t('wr.resumeAnyway'), () => void resume(true), 'wr-resume');
        return;
      }
      hooks.err(wrError(e));
      return;
    }
    hooks.ok(t('wr.resumed'));
    hooks.reload();
  };
  btn.addEventListener('click', () => void resume(false));
  line.append(btn);
  return line;
}

function settingsForm(api: AdminApi, s: WrSession, hooks: WrHooks): HTMLElement {
  const maxActive = h('input', { name: 'maxActive', type: 'number', min: 1, value: s.maxActive ?? '', placeholder: t('wr.auto', s.rate * 300) });
  const rate = h('input', { name: 'rate', type: 'number', min: 1, max: 2000, value: s.rate });
  const burst = h('input', { name: 'burst', type: 'number', min: 1, value: s.burst ?? '', placeholder: t('wr.autoPlain') });
  const ttl = h('input', { name: 'ttlMin', type: 'number', min: 1, max: 1440, value: Math.round(s.admissionTtlS / 60) });
  const form = h('form', { class: 'card wr-edit', 'aria-label': t('wr.settingsLabel') },
    h('h3', {}, t('wr.settings')),
    h('div', { class: 'cols' },
      field(t('wr.maxActive'), maxActive, t('wr.maxActiveHint')),
      field(t('wr.rate'), rate, t('wr.rateHint')),
      field(t('wr.burst'), burst, t('wr.burstHint')),
      field(t('wr.ttl'), ttl, t('wr.ttlHint'))),
    h('button', { type: 'submit' }, t('wr.save')));
  const send = async (b: Record<string, unknown>) => {
    try {
      await api.call('PATCH', `${WR_BASE}/${s.id}`, b);
    } catch (err) {
      if (err instanceof ApiError && err.details.reason === 'RATE_CHANGE_NEEDS_CONFIRM' && b.confirm !== true) {
        askInPage(form, t('wr.rateAsk', String(err.details.from), String(err.details.to)),
          t('wr.changeAnyway'), () => void send({ ...b, confirm: true }), 'rate-confirm');
        return;
      }
      hooks.err(wrError(err));
      return;
    }
    hooks.ok(t('wr.saved'));
    hooks.reload();
  };
  form.addEventListener('submit', (e) => {
    e.preventDefault();
    const r = settingsPatch({ maxActive: maxActive.value, rate: rate.value, burst: burst.value, ttlMin: ttl.value }, s);
    if ('error' in r) { hooks.err(r.error); return; }
    if (!Object.keys(r.body).length) { hooks.ok(t('wr.nothing')); return; }
    void send(r.body);
  });
  return form;
}
