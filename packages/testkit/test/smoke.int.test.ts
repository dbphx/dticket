import { expect, it } from 'vitest';
import { startPg, startRedis } from '../src/index.js';

it('starts postgres and redis containers', async () => {
  const pg = await startPg();
  try {
    const r = await startRedis();
    try {
      expect(pg.url).toMatch(/^postgres(ql)?:\/\//);
      expect(r.url).toMatch(/^redis:\/\//);
    } finally {
      await r.stop();
    }
  } finally {
    await pg.stop();
  }
}, 120_000);
