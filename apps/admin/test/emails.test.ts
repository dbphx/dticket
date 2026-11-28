// @vitest-environment jsdom
import { describe, expect, it, vi } from 'vitest';
import { AdminApi } from '../src/api.js';
import { type EmailDetail, emailDetailView, emailsPath, emailsTable, mailFrameDoc } from '../src/emails.js';

function memStorage(): Storage {
  const m = new Map<string, string>();
  return {
    get length() { return m.size; }, clear: () => m.clear(), getItem: (k) => m.get(k) ?? null, key: (i) => [...m.keys()][i] ?? null,
    removeItem: (k) => { m.delete(k); }, setItem: (k, v) => { m.set(k, v); },
  };
}
const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });
const ID = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const mail: EmailDetail = {
  id: ID, orderId: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', eventId: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc', to: 'a@b.vn',
  subject: 'Vé của bạn', status: 'FAILED', attempts: 5, lastError: 'boom', createdAt: '2026-11-28T03:00:00Z', sentAt: null,
  ticketCodes: ['ABCDEFGHJK'], html: '<h1>Đêm nhạc</h1><script>alert(1)</script>', text: 'Đêm nhạc',
};

describe('emails', () => {
  it('builds the list path', () => {
    expect(emailsPath({})).toBe('/v1/admin/emails');
    expect(emailsPath({ status: 'FAILED', orderId: ID })).toBe(`/v1/admin/emails?status=FAILED&orderId=${ID}`);
  });

  it('prepends the CSP meta to the srcdoc', () => {
    const d = mailFrameDoc('<p>x</p>');
    expect(d.startsWith(`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; img-src data:">`)).toBe(true);
    expect(d.endsWith('<p>x</p>')).toBe(true);
  });

  it('lists rows with status, attempts, error and codes', async () => {
    const fetchMock = vi.fn(async (_p: string) => json(200, { items: [mail] }));
    const api = new AdminApi({ storage: memStorage(), fetch: fetchMock as unknown as typeof fetch });
    const t = await emailsTable(api, { status: 'FAILED' }, (id) => `#/emails/${id}`);
    expect(fetchMock.mock.calls[0]![0]).toBe('/v1/admin/emails?status=FAILED');
    const row = t.querySelector(`tr[data-email="${ID}"]`)!;
    expect(row.textContent).toContain('a@b.vn');
    expect(row.textContent).toContain('Thất bại');
    expect(row.textContent).toContain('boom');
    expect(row.textContent).toContain('ABCDEFGHJK');
    expect(row.querySelector('a')!.getAttribute('href')).toBe(`#/emails/${ID}`);
  });

  it('disables "Gửi lại" while the message is QUEUED', async () => {
    const api = new AdminApi({ storage: memStorage(), fetch: (async () => json(200, { ...mail, status: 'QUEUED' })) as unknown as typeof fetch });
    const v = await emailDetailView(api, ID, { onResent: () => {}, onError: () => {} });
    expect(v.querySelector<HTMLButtonElement>('[data-act="resend"]')!.disabled).toBe(true);
    const api2 = new AdminApi({ storage: memStorage(), fetch: (async () => json(200, mail)) as unknown as typeof fetch });
    const v2 = await emailDetailView(api2, ID, { onResent: () => {}, onError: () => {} });
    expect(v2.querySelector<HTMLButtonElement>('[data-act="resend"]')!.disabled).toBe(false);
  });

  it('shows the html in an empty sandbox with the CSP, the text in a pre, and resends after the in-page confirm', async () => {
    const fetchMock = vi.fn(async (_p: string, init?: RequestInit) => init?.method === 'POST' ? json(200, { ...mail, status: 'QUEUED' }) : json(200, mail));
    const api = new AdminApi({ storage: memStorage(), fetch: fetchMock as unknown as typeof fetch });
    const onResent = vi.fn();
    const v = await emailDetailView(api, ID, { onResent, onError: vi.fn() });
    document.body.append(v);
    const frame = v.querySelector('iframe')!;
    expect(frame.getAttribute('sandbox')).toBe('');
    expect(frame.getAttribute('srcdoc')).toContain("default-src 'none'; style-src 'unsafe-inline'; img-src data:");
    expect(frame.getAttribute('srcdoc')).toContain('<h1>Đêm nhạc</h1>');
    expect(v.querySelector('pre')!.textContent).toBe('Đêm nhạc');

    v.querySelector<HTMLButtonElement>('[data-act="resend"]')!.click();
    const warn = v.querySelector('[data-warn="resend-email"]')!;
    expect(warn.textContent).toContain('Gửi lại email này tới a@b.vn?');
    expect(fetchMock).toHaveBeenCalledTimes(1); // nothing sent before the confirm
    warn.querySelector<HTMLButtonElement>('[data-warn-cancel]')!.click();
    expect(fetchMock).toHaveBeenCalledTimes(1);

    v.querySelector<HTMLButtonElement>('[data-act="resend"]')!.click();
    v.querySelector<HTMLButtonElement>('[data-warn-go]')!.click();
    await vi.waitFor(() => expect(onResent).toHaveBeenCalled());
    expect(fetchMock.mock.calls[1]![0]).toBe(`/v1/admin/emails/${ID}/resend`);
  });
});
