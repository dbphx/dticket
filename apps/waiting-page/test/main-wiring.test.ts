import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';

// main.ts is the page's entry (it runs on import), so its wiring is checked on the source: a queue change must
// drop the old queue's status together with the GateOffWatch memory, or the stale status re-arms the
// "Phòng chờ đã tắt" notice for the new queue on the next render (render() passes !!status to gateWatch.see).
describe('main.ts enterQueue (GO-API-76 final review)', () => {
  const src = readFileSync(resolve(process.cwd(), 'src/main.ts'), 'utf8');
  const body = src.slice(src.indexOf('function enterQueue('), src.indexOf('async function leave('));
  it('forgets the old status next to gateWatch.reset(), on the queue-change path', () => {
    const afterFirstEntry = body.slice(body.indexOf('queueEpoch++'));
    expect(afterFirstEntry).toMatch(/gateWatch\.reset\(\);[^\n]*\n\s*status = null;/);
  });
});
