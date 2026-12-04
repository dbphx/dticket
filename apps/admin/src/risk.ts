// Checkout anti-bot flags (07 §8.1): GET /v1/admin/risk-flags, POST …/{id}/dismiss | …/{id}/action.
// Rules only flag; staff decide. "Bỏ qua" (dismiss): a human, the flag stops counting toward the hold block.
// "Chặn khách" (action): blocks the customer (the admin block flow). Paid orders are never touched here.
import { type AdminApi } from './api.js';
import { h } from './dom.js';
import { errorMessage, formatVnTime } from './format.js';
import { traceHash } from './trace.js';

export interface RiskFlag {
  id: string; customerId: string; customerName: string | null; customerEmail: string | null; customerStatus: string;
  showId: string; orderId: string | null; rule: string; score: number; details: Record<string, unknown>;
  status: 'OPEN' | 'DISMISSED' | 'ACTIONED' | string; createdAt: string; resolvedAt: string | null; resolvedBy: string | null;
  customerScore: number; blocked: boolean;
}

export interface CustomerGroup {
  customerId: string; showId: string; name: string | null; email: string | null; customerStatus: string;
  score: number; blocked: boolean; flags: RiskFlag[];
}

const RULES: Record<string, string> = {
  SUPERHUMAN_CHECKOUT: 'Đặt vé nhanh hơn người thật',
  TYPE_SWEEP: 'Gom mọi loại vé cùng số lượng',
  IP_FANOUT_ORDER: 'Nhiều tài khoản cùng IP',
  DEVICE_FANOUT_ORDER: 'Nhiều tài khoản cùng thiết bị',
  PAYMENT_FANOUT: 'Nhiều tài khoản cùng người trả tiền',
  TURNSTILE_LOWSCORE: 'Không qua kiểm tra bot',
};

const FLAG_STATUS: Record<string, string> = { OPEN: 'Chờ xử lý', DISMISSED: 'Đã bỏ qua', ACTIONED: 'Đã chặn' };

export function ruleLabel(rule: string): string {
  return RULES[rule] ?? rule;
}

export function riskFlagsPath(showId: string, status: string): string {
  const q = new URLSearchParams();
  if (showId) q.set('showId', showId);
  if (status) q.set('status', status);
  const s = q.toString();
  return s ? `/v1/admin/risk-flags?${s}` : '/v1/admin/risk-flags';
}

/** One line on what the rule saw. */
export function flagSummary(f: RiskFlag): string {
  const d = f.details ?? {};
  switch (f.rule) {
    case 'SUPERHUMAN_CHECKOUT': return `Tạo đơn ${String(d.gapMs)} ms sau khi được vào`;
    case 'TYPE_SWEEP': return `${String(d.types)} loại vé, mỗi loại ${String(d.qty)} vé`;
    case 'IP_FANOUT_ORDER': return `IP ${String(d.ip)}: ${String(d.customers)} khách trong ${String(d.windowMin ?? 10)} phút`;
    case 'DEVICE_FANOUT_ORDER': return `Thiết bị ${String(d.deviceHash).slice(0, 16)}…: ${String(d.customers)} khách`;
    case 'PAYMENT_FANOUT': return `${String(d.fingerprint)}: ${String(d.customers)} khách đã trả`;
    case 'TURNSTILE_LOWSCORE': return `Token ${d.reason === 'missing' ? 'thiếu' : 'không hợp lệ'} (chế độ ${String(d.mode)})`;
  }
  return '';
}

/** Flags grouped per (customer, show), highest score first. */
export function groupByCustomer(items: RiskFlag[]): CustomerGroup[] {
  const by = new Map<string, CustomerGroup>();
  for (const f of items) {
    const key = `${f.customerId}|${f.showId}`;
    let g = by.get(key);
    if (!g) {
      g = { customerId: f.customerId, showId: f.showId, name: f.customerName, email: f.customerEmail, customerStatus: f.customerStatus,
        score: f.customerScore, blocked: f.blocked, flags: [] };
      by.set(key, g);
    }
    g.flags.push(f);
  }
  return [...by.values()].sort((a, b) => b.score - a.score || a.customerId.localeCompare(b.customerId));
}

