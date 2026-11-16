import { createRemoteJWKSet, jwtVerify } from 'jose';
import { WrError } from '@dticket/wr-core';
import { silentLogger, type Clock, type GuardLogger } from './util.js';

export const ADMISSION_ISSUER = 'dticket-wr';
export const ADMISSION_AUDIENCE = 'dticket-api';
export const ADMISSION_HEADER = 'x-admission-token';
export const ADMISSION_COOKIE = 'dt_wr';

export interface VerifiedAdmission { sub: string; jti: string; ep: number; seq?: number; exp: number }

type HeaderValue = string | string[] | undefined;

/** §7.9 step 2: `X-Admission-Token` first, then the `dt_wr` cookie. */
export function extractToken(headers: Record<string, HeaderValue>, cookies: Record<string, string | undefined> = {}): string | null {
  const raw = headers[ADMISSION_HEADER] ?? headers['X-Admission-Token'];
  const h = Array.isArray(raw) ? raw[0] : raw;
  if (h && h.trim()) return h.trim();
  const c = cookies[ADMISSION_COOKIE];
  return c && c.trim() ? c.trim() : null;
}

/** Minimal Cookie header parser (no dependency): `a=b; c=d`. */
export function parseCookies(header: HeaderValue): Record<string, string> {
  const out: Record<string, string> = {};
  const h = Array.isArray(header) ? header.join('; ') : header;
  if (!h) return out;
  for (const part of h.split(';')) {
    const i = part.indexOf('=');
    if (i <= 0) continue;
    const name = part.slice(0, i).trim();
    let value = part.slice(i + 1).trim();
    if (value.startsWith('"') && value.endsWith('"')) value = value.slice(1, -1);
    try { value = decodeURIComponent(value); } catch { /* keep raw */ }
    if (!(name in out)) out[name] = value;
  }
  return out;
}

/** §7.9 step 3, signature and registered claims. ep/sub against the session/customer are the guard's job. */
export class AdmissionVerifier {
  private readonly jwks: ReturnType<typeof createRemoteJWKSet>;
  private readonly clock: Clock;
  private readonly log: GuardLogger;

  constructor(o: { jwksUrl: string; clock?: Clock; jwksCacheMaxAgeMs?: number; logger?: GuardLogger }) {
    // §5.2: JWKS cached 10 min
    this.jwks = createRemoteJWKSet(new URL(o.jwksUrl), { cacheMaxAge: o.jwksCacheMaxAgeMs ?? 600_000 });
    this.clock = o.clock ?? Date.now;
    this.log = o.logger ?? silentLogger;
  }

  async verify(token: string): Promise<VerifiedAdmission> {
    let payload;
    try {
      ({ payload } = await jwtVerify(token, this.jwks, {
        algorithms: ['EdDSA'], issuer: ADMISSION_ISSUER, audience: ADMISSION_AUDIENCE, clockTolerance: 5,
        currentDate: new Date(this.clock()),
      }));
    } catch (err) {
      const code = (err as { code?: unknown }).code;
      if (code === 'ERR_JWT_EXPIRED') throw new WrError('ADMISSION_EXPIRED');
      if (typeof code !== 'string' || !code.startsWith('ERR_J')) {
        // not a token problem (JWKS fetch failed, …): still INVALID per §7.9, but worth a log line
        this.log.warn('admission guard: token verification failed for a non-token reason', { err: String(err) });
      }
      throw new WrError('ADMISSION_INVALID');
    }
    const { sub, jti, ep, seq, exp } = payload as Record<string, unknown>;
    if (typeof sub !== 'string' || !sub || typeof jti !== 'string' || !jti
      || typeof ep !== 'number' || !Number.isInteger(ep) || typeof exp !== 'number') {
      throw new WrError('ADMISSION_INVALID');
    }
    return { sub, jti, ep, exp, seq: typeof seq === 'number' ? seq : undefined };
  }
}
