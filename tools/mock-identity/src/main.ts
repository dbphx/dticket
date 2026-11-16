import Fastify from 'fastify';
import { exportJWK, generateKeyPair, importJWK, SignJWT, type JWK } from 'jose';
import { v7 as uuidv7 } from 'uuid';
import { fileURLToPath } from 'node:url';

export interface MockIdentityOpts {
  privateJwk?: JWK;
  kid?: string;
  logger?: boolean;
  /** Token lifetime in seconds (default 900 = 15 min). Tests may pass a negative value to mint expired tokens. */
  ttlSeconds?: number;
}

export const MOCK_ISSUER = 'mock-identity';
export const MOCK_AUDIENCE = 'dticket';

/** Dev-only identity provider: JWKS plus an unauthenticated token minting endpoint. */
export async function buildMockIdentity(opts: MockIdentityOpts = {}) {
  const kid = opts.kid ?? 'mid-dev-1';
  const privateJwk = opts.privateJwk
    ?? await exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
  const { d: _d, ...pub } = privateJwk;
  void _d;
  const publicJwk: JWK = { ...pub, kid, alg: 'EdDSA', use: 'sig' };
  const key = await importJWK(privateJwk, 'EdDSA');

  const app = Fastify({ logger: opts.logger ?? false });

  app.get('/.well-known/jwks.json', async (_req, reply) => {
    reply.header('cache-control', 'public, max-age=60');
    return { keys: [publicJwk] };
  });

  app.post('/dev/token', async (req) => {
    const b = (req.body ?? {}) as { customerId?: string; phoneVerified?: boolean; blocked?: boolean; accountCreatedAt?: number };
    const customerId = typeof b.customerId === 'string' && b.customerId ? b.customerId : uuidv7();
    const claims: Record<string, unknown> = { phone_verified: b.phoneVerified ?? true, blocked: b.blocked ?? false };
    // account age (seconds since epoch) for the waiting room's NEW_ACCOUNT_BURST rule; omitted = unknown
    if (typeof b.accountCreatedAt === 'number' && Number.isFinite(b.accountCreatedAt)) {
      claims.account_created_at = Math.floor(b.accountCreatedAt);
    }
    const accessToken = await new SignJWT(claims)
      .setProtectedHeader({ alg: 'EdDSA', kid })
      .setIssuer(MOCK_ISSUER).setAudience(MOCK_AUDIENCE).setSubject(customerId)
      .setIssuedAt().setExpirationTime(Math.floor(Date.now() / 1000) + (opts.ttlSeconds ?? 900))
      .sign(key);
    return { accessToken, customerId };
  });

  return app;
}

async function run() {
  const raw = process.env.MOCK_IDENTITY_PRIVATE_JWK;
  const app = await buildMockIdentity({
    privateJwk: raw ? (JSON.parse(raw) as JWK) : undefined,
    kid: process.env.MOCK_IDENTITY_KID,
    logger: true,
  });
  await app.listen({ port: Number(process.env.PORT ?? 4010), host: process.env.HOST ?? '127.0.0.1' });
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  run().catch((e) => { console.error(e); process.exit(1); });
}
