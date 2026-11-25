import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { seatMapPreview, seatMapUploader, type SeatMapJson } from '../src/seatmap.js';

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
const flush = () => new Promise((r) => setTimeout(r, 0));
const fileText = '{"format":"seatmap/v1","sections":[{"code":"A","name":"Khu A","rows":[{"label":"A","count":3}]}]}\n';
const file = { name: 'nha-hat.json', text: async () => fileText };

describe('seat map upload', () => {
  it('dry-runs the file, shows the counts, and on confirm PUTs the same text', async () => {
    const f = vi.fn()
      .mockResolvedValueOnce(json(200, { version: 1, sections: 1, seats: 3, dryRun: true }))
      .mockResolvedValueOnce(json(200, { version: 2, sections: 1, seats: 3 }));
    const api = new AdminApi({ storage: memStorage(), fetch: f as unknown as typeof fetch });
    const done = vi.fn();
    const up = seatMapUploader(api, 'v1', done);
    document.body.append(up.el);

    await up.load(file);
    expect(f).toHaveBeenCalledTimes(1);
    let [url, init] = f.mock.calls[0] as [string, RequestInit];
    expect(url).toBe('/v1/admin/venues/v1/seatmap?dryRun=true');
    expect(init.method).toBe('PUT');
    expect(init.body).toBe(fileText);
    expect((init.headers as Record<string, string>)['content-type']).toBe('application/json');
    expect(up.el.textContent).toContain('1 khu, 3 ghế');
    expect(done).not.toHaveBeenCalled();

    const confirm = up.el.querySelector<HTMLButtonElement>('button[data-action="confirm"]')!;
    expect(confirm).not.toBeNull();
    confirm.click();
    await flush();
    expect(f).toHaveBeenCalledTimes(2);
    [url, init] = f.mock.calls[1] as [string, RequestInit];
    expect(url).toBe('/v1/admin/venues/v1/seatmap');
    expect(init.method).toBe('PUT');
    expect(init.body).toBe(fileText);
    expect(done).toHaveBeenCalledWith({ version: 2, sections: 1, seats: 3 });
    up.el.remove();
  });

  it('lists the issues of an invalid file and offers no confirm', async () => {
    const f = vi.fn().mockResolvedValueOnce(json(422, { error: { code: 'SEATMAP_INVALID', details: {
      issues: ['format: must be "seatmap/v1"', 'sections[0].code: duplicate "A"'] } } }));
    const api = new AdminApi({ storage: memStorage(), fetch: f as unknown as typeof fetch });
    const up = seatMapUploader(api, 'v1', vi.fn());
    await up.load(file);
    const items = [...up.el.querySelectorAll('li')].map((li) => li.textContent);
    expect(items).toEqual(['format: must be "seatmap/v1"', 'sections[0].code: duplicate "A"']);
    expect(up.el.querySelector('button[data-action="confirm"]')).toBeNull();
    expect(f).toHaveBeenCalledTimes(1);
  });
});

describe('seat map preview', () => {
  it('draws one circle per seat, from x/y or on a grid', () => {
    const map: SeatMapJson = { format: 'seatmap/v1', viewBox: [0, 0, 200, 100], sections: [
      { code: 'A', name: 'A', priority: 0, sortOrder: 0, color: '#3b82f6', rows: [{ label: 'A', seats: [{ number: '1', x: 10, y: 20 }, { number: '2', x: 30, y: 20 }] }] },
      { code: 'B', name: 'B', priority: 1, sortOrder: 1, rows: [{ label: 'A', seats: [{ number: '1' }, { number: '2' }, { number: '3' }] }] },
    ] };
    const svg = seatMapPreview(map);
    const circles = [...svg.querySelectorAll('circle')];
    expect(circles).toHaveLength(5);
    expect(circles[0]!.getAttribute('cx')).toBe('10');
    expect(circles[0]!.getAttribute('fill')).toBe('#3b82f6');
    expect(circles[2]!.getAttribute('cx')).not.toBeNull();
    expect(svg.getAttribute('viewBox')).toBeTruthy();
    expect(circles[1]!.querySelector('title')!.textContent).toBe('A · A-2');
  });
});

describe('non-JSON error bodies', () => {
  it('turns an nginx HTML 413 into a Vietnamese message', async () => {
    const { errorMessage } = await import('../src/format.js');
    const f = vi.fn()
      .mockResolvedValueOnce(new Response('<html><body><h1>413 Request Entity Too Large</h1></body></html>', { status: 413, headers: { 'content-type': 'text/html' } }))
      .mockResolvedValueOnce(new Response('<html>502 Bad Gateway</html>', { status: 502, headers: { 'content-type': 'text/html' } }));
    const api = new AdminApi({ storage: memStorage(), fetch: f as unknown as typeof fetch });
    const up = seatMapUploader(api, 'v1', vi.fn());
    await up.load(file);
    expect(up.el.textContent).toContain('quá lớn');
    const e = await api.call('GET', '/v1/admin/events').catch((x: unknown) => x);
    expect(errorMessage(e)).toBe('Máy chủ đang gặp sự cố (lỗi 502), thử lại sau.');
  });
});