export interface RiskViewHooks {
  /** A flag was decided: reload the list. */
  onChange: () => void;
  confirm: (message: string) => boolean;
  onError: (message: string) => void;
}

/** The flag list with the two buttons per open flag. */
export async function riskFlagsView(api: AdminApi, filter: { showId: string; status: string }, hooks: RiskViewHooks): Promise<HTMLElement> {
  const data = await api.call<{ items: RiskFlag[]; blockScore: number }>('GET', riskFlagsPath(filter.showId, filter.status));
  const groups = groupByCustomer(data.items);
  const decide = async (f: RiskFlag, act: 'dismiss' | 'action', btn: HTMLButtonElement) => {
    if (act === 'action' && !hooks.confirm(`Chặn tài khoản ${f.customerEmail ?? f.customerId}? Khách sẽ không đăng nhập và mua được nữa.`)) return;
    btn.disabled = true;
    try {
      const body = act === 'action' ? { reason: `Cờ chống bot: ${f.rule}` } : {};
      await api.call('POST', `/v1/admin/risk-flags/${f.id}/${act}`, body);
      hooks.onChange();
    } catch (e) {
      btn.disabled = false;
      hooks.onError(errorMessage(e));
    }
  };
  const flagRow = (f: RiskFlag) => {
    const buttons = f.status === 'OPEN'
      ? h('div', { class: 'row' },
        h('button', { type: 'button', class: 'secondary', 'data-act': 'dismiss',
          onclick: (e: Event) => void decide(f, 'dismiss', e.currentTarget as HTMLButtonElement) }, 'Bỏ qua'),
        h('button', { type: 'button', class: 'danger', 'data-act': 'action',
          onclick: (e: Event) => void decide(f, 'action', e.currentTarget as HTMLButtonElement) }, 'Chặn khách'))
      : h('span', { class: 'muted small' }, FLAG_STATUS[f.status] ?? f.status);
    return h('tr', { 'data-flag': f.id },
      h('td', {}, ruleLabel(f.rule), h('div', { class: 'muted small' }, flagSummary(f))),
      h('td', {}, `+${f.score}`),
      h('td', { class: 'small' }, formatVnTime(f.createdAt)),
      h('td', { class: 'small' }, f.orderId ? h('code', {}, f.orderId.slice(0, 8)) : '—'),
      h('td', {}, buttons));
  };
  return h('div', { class: 'risk-list' },
    h('p', { class: 'muted small' }, `Điểm của một khách trên một suất = tổng các cờ đang chờ xử lý trong 24 giờ. Từ ${data.blockScore} điểm, khách không giữ chỗ mới được cho suất đó (đơn đã trả tiền không bị đụng tới).`),
    ...(groups.length ? groups.map((g) => h('section', { class: 'card', 'data-customer': g.customerId },
      h('div', { class: 'show-head' },
        h('div', {},
          h('h3', {}, g.name ?? g.email ?? g.customerId),
          h('div', { class: 'muted small' }, `${g.email ?? ''} · suất ${g.showId.slice(0, 8)} · tài khoản ${g.customerStatus === 'locked' ? 'đã chặn' : g.customerStatus} · `,
            h('a', { href: traceHash({ kind: 'customerId', q: g.customerId }), 'data-link': 'trace' }, 'Truy vết'))),
        h('div', { class: 'event-stats' },
          h('strong', { class: 'risk-score' }, `${g.score} điểm`),
          g.blocked ? h('span', { class: 'badge badge-cancelled' }, 'Chặn mua') : null)),
      h('table', { class: 'grid' },
        h('thead', {}, h('tr', {}, h('th', {}, 'Luật'), h('th', {}, 'Điểm'), h('th', {}, 'Lúc'), h('th', {}, 'Đơn'), h('th', {}, ''))),
        h('tbody', {}, ...g.flags.map(flagRow)))))
      : [h('p', { class: 'empty' }, 'Không có cờ nào.')]));
}
