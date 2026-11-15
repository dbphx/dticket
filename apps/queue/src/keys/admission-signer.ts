import { importJWK, SignJWT, type JWK, type KeyLike } from 'jose';

export interface AdmissionClaims {
  sub: string; qid: 'main'; ep: number; jti: string; seq: number; iat: number; nbf: number; exp: number;
}

export const ADMISSION_ISSUER = 'dticket-wr';
export const ADMISSION_AUDIENCE = 'dticket-api';

/** Ed25519 admission-token signer (spec 06 §5.2). Holds several kids, signs with the active one. */
export class AdmissionSigner {
  private readonly publicKeys: JWK[];
  private readonly imported = new Map<string, Promise<KeyLike | Uint8Array>>();

  constructor(keys: { kid: string; privateJwk: JWK }[], private readonly activeKid: string) {
    if (!keys.some((k) => k.kid === activeKid)) throw new Error(`active admission kid "${activeKid}" not found in keys`);
    this.publicKeys = keys.map(({ kid, privateJwk }) => {
      const { d: _d, ...pub } = privateJwk; // never expose the private scalar
      void _d;
      return { ...pub, kid, alg: 'EdDSA', use: 'sig' };
    });
    for (const { kid, privateJwk } of keys) this.imported.set(kid, importJWK(privateJwk, 'EdDSA'));
  }

  async sign(c: AdmissionClaims): Promise<string> {
    const key = await this.imported.get(this.activeKid)!;
    return new SignJWT({ qid: c.qid, ep: c.ep, seq: c.seq })
      .setProtectedHeader({ alg: 'EdDSA', kid: this.activeKid })
      .setIssuer(ADMISSION_ISSUER).setAudience(ADMISSION_AUDIENCE)
      .setSubject(c.sub).setJti(c.jti)
      .setIssuedAt(c.iat).setNotBefore(c.nbf).setExpirationTime(c.exp)
      .sign(key);
  }

  jwks(): { keys: JWK[] } {
    return { keys: this.publicKeys.map((k) => ({ ...k })) };
  }
}
