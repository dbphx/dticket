import { describe, expect, it } from 'vitest';
import { publicEventUrl, publicWebOrigin } from '../src/public-site.js';

describe('"Xem trang công khai" opens the buyer site, not the backoffice', () => {
  it('dev: the backoffice on :8081 → the edge on :8080', () => {
    expect(publicEventUrl('lien-hoan-am-nhac-thanh-pho', { protocol: 'http:', hostname: 'localhost', port: '8081' }))
      .toBe('http://localhost:8080/events/lien-hoan-am-nhac-thanh-pho');
  });
  it('production: admin.<host> → <host>; a configured origin wins', () => {
    expect(publicWebOrigin({ protocol: 'https:', hostname: 'admin.dticket.vn', port: '' })).toBe('https://dticket.vn');
    expect(publicWebOrigin({ protocol: 'https:', hostname: 'admin.dticket.vn', port: '' }, 'https://www.dticket.vn/')).toBe('https://www.dticket.vn');
  });
});
