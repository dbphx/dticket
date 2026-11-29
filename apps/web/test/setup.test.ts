import { describe, expect, it } from 'vitest';
import { afterSignIn, resetUrl, setupUrl } from '../src/setup.js';

const incomplete = { profileComplete: false };
const complete = { profileComplete: true };

describe('after a sign-in: straight to next', () => {
  it('whatever the profile (incomplete, complete, unknown), the page is next', () => {
    for (const me of [incomplete, complete, {}, null]) expect(afterSignIn({ me, next: '/events' })).toBe('/events');
    expect(afterSignIn({ me: incomplete, next: '/checkout/dem-nhac' })).toBe('/checkout/dem-nhac');
  });
  it('the setup link for the nav keeps next', () => {
    expect(setupUrl('/events/dem-nhac?x=1')).toBe('/account?setup=1&next=%2Fevents%2Fdem-nhac%3Fx%3D1');
  });
  it('"Quên mật khẩu": the password section, or the setup form when there is no password yet', () => {
    expect(afterSignIn({ me: complete, next: '/events', reset: true })).toBe('/account?reset=1&next=%2Fevents#password');
    expect(resetUrl('/x')).toBe('/account?reset=1&next=%2Fx#password');
    expect(afterSignIn({ me: incomplete, next: '/events', reset: true })).toBe('/account?setup=1&next=%2Fevents');
  });
});
