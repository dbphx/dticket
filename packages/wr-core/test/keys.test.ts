import { expect, it } from 'vitest';
import { wrKeys } from '../src/index.js';

it('builds every §5.3 key under wr:{qid}:', () => {
  const k = wrKeys('main');
  expect(k.prefix).toBe('wr:main:');
  expect([k.cfg, k.boot, k.issued, k.ceiling, k.serving, k.activeClock, k.passed, k.pre, k.preSnap,
    k.active, k.bucket1, k.bucket2, k.health, k.leader, k.openLock, k.status]).toEqual([
    'wr:main:cfg', 'wr:main:boot', 'wr:main:issued', 'wr:main:ceiling', 'wr:main:serving',
    'wr:main:activeClock', 'wr:main:passed', 'wr:main:pre', 'wr:main:pre:snap', 'wr:main:active',
    'wr:main:bucket1', 'wr:main:bucket2', 'wr:main:health', 'wr:main:leader', 'wr:main:openLock',
    'wr:main:status',
  ]);
  expect(k.entry('c1')).toBe('wr:main:e:c1');
  expect(k.rvJti('j1')).toBe('wr:main:rv:j1');
  expect(k.rvCid('c1')).toBe('wr:main:rvc:c1');
  expect(k.stats(1763640000)).toBe('wr:main:stats:1763640000');
  expect(wrKeys('other').cfg).toBe('wr:other:cfg');
});
