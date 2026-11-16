import {
  createLocalJWKSet, createRemoteJWKSet, experimental_jwksCache, jwtVerify,
  type JSONWebKeySet, type JWTPayload, type JWTVerifyGetKey,
} from 'jose';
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

/** Token problems (M1). Anything else (fetch failure, timeout, non-200, bad JWKS) is infrastructure. */
const TOKEN_INVALID_CODES = new Set([
  'ERR_JWT_CLAIM_VALIDATION_FAILED', 'ERR_JWS_SIGNATURE_VERIFICATION_FAILED', 'ERR_JWS_INVALID', 'ERR_JWT_INVALID',
  'ERR_JOSE_ALG_NOT_ALLOWED', 'ERR_JWKS_NO_MATCHING_KEY',
]);

type Outcome = 'expired' | 'invalid' | 'infra';
function classify(err: unknown): Outcome {
  const code = (err as { code?: unknown }).code;
  if (code === 'ERR_JWT_EXPIRED') return 'expired';
  return typeof code === 'string' && TOKEN_INVALID_CODES.has(code) ? 'invalid' : 'infra';
}

/** A JWKS refetch failed this recently → go straight to the last good set (no per-request fetch timeout). */
const REMOTE_BACKOFF_MS = 5_000;

/**
 * §7.9 step 3, signature and registered claims. ep/sub against the session/customer are the guard's job.
 * JWKS: jose's remote set (cache 10 min, fetch timeout 500 ms). The last JWKS fetched successfully is kept;
 * when the remote set fails for an infrastructure reason (queue down, timeout, non-200), verification is
 * retried once against that last good set, so a stale cache never turns into an outage. Real signature or
 * claim failures stay INVALID. With no last good set an infra failure is a transient 503 INVENTORY_BUSY.
 */
export class AdmissionVerifier {
  private readonly jwks: ReturnType<typeof createRemoteJWKSet>;
  /** Filled by jose on every successful fetch (`experimental_jwksCache`). */
  private readonly cache: { uat?: number; jwks?: JSONWebKeySet } = {};
  private local: { jwks: JSONWebKeySet; set: ReturnType<typeof createLocalJWKSet> } | null = null;
  private remoteFailedAt = Number.NEGATIVE_INFINITY;
  private readonly clock: Clock;
  private readonly log: GuardLogger;

  constructor(o: { jwksUrl: string; clock?: Clock; jwksCacheMaxAgeMs?: number; jwksTimeoutMs?: number; logger?: GuardLogger }) {
    // §5.2: JWKS cached 10 min
    this.jwks = createRemoteJWKSet(new URL(o.jwksUrl), {
      cacheMaxAge: o.jwksCacheMaxAgeMs ?? 600_000, timeoutDuration: o.jwksTimeoutMs ?? 500,
      [experimental_jwksCache]: this.cache,
    } as Parameters<typeof createRemoteJWKSet>[1]);
    this.clock = o.clock ?? Date.now;
    this.log = o.logger ?? silentLogger;
  }

  async verify(token: string): Promise<VerifiedAdmission> {
    const viaLocal = this.lastGood() && Date.now() - this.remoteFailedAt < REMOTE_BACKOFF_MS;
    let payload: JWTPayload;
    try {
      payload = await this.attempt(token, viaLocal ? this.lastGood()! : this.jwks);
    } catch (err) {
      const c = classify(err);
      if (c === 'expired') throw new WrError('ADMISSION_EXPIRED');
      if (c === 'invalid') throw new WrError('ADMISSION_INVALID');
      this.log.warn('admission guard: JWKS / verification infrastructure failure', { err: String(err), viaLocal });
      if (!viaLocal) this.remoteFailedAt = Date.now();
      const last = viaLocal ? null : this.lastGood();
      if (!last) throw new WrError('INVENTORY_BUSY', { retryAfterS: 1 });
      try {
        payload = await this.attempt(token, last);
      } catch (err2) {
        const c2 = classify(err2);
        if (c2 === 'expired') throw new WrError('ADMISSION_EXPIRED');
        if (c2 === 'invalid') throw new WrError('ADMISSION_INVALID');
        throw new WrError('INVENTORY_BUSY', { retryAfterS: 1 });
      }
    }
    const { sub, jti, ep, seq, exp } = payload as Record<string, unknown>;
    if (typeof sub !== 'string' || !sub || typeof jti !== 'string' || !jti
      || typeof ep !== 'number' || !Number.isInteger(ep) || typeof exp !== 'number') {
      throw new WrError('ADMISSION_INVALID');
    }
    return { sub, jti, ep, exp, seq: typeof seq === 'number' ? seq : undefined };
  }

  private async attempt(token: string, keys: JWTVerifyGetKey): Promise<JWTPayload> {
    const { payload } = await jwtVerify(token, keys, {
      algorithms: ['EdDSA'], issuer: ADMISSION_ISSUER, audience: ADMISSION_AUDIENCE, clockTolerance: 5,
      currentDate: new Date(this.clock()),
    });
    return payload;
  }

  /** Local key set built from the last JWKS jose fetched successfully, or null before the first fetch. */
  private lastGood(): JWTVerifyGetKey | null {
    const j = this.cache.jwks;
    if (!j) return null;
    if (this.local?.jwks !== j) this.local = { jwks: j, set: createLocalJWKSet(j) };
    return this.local.set;
  }
}
