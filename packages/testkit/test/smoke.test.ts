import { expect, it } from 'vitest';
import { startPg, startRedis } from '../src/index.js';

it('starts postgres and redis containers', async () => {
  const pg = await startPg();
  const r = await startRedis();
  expect(pg.url).toMatch(/^postgres(ql)?:\/\//);
  expect(r.url).toMatch(/^redis:\/\//);
  await pg.stop();
  await r.stop();
}, 120_000);
