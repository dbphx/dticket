import { describe, expect, it } from 'vitest';
import { accountChip, displayName, initialOf, maskContact, type Me } from '../src/account.js';

const me = (o: Partial<Me> = {}): Me => ({ id: 'c', email: null, phone: '+84912345678', fullName: 'Nguyễn Văn An', ...o });

describe('who is signed in (top bar)', () => {
  it('shows the full name, else the masked phone / email, else the fallback', () => {
    expect(displayName(me(), 'Tài khoản')).toBe('Nguyễn Văn An');
    expect(displayName(me({ fullName: '  ' }), 'Tài khoản')).toBe('•••• 5678');
    expect(displayName(me({ fullName: null, phone: null, email: 'an@example.com' }), 'Tài khoản')).toBe('a***@example.com');
    expect(displayName(null, 'Tài khoản')).toBe('Tài khoản');
    expect(maskContact({ phone: null, email: null })).toBeNull();
  });
  it('the avatar letter is the given name (last word)', () => {
    expect(initialOf('Nguyễn Văn An')).toBe('A');
    expect(initialOf('trần thị ánh')).toBe('Á');
    expect(initialOf('•••• 5678')).toBe('•');
  });
  it('the chip is text only, with an accessible name', () => {
    const c = accountChip(document, me({ fullName: '<b>X</b> Bình' }), 'Tài khoản', (n) => `Đã đăng nhập: ${n}`);
    expect(c.id).toBe('account');
    expect(c.getAttribute('aria-label')).toBe('Đã đăng nhập: <b>X</b> Bình');
    expect(c.querySelector('b')).toBeNull();
    expect(c.querySelector('.avatar')!.textContent).toBe('B');
    expect(c.querySelector('.account-name')!.textContent).toBe('<b>X</b> Bình');
    expect(c.title).toBe('<b>X</b> Bình · •••• 5678');
  });
});
