import { createRemoteJWKSet, jwtVerify } from 'jose';

export class AuthError extends Error {
  readonly status = 401 as const;
  constructor(message = 'unauthorized') { super(message); this.name = 'AuthError'; }
}

/** True for JWKS fetch/timeout/network failures, false for ordinary token rejections (jose ERR_JWT_*, ERR_JWS_*, ...). */
function isInfraFailure(e: unknown): boolean {
  const code = (e as { code?: unknown } | null)?.code;
  if (code === 'ERR_JWKS_TIMEOUT' || code === 'ERR_JOSE_GENERIC') return true;
  return !(typeof code === 'string' && code.startsWith('ERR_J'));
}

export interface AccessTokenVerifier {
  verify(bearer: string): Promise<{ customerId: string; claims: Record<string, unknown> }>;
}

/** Shared by mock and real identity: verifies an EdDSA access token against a remote JWKS. */
export class JwksAccessTokenVerifier implements AccessTokenVerifier {
  private readonly jwks;
  constructor(
    jwksUrl: string,
    private readonly opts: { issuer: string; audience: string; onError?: (e: unknown) => void },
  ) {
    this.jwks = createRemoteJWKSet(new URL(jwksUrl));
  }

  /** @param bearer raw Authorization header value, e.g. `Bearer abc`. */
  async verify(bearer: string) {
    const m = typeof bearer === 'string' ? /^Bearer\s+(\S+)$/i.exec(bearer.trim()) : null;
    if (!m) throw new AuthError('missing bearer token');
    try {
      const { payload } = await jwtVerify(m[1]!, this.jwks, {
        issuer: this.opts.issuer, audience: this.opts.audience, algorithms: ['EdDSA'],
      });
      if (typeof payload.sub !== 'string' || !payload.sub) throw new AuthError('token has no sub');
      return { customerId: payload.sub, claims: payload as Record<string, unknown> };
    } catch (e) {
      if (e instanceof AuthError) throw e;
      // Infrastructure failures (JWKS fetch/timeout) must not look like plain bad tokens.
      if (isInfraFailure(e)) {
        try { (this.opts.onError ?? ((x) => console.error('JWKS fetch failure', x)))(e); } catch { /* a faulty logger must not turn a 401 into a 500 */ }
      }
      throw new AuthError('invalid or expired token');
    }
  }
}
