import { describe, expect, it } from 'vitest';
import { ApiError, DeviceApi, b64urlDecode, NetworkError, b64url, enroll, generateDeviceKey, sha256Hex, signRequest, signingString } from '../src/api.js';

const EMPTY_SHA = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';


describe('signing string (global constraints, device auth)', () => {
  it('is METHOD \\n request-target \\n ts \\n hex(sha256(body))', async () => {
    expect(await sha256Hex(new Uint8Array())).toBe(EMPTY_SHA);
    expect(await sha256Hex(new TextEncoder().encode('abc'))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    expect(signingString('GET', '/v1/checkin/sync?since=123', 1_700_000_000_000, EMPTY_SHA)).toBe(`GET\n/v1/checkin/sync?since=123\n1700000000000\n${EMPTY_SHA}`);
  });

  it('b64url has no padding and uses the url alphabet', () => {
    expect(b64url(new Uint8Array([0xfb, 0xff, 0xfe]))).toBe('-__-');
    expect(b64url(new Uint8Array([1]))).toBe('AQ');
    expect(b64url(new Uint8Array(64).fill(255))).not.toContain('=');
  });

  it('signRequest is the 64-byte r‖s of ECDSA P-256 / SHA-256 over the string, fresh every time', async () => {
    const pair = await generateDeviceKey();
    const body = new TextEncoder().encode('{"scans":[]}');
    const sig = await signRequest(pair.privateKey, 'POST', '/v1/checkin/scans', 1_700_000_000_000, body);
    expect(sig).toHaveLength(86); // 64 bytes, unpadded base64url
    expect(sig).not.toContain('=');
    const raw = b64urlDecode(sig);
    expect(raw).toHaveLength(64);
    const msg = new TextEncoder().encode(signingString('POST', '/v1/checkin/scans', 1_700_000_000_000, await sha256Hex(body)));
    expect(await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, pair.publicKey, raw, msg)).toBe(true);
    // a replay of the same signature is refused by the server: every call must sign anew (the nonce differs)
    const again = await signRequest(pair.privateKey, 'POST', '/v1/checkin/scans', 1_700_000_000_000, body);
    expect(again).not.toBe(sig);
  });

  it('the device key is not extractable; the public JWK is {kty,crv,x,y} only', async () => {
    const pair = await generateDeviceKey();
    expect(pair.privateKey.extractable).toBe(false);
    await expect(crypto.subtle.exportKey('jwk', pair.privateKey)).rejects.toThrow();
    const { publicJwk } = await import('../src/api.js');
    const jwk = await publicJwk(pair.publicKey);
    expect(Object.keys(jwk).sort()).toEqual(['crv', 'kty', 'x', 'y']);
    expect(jwk).toMatchObject({ kty: 'EC', crv: 'P-256' });
  });
});

