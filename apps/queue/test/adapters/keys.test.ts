import { describe, it, expect } from 'vitest';
import { generateKeyPair, exportJWK, createLocalJWKSet, jwtVerify, decodeProtectedHeader, type JWK } from 'jose';
import { randomBytes } from 'node:crypto';
import { AdmissionSigner, type AdmissionClaims } from '../../src/keys/admission-signer.js';
import { loadTicketKeyring } from '../../src/keys/ticket-keyring.js';

async function newKey(kid: string) {
  const { privateKey } = await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true });
  return { kid, privateJwk: await exportJWK(privateKey) };
}
const claims = (): AdmissionClaims => {
  const now = Math.floor(Date.now() / 1000);
  return { sub: 'c1', qid: 'main', ep: 7, jti: 'j1', seq: 5, iat: now, nbf: now, exp: now + 900 };
};

describe('AdmissionSigner', () => {
  it('admission token verifies with published JWKS and has iss/aud/exp', async () => {
    const k1 = await newKey('wra-1');
    const k2 = await newKey('wra-2');
    const signer = new AdmissionSigner([k1, k2], 'wra-2');
    const token = await signer.sign(claims());
    expect(decodeProtectedHeader(token)).toMatchObject({ alg: 'EdDSA', kid: 'wra-2' });
    const { payload } = await jwtVerify(token, createLocalJWKSet(signer.jwks() as { keys: JWK[] }), {
      issuer: 'dticket-wr', audience: 'dticket-api',
    });
    expect(payload.sub).toBe('c1');
    expect(payload.qid).toBe('main');
    expect(payload.seq).toBe(5);
    expect(typeof payload.exp).toBe('number');
  });

  it('jwks exposes public keys only (no d), with kid/alg/use', async () => {
    const signer = new AdmissionSigner([await newKey('a'), await newKey('b')], 'a');
    const { keys } = signer.jwks();
    expect(keys).toHaveLength(2);
    for (const k of keys) {
      expect(k).not.toHaveProperty('d');
      expect(k).toMatchObject({ kty: 'OKP', crv: 'Ed25519', alg: 'EdDSA', use: 'sig' });
      expect(k.kid).toBeTruthy();
    }
  });

  it('rejects unknown active kid', async () => {
    expect(() => new AdmissionSigner([], 'x')).toThrow(/active/i);
  });
});

describe('loadTicketKeyring', () => {
  const b64 = (n: number) => randomBytes(n).toString('base64');
  it('loads keys, active kid and compromised list', () => {
    const ring = loadTicketKeyring({
      WR_TICKET_KEYS: JSON.stringify({ k1: b64(32), k2: b64(48) }),
      WR_TICKET_ACTIVE_KID: 'k2',
      WR_TICKET_COMPROMISED_KIDS: 'k1, ',
    });
    expect(ring.activeKid).toBe('k2');
    expect(ring.keys.k1!.length).toBe(32);
    expect([...ring.compromised]).toEqual(['k1']);
  });
  it('compromised is optional', () => {
    const ring = loadTicketKeyring({ WR_TICKET_KEYS: JSON.stringify({ k1: b64(32) }), WR_TICKET_ACTIVE_KID: 'k1' });
    expect(ring.compromised.size).toBe(0);
  });
  it('throws on short key, missing active kid, bad json', () => {
    expect(() => loadTicketKeyring({ WR_TICKET_KEYS: JSON.stringify({ k1: b64(16) }), WR_TICKET_ACTIVE_KID: 'k1' })).toThrow(/32/);
    expect(() => loadTicketKeyring({ WR_TICKET_KEYS: JSON.stringify({ k1: b64(32) }), WR_TICKET_ACTIVE_KID: 'nope' })).toThrow(/nope/);
    expect(() => loadTicketKeyring({ WR_TICKET_KEYS: 'not json', WR_TICKET_ACTIVE_KID: 'k1' })).toThrow(/WR_TICKET_KEYS/);
    expect(() => loadTicketKeyring({})).toThrow(/WR_TICKET/);
  });
});
