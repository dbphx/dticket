import { createRemoteJWKSet, jwtVerify } from 'jose';

export class AuthError extends Error {
  readonly status = 401 as const;
  constructor(message = 'unauthorized') { super(message); this.name = 'AuthError'; }
}

export interface AccessTokenVerifier {
  verify(bearer: string): Promise<{ customerId: string; claims: Record<string, unknown> }>;
}

/** Shared by mock and real identity: verifies an EdDSA access token against a remote JWKS. */
export class JwksAccessTokenVerifier implements AccessTokenVerifier {
  private readonly jwks;
  constructor(jwksUrl: string, private readonly opts: { issuer: string; audience: string }) {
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
      throw e instanceof AuthError ? e : new AuthError('invalid or expired token');
    }
  }
}
