import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { errorMessage } from '../src/format.js';
import { MAX_COVER_BYTES, uploadCover, validSlug } from '../src/media.js';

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

/** An api double: presign → complete → GET answers `states` in turn. */
function setup(states: Array<Record<string, unknown>>) {
  const calls: Array<[string, RequestInit]> = [];
  const apiFetch = vi.fn(async (url: string, init: RequestInit) => {
    calls.push([url, init]);
    if (url === '/v1/admin/media/presign') {
      return json(201, { id: 'm1', uploadUrl: 'http://localhost:9000/dticket-media-dev/uploads/m1?X-Amz-Signature=x', headers: { 'Content-Type': 'image/png' } });
    }
    if (url === '/v1/admin/media/m1/complete') return json(202, { id: 'm1', status: 'PENDING' });
    if (url === '/v1/admin/media/m1') return json(200, states.shift() ?? { id: 'm1', status: 'PENDING' });
    return json(404, {});
  });
  const api = new AdminApi({ storage: memStorage(), fetch: apiFetch as unknown as typeof fetch });
  api.setStaff('00000000-0000-4000-8000-0000000000a1');
  const put = vi.fn(async () => new Response(null, { status: 200 }));
  return { api, apiFetch, calls, put };
}

describe('uploadCover', () => {
  it('presigns, PUTs with the signed headers, completes, then polls until READY', async () => {
    const { api, calls, put } = setup([{ id: 'm1', status: 'PENDING' }, { id: 'm1', status: 'READY', url: 'http://cdn/m1_w960.jpg' }]);
    const file = new Blob([new Uint8Array(1234)], { type: 'image/png' });
    const stages: string[] = [];
    const sleep = vi.fn(async () => {});
    const v = await uploadCover(file, { api, fetch: put as unknown as typeof fetch, sleep, onStage: (s) => stages.push(s) });
    expect(v.status).toBe('READY');
    expect(v.url).toBe('http://cdn/m1_w960.jpg');
    expect(stages).toEqual(['uploading', 'processing']);

    expect(calls[0]![0]).toBe('/v1/admin/media/presign');
    expect(calls[0]![1].body).toBe('{"mime":"image/png","bytes":1234}');
    const [url, init] = put.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toContain('/uploads/m1?');
    expect(init.method).toBe('PUT');
    expect(init.headers).toEqual({ 'Content-Type': 'image/png' });
    expect(init.body).toBe(file);
    expect(calls[1]![0]).toBe('/v1/admin/media/m1/complete');
    expect(calls[1]![1].method).toBe('POST');
    expect(calls.filter(([u]) => u === '/v1/admin/media/m1')).toHaveLength(2);
    expect(sleep).toHaveBeenCalledWith(1000);
  });

  it('refuses other types and > 10 MB before any request', async () => {
    const { api, apiFetch, put } = setup([]);
    await expect(uploadCover(new Blob(['<svg/>'], { type: 'image/svg+xml' }), { api, fetch: put as unknown as typeof fetch }))
      .rejects.toMatchObject({ code: 'MEDIA_TYPE' });
    const big = { type: 'image/jpeg', size: MAX_COVER_BYTES + 1 } as Blob;
    await expect(uploadCover(big, { api, fetch: put as unknown as typeof fetch })).rejects.toMatchObject({ code: 'MEDIA_TOO_LARGE' });
    expect(apiFetch).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
  });

  it('turns a refused PUT, a FAILED job and a timeout into coded errors', async () => {
    let s = setup([]);
    const refused = vi.fn(async () => new Response('<Error/>', { status: 403 }));
    await expect(uploadCover(new Blob(['x'], { type: 'image/jpeg' }), { api: s.api, fetch: refused as unknown as typeof fetch }))
      .rejects.toMatchObject({ code: 'UPLOAD_FAILED', status: 403 });

    s = setup([{ id: 'm1', status: 'FAILED', error: 'MEDIA_INVALID' }]);
    const e = await uploadCover(new Blob(['x'], { type: 'image/jpeg' }), { api: s.api, fetch: s.put as unknown as typeof fetch }).catch((x) => x);
    expect(e).toMatchObject({ code: 'MEDIA_INVALID' });
    expect(errorMessage(e)).toContain('320×180');

    s = setup([]);
    let t = 0;
    await expect(uploadCover(new Blob(['x'], { type: 'image/jpeg' }), {
      api: s.api, fetch: s.put as unknown as typeof fetch, now: () => t, sleep: async (ms) => { t += ms; },
    })).rejects.toMatchObject({ code: 'MEDIA_TIMEOUT' });
    expect(t).toBe(30_000);
  });
});

describe('validSlug', () => {
  it('matches the api rule ^[a-z0-9]+(-[a-z0-9]+)*$', () => {
    for (const s of ['a', 'dem-nhac-2026', 'x1-y2']) expect(validSlug(s)).toBe(true);
    for (const s of ['', 'Dem', 'dem nhac', '-dem', 'dem-', 'dem--nhac', 'đêm', 'a'.repeat(121)]) expect(validSlug(s)).toBe(false);
  });
});
