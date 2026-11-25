import { describe, expect, it } from 'vitest';
import { DEVICE_KEY, deviceHash } from '../src/device.js';
import { memoryStorage } from '../src/storage.js';

describe('X-Device-Hash', () => {
  it('a random id kept in localStorage: the same on every call, ≤ 128 chars of hex', () => {
    const s = memoryStorage();
    const a = deviceHash(s);
    expect(a).toMatch(/^[0-9a-f]{32}$/);
    expect(deviceHash(s)).toBe(a);
    expect(s.getItem(DEVICE_KEY)).toBe(a);
    expect(deviceHash(memoryStorage())).not.toBe(a);
  });
  it('a malformed stored value is replaced; blocked storage still gives a value for this page', () => {
    const s = memoryStorage();
    s.setItem(DEVICE_KEY, 'x'.repeat(500));
    expect(deviceHash(s)).toMatch(/^[0-9a-f]{32}$/);
    const blocked = { ...memoryStorage(), getItem: () => { throw new Error('denied'); }, setItem: () => { throw new Error('denied'); } } as Storage;
    expect(deviceHash(blocked)).toMatch(/^[0-9a-f]{32}$/);
  });
});
