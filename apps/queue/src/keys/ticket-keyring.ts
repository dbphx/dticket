import { z } from 'zod';
import type { TicketKeyring } from '@dticket/wr-core';

type Env = Record<string, string | undefined>;

const schema = z.object({
  WR_TICKET_KEYS: z.string({ required_error: 'WR_TICKET_KEYS is required' }).min(1, 'WR_TICKET_KEYS is required'),
  WR_TICKET_ACTIVE_KID: z.string({ required_error: 'WR_TICKET_ACTIVE_KID is required' }).min(1, 'WR_TICKET_ACTIVE_KID is required'),
  WR_TICKET_COMPROMISED_KIDS: z.string().optional(),
});

const fail = (msg: string): never => { throw new Error(`invalid ticket keyring config: ${msg}`); };

/** Loads the HMAC ticket keyring (spec 06 §5.1) from env. Throws a clear error on invalid input. */
export function loadTicketKeyring(env: Env): TicketKeyring {
  const parsed = schema.safeParse(env);
  if (!parsed.success) return fail(parsed.error.issues.map((i) => i.message).join('; '));
  const { WR_TICKET_KEYS, WR_TICKET_ACTIVE_KID, WR_TICKET_COMPROMISED_KIDS } = parsed.data;

  let raw: unknown;
  try { raw = JSON.parse(WR_TICKET_KEYS); } catch { return fail('WR_TICKET_KEYS is not valid JSON'); }
  const map = z.record(z.string().min(1), z.string()).safeParse(raw);
  if (!map.success || Object.keys(map.data).length === 0) {
    return fail('WR_TICKET_KEYS must be a non-empty JSON object {"<kid>":"<base64>"}');
  }

  const keys: Record<string, Buffer> = {};
  for (const [kid, b64] of Object.entries(map.data)) {
    const buf = Buffer.from(b64, 'base64');
    if (buf.length < 32) return fail(`key "${kid}" must decode to at least 32 bytes (got ${buf.length})`);
    keys[kid] = buf;
  }
  if (!(WR_TICKET_ACTIVE_KID in keys)) return fail(`active kid "${WR_TICKET_ACTIVE_KID}" not found in WR_TICKET_KEYS`);

  const compromised = new Set((WR_TICKET_COMPROMISED_KIDS ?? '').split(',').map((s) => s.trim()).filter(Boolean));
  return { activeKid: WR_TICKET_ACTIVE_KID, keys, compromised };
}