describe('DeviceApi', () => {
  async function setup(answer: (url: string, init: RequestInit) => Response | Promise<Response>) {
    const pair = await generateDeviceKey();
    const calls: { url: string; init: RequestInit }[] = [];
    const api = new DeviceApi({
      token: 'tok', key: pair.privateKey, now: () => 1_700_000_000_123,
      fetchImpl: (async (url: string, init: RequestInit) => { calls.push({ url, init }); return answer(url, init); }) as unknown as typeof fetch,
    });
    return { api, pair, calls };
  }
  const ok = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });

  it('sends Authorization: Device, X-Device-Ts (the corrected clock) and a signature that verifies, query string included', async () => {
    const { api, pair, calls } = await setup(() => ok({ hi: 1 }));
    expect(await api.request('GET', '/v1/checkin/sync?since=42')).toMatchObject({ status: 200, json: { hi: 1 } });
    const { url, init } = calls[0]!;
    expect(url).toBe('/v1/checkin/sync?since=42');
    const h = new Headers(init.headers);
    expect(h.get('authorization')).toBe('Device tok');
    expect(h.get('x-device-ts')).toBe('1700000000123');
    const sig = b64urlDecode(h.get('x-device-sig')!);
    const msg = new TextEncoder().encode(signingString('GET', '/v1/checkin/sync?since=42', 1_700_000_000_123, EMPTY_SHA));
    expect(await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, pair.publicKey, sig, msg)).toBe(true);
  });

  it('signs the exact body bytes it sends', async () => {
    const { api, pair, calls } = await setup(() => ok({}));
    await api.request('POST', '/v1/checkin/heartbeat', { battery: 80, pendingScans: 2, appVersion: '1' });
    const { init } = calls[0]!;
    const body = init.body as Uint8Array;
    expect(JSON.parse(new TextDecoder().decode(body))).toEqual({ battery: 80, pendingScans: 2, appVersion: '1' });
    const h = new Headers(init.headers);
    expect(h.get('content-type')).toBe('application/json');
    const msg = new TextEncoder().encode(signingString('POST', '/v1/checkin/heartbeat', 1_700_000_000_123, await sha256Hex(body)));
    expect(await crypto.subtle.verify({ name: 'ECDSA', hash: 'SHA-256' }, pair.publicKey, b64urlDecode(h.get('x-device-sig')!), msg)).toBe(true);
  });

  it('two identical calls carry different signatures (replay protection)', async () => {
    const { api, calls } = await setup(() => ok({}));
    await api.request('GET', '/v1/checkin/sync?since=1');
    await api.request('GET', '/v1/checkin/sync?since=1');
    expect(new Headers(calls[0]!.init.headers).get('x-device-sig')).not.toBe(new Headers(calls[1]!.init.headers).get('x-device-sig'));
  });

  it('non-2xx → ApiError with the code; no answer → NetworkError', async () => {
    const { api } = await setup(() => ok({ error: { code: 'DEVICE_REVOKED', message: 'x' } }, 401));
    await expect(api.request('GET', '/v1/checkin/sync?since=1')).rejects.toMatchObject({ name: 'ApiError', status: 401, code: 'DEVICE_REVOKED' });
    const down = await setup(() => { throw new TypeError('Failed to fetch'); });
    await expect(down.api.request('GET', '/x')).rejects.toBeInstanceOf(NetworkError);
    expect(ApiError).toBeTypeOf('function');
  });

  it('a timeout aborts the call and is a NetworkError', async () => {
    const { api } = await setup((_u, init) => new Promise((_res, rej) => { init.signal!.addEventListener('abort', () => rej(new DOMException('aborted', 'AbortError'))); }));
    await expect(api.request('GET', '/v1/checkin/tickets/x', undefined, { timeoutMs: 30 })).rejects.toBeInstanceOf(NetworkError);
  });
});

describe('enroll', () => {
  it('POSTs {enrollCode, publicKey (JWK), appVersion} unsigned and returns the answer', async () => {
    const pair = await generateDeviceKey();
    let seen: { url: string; init: RequestInit } | null = null;
    const answer = { deviceToken: 't', device: { id: 'd', label: 'A-01' }, show: { id: 's' }, gate: { id: 'g', name: 'Cổng A', allowedTicketTypeIds: [], allowedZoneCodes: [] }, serverTime: '2026-12-02T00:00:00Z' };
    const f = (async (url: string, init: RequestInit) => { seen = { url, init }; return new Response(JSON.stringify(answer), { status: 200 }); }) as unknown as typeof fetch;
    const r = await enroll('65490G1J', pair.publicKey, '1.0.0', f);
    expect(r).toEqual(answer);
    expect(seen!.url).toBe('/v1/checkin/enroll');
    expect(new Headers(seen!.init.headers).get('authorization')).toBeNull();
    const body = JSON.parse(seen!.init.body as string);
    expect(body.enrollCode).toBe('65490G1J');
    expect(body.appVersion).toBe('1.0.0');
    expect(Object.keys(body.publicKey).sort()).toEqual(['crv', 'kty', 'x', 'y']);
  });

  it('a bad code → ApiError ENROLL_CODE_INVALID', async () => {
    const pair = await generateDeviceKey();
    const f = (async () => new Response(JSON.stringify({ error: { code: 'ENROLL_CODE_INVALID' } }), { status: 409 })) as unknown as typeof fetch;
    await expect(enroll('X', pair.publicKey, '1', f)).rejects.toMatchObject({ code: 'ENROLL_CODE_INVALID', status: 409 });
  });
});
