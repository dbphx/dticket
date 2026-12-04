import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it, vi } from 'vitest';
import { BotCheck, MOCK_TURNSTILE_TOKEN, TOKEN_WAIT_MS, TURNSTILE_UNAVAILABLE_TOKEN, botCheckLine, isBotCheckFailed, type BotCheckPhase, type TokenSource } from '../src/bot-check.js';
import { WrApiError } from '../src/queue-client.js';
import { errorText } from '../src/errors.js';
import { EN, VI } from '../src/i18n.js';
import type { RedeemResp } from '../src/types.js';

/** A widget handing out tok-1, tok-2… (or failing with `fail`), recording resets. */
class FakeWidget implements TokenSource {
  n = 0;
  resets = 0;
  fail: string | null = null;
  waits: Array<number | undefined> = [];
  constructor(readonly enabled = true, private readonly prefix = 'tok') {}
  async ready(): Promise<void> {}
  async token(timeoutMs?: number): Promise<string | undefined> {
    this.waits.push(timeoutMs);
    if (this.fail) throw new Error(this.fail);
    return `${this.prefix}-${++this.n}`;
  }
  reset(): void { this.resets++; }
}

const ok: RedeemResp = { admission: 'adm', expiresAt: '2026-12-04T10:00:00Z' };
const refused = (reason?: string) => new WrApiError(403, 'BOT_CHECK_FAILED', reason ? { reason } : {});

describe('BotCheck: a Turnstile token before the queue (GO-API-132)', () => {
  it('join: a fresh widget token for every attempt, waiting long enough for an interactive check', async () => {
    const w = new FakeWidget();
    const b = new BotCheck(w, new FakeWidget());
    expect(await b.joinToken()).toBe('tok-1');
    expect(await b.joinToken()).toBe('tok-2'); // never the used one again
    expect(w.waits).toEqual([TOKEN_WAIT_MS, TOKEN_WAIT_MS]);
  });

  it('no site key: the dev token, nothing loaded (unit tests, pnpm dev without keys)', async () => {
    const off = new FakeWidget(false);
    const spy = vi.spyOn(off, 'token');
    const b = new BotCheck(off, new FakeWidget(false));
    expect(b.enabled).toBe(false);
    expect(await b.joinToken()).toBe(MOCK_TURNSTILE_TOKEN);
    const call = vi.fn(async () => ok);
    await b.redeemWith(call);
    expect(call).toHaveBeenCalledWith('pass');
    expect(spy).not.toHaveBeenCalled();
  });

  it('a refused join resets the widget, so the next attempt solves a new challenge', async () => {
    const w = new FakeWidget();
    const b = new BotCheck(w, new FakeWidget());
    b.joinRefused();
    expect(w.resets).toBe(1);
    expect(isBotCheckFailed(refused())).toBe(true);
    expect(isBotCheckFailed(new WrApiError(409, 'WR_OFF'))).toBe(false);
  });

  it('script blocked / load failure / widget error: the sentinel "unavailable" (the server decides: breaker)', async () => {
    const w = new FakeWidget();
    const phases: BotCheckPhase[] = [];
    const b = new BotCheck(w, new FakeWidget(), (p) => phases.push(p));
    for (const fail of ['BOT_CHECK_UNAVAILABLE', 'something odd']) {
      w.fail = fail;
      expect(await b.joinToken()).toBe(TURNSTILE_UNAVAILABLE_TOKEN);
    }
    expect(phases).toEqual(['checking', 'idle', 'checking', 'idle']);
    // refused while Cloudflare answers: 403 BOT_CHECK_UNAVAILABLE names the blocker; a 503 does not
    expect(errorText(VI, new WrApiError(403, 'BOT_CHECK_UNAVAILABLE'))).toMatch(/trình chặn quảng cáo/);
    expect(errorText(EN, new WrApiError(403, 'BOT_CHECK_UNAVAILABLE'))).toMatch(/ad blocker/);
    expect(errorText(VI, new WrApiError(503, 'BOT_CHECK_UNAVAILABLE'))).toBe(VI.errors.BOT_CHECK_DOWN);
    expect(errorText(EN, new WrApiError(503, 'BOT_CHECK_UNAVAILABLE'))).not.toMatch(/ad blocker/);
    w.fail = null; // the next attempt loads the widget again
    expect(await b.joinToken()).toBe('tok-1');
  });

  it('an interactive check not finished in time: BOT_CHECK_PENDING, shown, never a silent wait', async () => {
    const w = new FakeWidget();
    const b = new BotCheck(w, new FakeWidget());
    w.fail = 'BOT_CHECK_PENDING';
    const e = await b.joinToken().catch((x: unknown) => x);
    expect(e).toMatchObject({ status: 0, code: 'BOT_CHECK_PENDING' });
    expect(errorText(VI, e)).toBe(VI.errors.BOT_CHECK_PENDING);
  });

  it('the verification line: visible whenever Cloudflare asks for an interactive check', () => {
    expect(botCheckLine(VI, 'idle', false)).toBeNull();
    expect(botCheckLine(VI, 'checking', false)).toBe(VI.botChecking);
    expect(botCheckLine(VI, 'checking', true)).toBe(VI.botInteractive);
    expect(botCheckLine(EN, 'idle', true)).toBe(EN.botInteractive);
    expect(botCheckLine(VI, 'failed', false)).toBeNull();
  });

  it('redeem: the sentinel when the widget cannot run after a refusal', async () => {
    const r = new FakeWidget(true, 'red');
    r.fail = 'BOT_CHECK_UNAVAILABLE';
    const b = new BotCheck(new FakeWidget(), r);
    const call = vi.fn(async (t?: string) => { if (!t) throw refused('FLAGGED'); return ok; });
    await b.redeemWith(call);
    expect(call.mock.calls).toEqual([[undefined], [TURNSTILE_UNAVAILABLE_TOKEN]]);
  });

  it('redeem (managed session): no token; nothing is solved when the server does not ask', async () => {
    const r = new FakeWidget(true, 'red');
    const b = new BotCheck(new FakeWidget(), r);
    const call = vi.fn(async (_t?: string) => ok);
    expect(await b.redeemWith(call)).toBe(ok);
    expect(call.mock.calls).toEqual([[undefined]]);
    expect(r.n).toBe(0);
  });

  it('redeem in a strict session: BOT_CHECK_FAILED → a wr-redeem token and one more try; later redeems bring one at once', async () => {
    const r = new FakeWidget(true, 'red');
    const b = new BotCheck(new FakeWidget(), r);
    const call = vi.fn(async (t?: string) => { if (!t) throw refused(); return ok; });
    expect(await b.redeemWith(call)).toBe(ok);
    expect(call.mock.calls).toEqual([[undefined], ['red-1']]);
    call.mockClear();
    await b.redeemWith(call);
    expect(call.mock.calls).toEqual([['red-2']]); // fresh each time
  });

  it('redeem of a flagged buyer (BOT_CHECK_FAILED FLAGGED): solved and retried; a second refusal resets the widget and is shown', async () => {
    const r = new FakeWidget(true, 'red');
    const b = new BotCheck(new FakeWidget(), r);
    const call = vi.fn(async (_t?: string): Promise<RedeemResp> => { throw refused('FLAGGED'); });
    const e = await b.redeemWith(call).catch((x: unknown) => x);
    expect(e).toMatchObject({ code: 'BOT_CHECK_FAILED' });
    expect(call.mock.calls).toEqual([[undefined], ['red-1']]);
    expect(r.resets).toBe(1);
  });

  it('redeem: other errors go to the coordinator untouched (WR_BUSY, 503…)', async () => {
    const b = new BotCheck(new FakeWidget(), new FakeWidget());
    const busy = new WrApiError(429, 'WR_BUSY');
    await expect(b.redeemWith(async () => { throw busy; })).rejects.toBe(busy);
  });
});

