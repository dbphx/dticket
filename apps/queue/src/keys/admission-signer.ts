import { importJWK, SignJWT, type JWK, type KeyLike } from 'jose';
import { z } from 'zod';

export interface AdmissionClaims {
  sub: string; qid: 'main'; ep: number; jti: string; seq: number; iat: number; nbf: number; exp: number;
}

export const ADMISSION_ISSUER = 'dticket-wr';
export const ADMISSION_AUDIENCE = 'dticket-api';

/** Ed25519 admission-token signer (spec 06 §5.2). Holds several kids, signs with the active one. */
export class AdmissionSigner {
  private readonly publicKeys: JWK[];
  private readonly imported = new Map<string, Promise<KeyLike | Uint8Array>>();

  constructor(keys: { kid: string; privateJwk: JWK }[], readonly activeKid: string) {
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

type Env = Record<string, string | undefined>;

const envSchema = z.object({
  WR_ADMISSION_KEYS: z.string({ required_error: 'WR_ADMISSION_KEYS is required' }).min(1, 'WR_ADMISSION_KEYS is required'),
  WR_ADMISSION_ACTIVE_KID: z.string({ required_error: 'WR_ADMISSION_ACTIVE_KID is required' }).min(1, 'WR_ADMISSION_ACTIVE_KID is required'),
});

const keysSchema = z.array(z.object({
  kid: z.string().min(1),
  privateJwk: z.object({ kty: z.literal('OKP'), crv: z.literal('Ed25519'), x: z.string().min(1), d: z.string().optional() }).passthrough(),
})).min(1);

const fail = (msg: string): never => { throw new Error(`invalid admission key config: ${msg}`); };

/** Loads the Ed25519 admission signer (spec 06 §5.2) from env: `WR_ADMISSION_KEYS` = JSON [{kid, privateJwk}]. */
export function loadAdmissionSigner(env: Env): AdmissionSigner {
  const parsed = envSchema.safeParse(env);
  if (!parsed.success) return fail(parsed.error.issues.map((i) => i.message).join('; '));
  let raw: unknown;
  try { raw = JSON.parse(parsed.data.WR_ADMISSION_KEYS); } catch { return fail('WR_ADMISSION_KEYS is not valid JSON'); }
  const keys = keysSchema.safeParse(raw);
  if (!keys.success) return fail('WR_ADMISSION_KEYS must be a non-empty JSON array [{"kid":"...","privateJwk":{"kty":"OKP","crv":"Ed25519",...}}]');
  const kids = new Set<string>();
  for (const k of keys.data) {
    if (!k.privateJwk.d) return fail(`key "${k.kid}" has no private part (d)`);
    if (kids.has(k.kid)) return fail(`duplicate kid "${k.kid}"`);
    kids.add(k.kid);
  }
  const active = parsed.data.WR_ADMISSION_ACTIVE_KID;
  if (!kids.has(active)) return fail(`active kid "${active}" not found in WR_ADMISSION_KEYS`);
  return new AdmissionSigner(keys.data.map((k) => ({ kid: k.kid, privateJwk: k.privateJwk as JWK })), active);
}
