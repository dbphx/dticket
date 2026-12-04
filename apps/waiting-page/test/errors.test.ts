import { describe, expect, it } from 'vitest';
import { canonicalCode, errorText, secondsLeft, waitSeconds } from '../src/errors.js';
import { EN, VI } from '../src/i18n.js';
import { QueueClient, WrApiError } from '../src/queue-client.js';
import { POSE } from '../src/ui.js';
import { mascotSvg, POSES } from '../src/mascot.js';

describe('waiting page refusals', () => {
  it('reads edge answers without a JSON body by their status', () => {
    expect(canonicalCode(new WrApiError(429, 'HTTP_429'))).toBe('RATE_LIMITED');
    expect(canonicalCode(new WrApiError(503, 'HTTP_503'))).toBe('SERVICE_UNAVAILABLE');
    expect(canonicalCode(new WrApiError(429, 'SOMETHING_NEW'))).toBe('RATE_LIMITED');
    expect(canonicalCode(new WrApiError(429, 'WR_BUSY'))).toBe('WR_BUSY');
    expect(canonicalCode(new WrApiError(403, 'WR_CLOSED'))).toBe('WR_CLOSED');
  });

  it('takes the wait from Retry-After first, then the body; RATE_LIMITED defaults to a minute', () => {
    expect(waitSeconds(new WrApiError(429, 'RATE_LIMITED', {}, 12))).toBe(12);
    expect(waitSeconds(new WrApiError(429, 'RATE_LIMITED', { retryAfterMs: 2500 }))).toBe(3);
    expect(waitSeconds(new WrApiError(429, 'RATE_LIMITED'))).toBe(60);
    expect(waitSeconds(new WrApiError(503, 'SERVICE_UNAVAILABLE', {}, 30))).toBe(30);
    expect(waitSeconds(new WrApiError(503, 'SERVICE_UNAVAILABLE'))).toBeNull();
    expect(waitSeconds(new WrApiError(403, 'WR_CLOSED', {}, 5))).toBeNull();
    expect(waitSeconds(new Error('x'))).toBeNull();
  });

  it('says it in plain Vietnamese (and English), with the seconds left', () => {
    expect(errorText(VI, new WrApiError(429, 'RATE_LIMITED', {}, 12))).toBe('Bạn thao tác quá nhanh. Thử lại sau 12 giây.');
    expect(errorText(VI, new WrApiError(429, 'RATE_LIMITED', {}, 12), 4)).toBe('Bạn thao tác quá nhanh. Thử lại sau 4 giây.');
    expect(errorText(VI, new WrApiError(503, 'HTTP_503', {}, 20))).toBe('Hệ thống đang quá tải. Thử lại sau 20 giây — bạn không mất chỗ trong hàng.');
    expect(errorText(VI, new WrApiError(503, 'SERVICE_UNAVAILABLE'))).toBe('Hệ thống đang quá tải. Vui lòng thử lại sau ít phút — bạn không mất chỗ trong hàng.');
    expect(errorText(EN, new WrApiError(429, 'HTTP_429', {}, 300))).toBe('Too many attempts. Try again in 5 min.');
    expect(errorText(VI, new WrApiError(403, 'WR_CLOSED'))).toBe(VI.errors.WR_CLOSED);
    expect(errorText(VI, new WrApiError(502, 'HTTP_502'))).toMatch(/^Hệ thống đang quá tải/);
    expect(errorText(VI, new WrApiError(400, 'ODD'))).toBe(VI.genericError);
  });

  it('a huge wait (header or body) is cut to 300 s', () => {
    expect(waitSeconds(new WrApiError(429, 'RATE_LIMITED', { retryAfterMs: 1e12 }))).toBe(300);
    expect(waitSeconds(new WrApiError(503, 'SERVICE_UNAVAILABLE', { retryAfter: 86400 }))).toBe(300);
  });

  it('seconds left round up and stop at 0', () => {
    expect(secondsLeft(10_000, 9_001)).toBe(1);
    expect(secondsLeft(10_000, 12_000)).toBe(0);
  });

  it('the client keeps the Retry-After header on a refusal', async () => {
    const f = (async () => new Response(JSON.stringify({ error: { code: 'SERVICE_UNAVAILABLE' } }), { status: 503, headers: { 'retry-after': '7' } })) as typeof fetch;
    const bc = { postMessage() {}, addEventListener() {}, removeEventListener() {}, close() {} } as unknown as BroadcastChannel;
    const c = new QueueClient({ base: '', accessToken: async () => 't', storage: sessionStorage, channel: bc, fetch: f });
    (c as unknown as { qid: string }).qid = 'main';
    const e = await c.join('pass').catch((x: unknown) => x);
    expect(e).toBeInstanceOf(WrApiError);
    expect((e as WrApiError).retryAfterS).toBe(7);
  });

  it('the client cuts a huge Retry-After to 300 s and ignores garbage', async () => {
    const bc = { postMessage() {}, addEventListener() {}, removeEventListener() {}, close() {} } as unknown as BroadcastChannel;
    const answer = (ra: string) => (async () => new Response(JSON.stringify({ error: { code: 'RATE_LIMITED' } }), { status: 429, headers: { 'retry-after': ra } })) as typeof fetch;
    for (const [ra, want] of [['86400', 300], ['soon', null], ['-3', null]] as const) {
      const c = new QueueClient({ base: '', accessToken: async () => 't', storage: sessionStorage, channel: bc, fetch: answer(ra) });
      (c as unknown as { qid: string }).qid = 'main';
      const e = await c.join('pass').catch((x: unknown) => x);
      expect((e as WrApiError).retryAfterS, ra).toBe(want);
    }
  });
});

describe('Bé Tích on the queue page', () => {
  it('has a pose for every screen, celebrating when called', () => {
    expect(POSE.CALLED).toBe('party');
    expect(POSE.ADMITTED).toBe('party');
    expect(POSE.WAITING).toBe('wait');
    expect(POSE.PAUSED).toBe('sleepy');
  });
  it('every pose is decorative SVG and stays small', () => {
    for (const p of POSES) {
      const svg = mascotSvg(p);
      expect(svg).toContain('aria-hidden="true"');
      expect(svg.length).toBeLessThan(3_000);
    }
  });
});
