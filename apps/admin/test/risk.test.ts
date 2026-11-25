import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { errorMessage } from '../src/format.js';
import { type RiskFlag, flagSummary, groupByCustomer, riskFlagsPath, riskFlagsView, ruleLabel } from '../src/risk.js';

function memStorage(): Storage {
  const m = new Map<string, string>();
  return {
    get length() { return m.size; },
    clear: () => m.clear(),
    getItem: (k) => m.get(k) ?? null,
    key: (i) => [...m.keys()][i] ?? null,
    removeItem: (k) => { m.delete(k); },
    setItem: (k, v) => { m.set(k, v); },
  };
}

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });

const SHOW = '11111111-1111-4111-8111-111111111111';
const A = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const B = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';

function flag(id: string, customerId: string, rule: string, score: number, customerScore: number, extra: Partial<RiskFlag> = {}): RiskFlag {
  return {
    id, customerId, customerName: `Khách ${customerId.slice(0, 1)}`, customerEmail: `${customerId.slice(0, 1)}@x.vn`, customerStatus: 'active',
    showId: SHOW, orderId: null, rule, score, details: {}, status: 'OPEN', createdAt: '2026-11-25T03:00:00Z', resolvedAt: null,
    resolvedBy: null, customerScore, blocked: customerScore >= 80, ...extra,
  };
}

describe('risk flags helpers', () => {
  it('builds the list path with filters', () => {
    expect(riskFlagsPath('', '')).toBe('/v1/admin/risk-flags');
    expect(riskFlagsPath(SHOW, 'OPEN')).toBe(`/v1/admin/risk-flags?showId=${SHOW}&status=OPEN`);
    expect(riskFlagsPath('', 'DISMISSED')).toBe('/v1/admin/risk-flags?status=DISMISSED');
  });

  it('labels every rule in Vietnamese and keeps unknown ones', () => {
    for (const r of ['SUPERHUMAN_CHECKOUT', 'TYPE_SWEEP', 'IP_FANOUT_ORDER', 'DEVICE_FANOUT_ORDER', 'PAYMENT_FANOUT', 'TURNSTILE_LOWSCORE']) {
      expect(ruleLabel(r)).not.toBe(r);
    }
    expect(ruleLabel('NEW_RULE')).toBe('NEW_RULE');
  });

  it('summarises details', () => {
    expect(flagSummary(flag('1', A, 'SUPERHUMAN_CHECKOUT', 40, 40, { details: { gapMs: 180 } }))).toContain('180 ms');
    expect(flagSummary(flag('1', A, 'IP_FANOUT_ORDER', 30, 30, { details: { ip: '1.2.3.4', customers: 7 } }))).toContain('1.2.3.4');
    expect(flagSummary(flag('1', A, 'TYPE_SWEEP', 20, 20, { details: { types: 3, qty: 2 } }))).toContain('3');
  });

  it('groups by customer and show, highest score first', () => {
    const groups = groupByCustomer([
      flag('1', A, 'TYPE_SWEEP', 20, 20),
      flag('2', B, 'SUPERHUMAN_CHECKOUT', 40, 90),
      flag('3', B, 'DEVICE_FANOUT_ORDER', 50, 90),
    ]);
    expect(groups.map((g) => g.customerId)).toEqual([B, A]);
    expect(groups[0]!.flags).toHaveLength(2);
    expect(groups[0]!.score).toBe(90);
    expect(groups[0]!.blocked).toBe(true);
  });
});

describe('risk flags view', () => {
  it('lists the score per customer and dismisses / acts on a flag', async () => {
    const calls: [string, string, unknown][] = [];
    const items = [flag('f1', B, 'SUPERHUMAN_CHECKOUT', 40, 90), flag('f2', B, 'DEVICE_FANOUT_ORDER', 50, 90)];
    const fetch = vi.fn(async (url: string, init?: RequestInit) => {
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      calls.push([init?.method ?? 'GET', url, body]);
      if (url.startsWith('/v1/admin/risk-flags?') || url === '/v1/admin/risk-flags') return json(200, { items, blockScore: 80 });
      if (url.endsWith('/dismiss')) return json(200, { ...items[0], status: 'DISMISSED' });
      if (url.endsWith('/action')) return json(200, { ...items[1], status: 'ACTIONED', customerStatus: 'locked' });
      return json(404, { error: { code: 'NOT_FOUND' } });
    });
    const api = new AdminApi({ storage: memStorage(), fetch: fetch as unknown as typeof globalThis.fetch });
    const changed = vi.fn();
    const el = await riskFlagsView(api, { showId: SHOW, status: 'OPEN' }, { onChange: changed, confirm: () => true, onError: () => {} });
    document.body.replaceChildren(el);

    const group = el.querySelector(`[data-customer="${B}"]`)!;
    expect(group.textContent).toContain('90');
    expect(group.textContent).toContain('Chặn mua');
    expect(el.querySelectorAll('[data-flag]')).toHaveLength(2);

    (el.querySelector('[data-flag="f1"] button[data-act="dismiss"]') as HTMLButtonElement).click();
    await vi.waitFor(() => expect(changed).toHaveBeenCalledTimes(1));
    expect(calls).toContainEqual(['POST', '/v1/admin/risk-flags/f1/dismiss', {}]);

    (el.querySelector('[data-flag="f2"] button[data-act="action"]') as HTMLButtonElement).click();
    await vi.waitFor(() => expect(changed).toHaveBeenCalledTimes(2));
    expect(calls).toContainEqual(['POST', '/v1/admin/risk-flags/f2/action', { reason: 'Cờ chống bot: DEVICE_FANOUT_ORDER' }]);
  });

  it('does not act when the confirmation is refused, and decided flags have no buttons', async () => {
    const items = [flag('f1', A, 'TYPE_SWEEP', 20, 20), flag('f2', A, 'TURNSTILE_LOWSCORE', 20, 20, { status: 'DISMISSED' })];
    const fetch = vi.fn(async () => json(200, { items, blockScore: 80 }));
    const api = new AdminApi({ storage: memStorage(), fetch: fetch as unknown as typeof globalThis.fetch });
    const el = await riskFlagsView(api, { showId: '', status: '' }, { onChange: () => {}, confirm: () => false, onError: () => {} });
    (el.querySelector('[data-flag="f1"] button[data-act="action"]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(el.querySelector('[data-flag="f2"] button')).toBeNull();
  });
});

describe('error messages', () => {
  it('has Vietnamese text for the risk flag codes', async () => {
    const { ApiError } = await import('../src/api.js');
    expect(errorMessage(new ApiError(409, 'RISK_FLAG_NOT_OPEN'))).not.toContain('RISK_FLAG_NOT_OPEN');
    expect(errorMessage(new ApiError(404, 'RISK_FLAG_NOT_FOUND'))).not.toContain('RISK_FLAG_NOT_FOUND');
  });
});
