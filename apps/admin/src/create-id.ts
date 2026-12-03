// A client id per create submission (GO-API-116): the backoffice sends `id` with POST …/shows and POST
// /v1/admin/venues, and keeps the same id until the submission is settled, so pressing the button again after a
// network error, a 5xx or a timeout (the first try may have been saved with its answer lost) gets the row
// already made (200) instead of a second one. A success, or ID_CONFLICT (an earlier try was saved with other
// fields), ends the submission: the next one gets a new id.
import { ApiError } from './api.js';

/** A random RFC 4122 v4 uuid (crypto.randomUUID needs a secure context; getRandomValues does not). */
export function newUuid(): string {
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6]! & 0x0f) | 0x40;
  b[8] = (b[8]! & 0x3f) | 0x80;
  const x = Array.from(b, (v) => v.toString(16).padStart(2, '0')).join('');
  return `${x.slice(0, 8)}-${x.slice(8, 12)}-${x.slice(12, 16)}-${x.slice(16, 20)}-${x.slice(20)}`;
}

export class CreateId {
  private id: string | null = null;

  constructor(private readonly gen: () => string = newUuid) {}

  /** run sends one try of the submission with its id. */
  async run<T>(send: (id: string) => Promise<T>): Promise<T> {
    this.id ??= this.gen();
    try {
      const v = await send(this.id);
      this.id = null;
      return v;
    } catch (e) {
      if (e instanceof ApiError && e.code === 'ID_CONFLICT') this.id = null;
      throw e;
    }
  }
}
