import { describe, expect, it, vi } from 'vitest';
import { AdminApi, ApiError, STAFF_KEY } from '../src/api.js';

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

describe('AdminApi', () => {
  it('sends the staff id and JSON, and returns the parsed body', async () => {
    const storage = memStorage();
    const f = vi.fn(async () => new Response(JSON.stringify({ id: 'e1' }), { status: 201, headers: { 'content-type': 'application/json' } }));
    const api = new AdminApi({ storage, fetch: f as unknown as typeof fetch });
    expect(api.staff()).toBeNull();
    api.setStaff('00000000-0000-4000-8000-0000000000a1');
    expect(storage.getItem(STAFF_KEY)).toBe('00000000-0000-4000-8000-0000000000a1');
    const r = await api.call<{ id: string }>('POST', '/v1/admin/events', { title: 'x' });
    expect(r.id).toBe('e1');
    const [url, init] = f.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/v1/admin/events');
    const h = init.headers as Record<string, string>;
    expect(h['x-dev-staff']).toBe('00000000-0000-4000-8000-0000000000a1');
    expect(h['content-type']).toBe('application/json');
    expect(init.body).toBe('{"title":"x"}');
  });

  it('turns an error body into an ApiError, and a 204 into null', async () => {
    const storage = memStorage();
    const f = vi.fn()
      .mockResolvedValueOnce(new Response(JSON.stringify({ error: { code: 'SLUG_TAKEN', details: { slug: 'a' } } }), { status: 409 }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    const api = new AdminApi({ storage, fetch: f as unknown as typeof fetch });
    await expect(api.call('POST', '/v1/admin/events', {})).rejects.toMatchObject({ status: 409, code: 'SLUG_TAKEN', details: { slug: 'a' } });
    expect(await api.call('DELETE', '/v1/admin/ticket-types/x')).toBeNull();
    expect(new ApiError(1, 'X')).toBeInstanceOf(Error);
  });
});