// main.ts runs on import: its wiring is checked on the source (as main-wiring.test.ts does).
describe('main.ts: only the token source changed (GO-API-132)', () => {
  const src = readFileSync(resolve(process.cwd(), 'src/main.ts'), 'utf8');
  const client = readFileSync(resolve(process.cwd(), 'src/queue-client.ts'), 'utf8');

  it('join asks a fresh token inside the retry loop and resets the widget on BOT_CHECK_FAILED', () => {
    const join = src.slice(src.indexOf('async function join('), src.indexOf('function admit('));
    const loop = join.slice(join.indexOf('for (let attempt'));
    expect(loop).toMatch(/await client\.join\(await botCheck\.joinToken\(\)\)/);
    expect(loop).toMatch(/isBotCheckFailed\(e\)\) botCheck\.joinRefused\(\)/);
  });

  it('redeem goes through botCheck (strict / flagged), still through the leader-only coordinator', () => {
    expect(src).toMatch(/redeem: \(\) => botCheck\.redeemWith\(\(token\) => client\.redeem\(token\)\)/);
    expect(src).toMatch(/new AdmissionCoordinator\(/);
  });

  it('the managed widget: actions wr-join / wr-redeem, interaction-only, execute mode, auto theme, the page language', () => {
    expect(src).toMatch(/widget\('turnstile-join', 'wr-join'\)/);
    expect(src).toMatch(/widget\('turnstile-redeem', 'wr-redeem'\)/);
    expect(src).toMatch(/appearance: 'interaction-only', execution: 'execute', theme: 'auto'/);
    expect(src).toMatch(/new TurnstileWidget\(TURNSTILE_SITE_KEY, el, undefined, lang,/);
    expect(src).toMatch(/import\.meta\.env\.VITE_TURNSTILE_SITE_KEY/);
  });

  it('no mock token and no TODO left in the page or the client', () => {
    for (const s of [src, client]) {
      expect(s).not.toMatch(/TODO\(spec 06 §8\.1\)/);
      expect(s).not.toMatch(/MOCK_TURNSTILE_TOKEN|'pass'/);
    }
  });
});

describe('main.ts: the verification retry (GO-API-132 review I5)', () => {
  const src = readFileSync(resolve(process.cwd(), 'src/main.ts'), 'utf8');
  it('"Thử lại" retries the redeem now; it shows while the coordinator holds a refused verification', () => {
    expect(src).toMatch(/onRetryCheck: \(\) => \{\s*clearError\(\);\s*admission\?\.retryNow\(\);/);
    expect(src).toMatch(/retryCheck: turn && \(admission\?\.botCheckHeld\(\) \?\? false\)/);
  });
});
