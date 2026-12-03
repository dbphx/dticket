import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { CreateId, newUuid } from '../src/create-id.js';
import { errorMessage } from '../src/format.js';

describe('create id: one client id per create submission (GO-API-116)', () => {
  const seq = () => {
    let n = 0;
    return () => `id-${++n}`;
  };

  it('a retry after a network error, a 5xx or a timeout sends the same id', async () => {
    const c = new CreateId(seq());
    const sent: string[] = [];
    const fail = (e: unknown) => c.run(async (id) => { sent.push(id); throw e; }).catch(() => undefined);
    await fail(new TypeError('Failed to fetch'));
    await fail(new ApiError(503, 'SERVICE_UNAVAILABLE'));
    await fail(new DOMException('timeout', 'AbortError'));
    await fail(new ApiError(400, 'VALIDATION_FAILED')); // the fields were refused: an earlier try may still have made it
    await c.run(async (id) => { sent.push(id); return { id }; });
    expect(sent).toEqual(['id-1', 'id-1', 'id-1', 'id-1', 'id-1']);
  });

  it('a new submission after a success gets a new id', async () => {
    const c = new CreateId(seq());
    expect(await c.run(async (id) => id)).toBe('id-1');
    expect(await c.run(async (id) => id)).toBe('id-2');
  });

  it('ID_CONFLICT (an earlier try was saved with other fields) ends the submission too', async () => {
    const c = new CreateId(seq());
    await expect(c.run(async () => { throw new ApiError(409, 'ID_CONFLICT'); })).rejects.toThrow('ID_CONFLICT');
    expect(await c.run(async (id) => id)).toBe('id-2');
  });

  it('ID_CONFLICT tells staff an earlier try may have been saved and to reload, not that the id is taken', () => {
    const m = errorMessage(new ApiError(409, 'ID_CONFLICT'));
    expect(m).toContain('có thể đã được lưu');
    expect(m).toContain('Tải lại trang');
    expect(m).not.toMatch(/đối tượng khác|another object/);
  });

  it('makes RFC 4122 v4 uuids', () => {
    const a = newUuid();
    expect(a).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
    expect(newUuid()).not.toBe(a);
  });
});
