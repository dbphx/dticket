import { describe, expect, it } from 'vitest';
import { buildMockIdentity } from '../src/main.js';

describe('GET /dev/login (Task 12 ruling 1)', () => {
  it('serves a minimal login form that mints a token and returns with #token=', async () => {
    const app = await buildMockIdentity();
    const r = await app.inject({ method: 'GET', url: '/dev/login?return=' + encodeURIComponent('http://localhost:8080/waiting?return=/x') });
    expect(r.statusCode).toBe(200);
    expect(r.headers['content-type']).toMatch(/text\/html/);
    const html = r.body;
    expect(html).toContain('Đăng nhập (giả lập)');
    expect(html).toMatch(/<input[^>]+name="customerId"/);
    expect(html).toMatch(/<input[^>]+type="checkbox"[^>]+name="phoneVerified"[^>]+checked/);
    expect(html).toMatch(/<input[^>]+name="accountCreatedAt"/);
    expect(html).toContain('/dev/token');
    expect(html).toContain('#token=');
    await app.close();
  });

  it('does not reflect the return URL into the HTML (read client-side from the query)', async () => {
    const app = await buildMockIdentity();
    const evil = 'http://localhost:8080/"><script>alert(1)</script>';
    const r = await app.inject({ method: 'GET', url: '/dev/login?return=' + encodeURIComponent(evil) });
    expect(r.statusCode).toBe(200);
    expect(r.body).not.toContain('<script>alert(1)</script>');
    await app.close();
  });

  it('allows only localhost / 127.0.0.1 return URLs (any port); anything else → 400', async () => {
    const app = await buildMockIdentity();
    for (const ok of ['http://localhost:8080/waiting', 'http://127.0.0.1:5173/x?y=1', 'https://localhost/']) {
      const r = await app.inject({ method: 'GET', url: '/dev/login?return=' + encodeURIComponent(ok) });
      expect(r.statusCode, ok).toBe(200);
    }
    for (const bad of [
      'https://evil.example/', 'http://localhost.evil.example/', 'http://127.0.0.1.nip.io/', 'http://user@evil.example/',
      'javascript:alert(1)', '//evil.example/', '/relative', 'ftp://localhost/', '',
    ]) {
      const r = await app.inject({ method: 'GET', url: '/dev/login?return=' + encodeURIComponent(bad) });
      expect(r.statusCode, bad).toBe(400);
      expect(r.body).not.toContain('/dev/token');
    }
    expect((await app.inject({ method: 'GET', url: '/dev/login' })).statusCode).toBe(400);
    await app.close();
  });

  it('/dev/token still mints for a chosen customer', async () => {
    const app = await buildMockIdentity();
    const r = await app.inject({ method: 'POST', url: '/dev/token', payload: { customerId: '11111111-1111-4111-8111-111111111111' } });
    expect(r.json().customerId).toBe('11111111-1111-4111-8111-111111111111');
    await app.close();
  });
});
