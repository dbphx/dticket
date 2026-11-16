// Shared setup for HTTP int tests: real Redis + PG (testkit), an in-process mock-identity, and the
// Nest/Fastify app built exactly as main.ts builds it (minus listen()).
import { randomBytes, randomUUID } from 'node:crypto';
import type { AddressInfo } from 'node:net';
import { exportJWK, generateKeyPair } from 'jose';
import type { NestFastifyApplication } from '@nestjs/platform-fastify';
import { buildMockIdentity } from '@dticket/mock-identity';
import { signTicket, type TicketKeyring } from '@dticket/wr-core';
import { createAdapters, DevMetrics } from '../../src/adapters/index.js';
import { EntryRestorer } from '../../src/controller/recovery.js';
import { AdmissionSigner } from '../../src/keys/admission-signer.js';
import { TicketWriter } from '../../src/pg/ticket-writer.js';
import { createHttpApp, type HttpDeps } from '../../src/http/http.module.js';
import { captureLogger, insertSession, reset, startEnv, stopEnv, type Env } from '../controller/helpers.js';
import type { WrCfg } from '../../src/redis/store.js';

export interface HttpEnv extends Env {
  identity: Awaited<ReturnType<typeof buildMockIdentity>>;
  ring: TicketKeyring;
  signer: AdmissionSigner;
  jwksUrl: string;
}

export async function startHttpEnv(): Promise<HttpEnv> {
  const env = await startEnv();
  const identity = await buildMockIdentity();
  await identity.listen({ port: 0, host: '127.0.0.1' });
  const port = (identity.server.address() as AddressInfo).port;
  const ring: TicketKeyring = {
    activeKid: 'wrt-1',
    keys: { 'wrt-1': randomBytes(32), 'wrt-old': randomBytes(32) },
    compromised: new Set(['wrt-old']),
  };
  const priv = await exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
  const signer = new AdmissionSigner([{ kid: 'wra-1', privateJwk: priv }], 'wra-1');
  return { ...env, identity, ring, signer, jwksUrl: `http://127.0.0.1:${port}/.well-known/jwks.json` };
}

export async function stopHttpEnv(e: HttpEnv | undefined): Promise<void> {
  if (!e) return;
  await e.identity.close();
  await stopEnv(e);
}

export interface App {
  app: NestFastifyApplication;
  deps: HttpDeps;
  writer: TicketWriter;
  metrics: DevMetrics;
  logs: ReturnType<typeof captureLogger>;
}

export async function makeApp(e: HttpEnv, over: Partial<HttpDeps> = {}): Promise<App> {
  const adapters = createAdapters({ IDENTITY_JWKS_URL: e.jwksUrl });
  const logs = captureLogger();
  const writer = new TicketWriter(e.repo, { intervalMs: 3_600_000, onError: (err) => logs.error('flush failed', err) });
  const deps: HttpDeps = {
    redis: e.r.redis, store: e.r.store, repo: e.repo, ring: e.ring, signer: e.signer, adapters, writer,
    restorer: new EntryRestorer(e.r.store, e.repo), internalToken: 'itok', nodeEnv: 'test',
    instanceId: 'http-test', qid: 'main', writerLagIntervalMs: 3_600_000, log: logs,
    ...over,
  };
  const app = await createHttpApp(deps);
  return { app, deps, writer: deps.writer, metrics: adapters.metrics as DevMetrics, logs };
}

export async function token(
  e: HttpEnv, o: { customerId?: string; phoneVerified?: boolean; blocked?: boolean; accountCreatedAt?: number } = {},
) {
  const r = await e.identity.inject({ method: 'POST', url: '/dev/token', payload: { customerId: o.customerId ?? randomUUID(), ...o } });
  const b = r.json() as { accessToken: string; customerId: string };
  return { cid: b.customerId, auth: `Bearer ${b.accessToken}` };
}

/** PG session + Redis cfg (sessionId linked) + boot. Returns the session id. */
export async function seed(e: HttpEnv, cfg: Partial<WrCfg> = {}, pgState = 'ACTIVE'): Promise<string> {
  await reset(e);
  const sid = await insertSession(e.pg.pool, { state: pgState, epoch: cfg.epoch ?? 7 });
  await e.h.setCfg({ sessionId: sid, ...cfg });
  return sid;
}

export function ticketFor(e: HttpEnv, cid: string, seq: number | null, over: { ep?: number; kid?: string; qid?: string } = {}) {
  return signTicket({ v: 1, kid: over.kid ?? 'wrt-1', qid: over.qid ?? 'main', ep: over.ep ?? 7, cid, seq, iat: Math.floor(Date.now() / 1000) },
    { ...e.ring, compromised: new Set() });
}

export function cookieOf(res: { headers: Record<string, unknown> }, name: string): string | undefined {
  const raw = res.headers['set-cookie'];
  const list = Array.isArray(raw) ? raw : raw === undefined ? [] : [String(raw)];
  return list.find((c: string) => c.startsWith(`${name}=`));
}

export { randomUUID };
