// Process configuration: every env var is parsed once at startup; anything wrong stops the process
// with one message naming every problem (main.ts → loadConfigOrExit).
import { z } from 'zod';
import type { TicketKeyring } from '@dticket/wr-core';
import { createAdapters, type Adapters } from './adapters/index.js';
import { loadAdmissionSigner, type AdmissionSigner } from './keys/admission-signer.js';
import { loadTicketKeyring } from './keys/ticket-keyring.js';

type Env = Record<string, string | undefined>;

const schema = z.object({
  WR_ROLE: z.enum(['http', 'controller'], { errorMap: () => ({ message: 'WR_ROLE must be "http" or "controller"' }) }),
  DATABASE_URL: z.string({ required_error: 'DATABASE_URL is required' }).url('DATABASE_URL must be a URL'),
  REDIS_URL: z.string({ required_error: 'REDIS_URL is required' }).url('REDIS_URL must be a URL'),
  PORT: z.coerce.number({ invalid_type_error: 'PORT must be a number' }).int('PORT must be an integer')
    .min(1, 'PORT must be 1..65535').max(65535, 'PORT must be 1..65535').default(3000),
  HOST: z.string().min(1).default('0.0.0.0'),
  NODE_ENV: z.string().optional(),
  INTERNAL_TOKEN: z.string().optional(),
  TRUST_PROXY_HOPS: z.coerce.number({ invalid_type_error: 'TRUST_PROXY_HOPS must be a number' })
    .int('TRUST_PROXY_HOPS must be an integer').min(0, 'TRUST_PROXY_HOPS must be >= 0').default(1),
  TRUST_PROXY_CIDRS: z.string().optional(),
  ADMIN_ENABLED: z.enum(['true', 'false'], { errorMap: () => ({ message: 'ADMIN_ENABLED must be "true" or "false"' }) })
    .optional(),
  TRUST_CLOUDFRONT_HEADER: z.enum(['true', 'false'], { errorMap: () => ({ message: 'TRUST_CLOUDFRONT_HEADER must be "true" or "false"' }) })
    .default('false'),
  PG_POOL_MAX: z.coerce.number({ invalid_type_error: 'PG_POOL_MAX must be a number' })
    .int('PG_POOL_MAX must be an integer').min(1, 'PG_POOL_MAX must be >= 1').optional(),
  PG_CONNECT_TIMEOUT_MS: z.coerce.number({ invalid_type_error: 'PG_CONNECT_TIMEOUT_MS must be a number' })
    .int('PG_CONNECT_TIMEOUT_MS must be an integer').min(1, 'PG_CONNECT_TIMEOUT_MS must be >= 1').optional(),
});

/** S4 (benchmark B2): queue-http serves the synchronous admission INSERTs, so its pool is larger. */
const PG_POOL_MAX_DEFAULT = { http: 25, controller: 10 } as const;
/** http: a PG call must fail fast rather than wait (see main.ts). The controller waits (no timeout). */
const PG_CONNECT_TIMEOUT_MS_HTTP = 3_000;

export interface AppConfig {
  role: 'http' | 'controller';
  port: number;
  host: string;
  databaseUrl: string;
  redisUrl: string;
  nodeEnv: string | undefined;
  /** Guards POST /internal/redis-events; unset = the route always answers 401. */
  internalToken: string | undefined;
  qid: 'main';
  /** Hops (TRUST_PROXY_HOPS, default 1) or CIDRs (TRUST_PROXY_CIDRS, wins when set). */
  trustProxy: number | string[];
  trustCloudfrontHeader: boolean;
  /** PG pool size (PG_POOL_MAX; default 25 for http, 10 for the controller). */
  pgPoolMax: number;
  /** PG connect timeout in ms (PG_CONNECT_TIMEOUT_MS; default 3000 for http, none for the controller). */
  pgConnectTimeoutMs: number | undefined;
  /** Admin routes on queue-http (ADMIN_ENABLED; default true outside production, false in production). */
  adminEnabled: boolean;
  adapters: Adapters;
  /** http role only. */
  ring?: TicketKeyring;
  signer?: AdmissionSigner;
}

const blankToUndefined = (env: Env): Env =>
  Object.fromEntries(Object.entries(env).map(([k, v]) => [k, v === '' ? undefined : v]));

/** Throws one Error listing every problem. */
export function loadConfig(rawEnv: Env): AppConfig {
  const env = blankToUndefined(rawEnv);
  const problems: string[] = [];
  const parsed = schema.safeParse({ ...env, PORT: env.PORT ?? env.QUEUE_HTTP_PORT });
  if (!parsed.success) problems.push(...parsed.error.issues.map((i) => i.message));
  const role = parsed.success ? parsed.data.WR_ROLE : env.WR_ROLE;
  const prod = env.NODE_ENV === 'production';

  const attempt = <T>(f: () => T): T | undefined => {
    try { return f(); } catch (e) { problems.push((e as Error).message); return undefined; }
  };
  const adapters = attempt(() => createAdapters(env));
  let ring: TicketKeyring | undefined;
  let signer: AdmissionSigner | undefined;
  if (role === 'http') {
    ring = attempt(() => loadTicketKeyring(env));
    signer = attempt(() => loadAdmissionSigner(env));
    if (prod && (!env.INTERNAL_TOKEN || env.INTERNAL_TOKEN.length < 16)) {
      problems.push('INTERNAL_TOKEN (>= 16 chars) is required in production');
    }
  }

  if (problems.length || !parsed.success || !adapters) {
    throw new Error(`invalid configuration:\n  - ${problems.join('\n  - ')}`);
  }
  const d = parsed.data;
  return {
    role: d.WR_ROLE, port: d.PORT, host: d.HOST, databaseUrl: d.DATABASE_URL, redisUrl: d.REDIS_URL,
    nodeEnv: d.NODE_ENV, internalToken: d.INTERNAL_TOKEN, qid: 'main', adapters, ring, signer,
    trustProxy: d.TRUST_PROXY_CIDRS
      ? d.TRUST_PROXY_CIDRS.split(',').map((x) => x.trim()).filter(Boolean)
      : d.TRUST_PROXY_HOPS,
    trustCloudfrontHeader: d.TRUST_CLOUDFRONT_HEADER === 'true',
    pgPoolMax: d.PG_POOL_MAX ?? PG_POOL_MAX_DEFAULT[d.WR_ROLE],
    pgConnectTimeoutMs: d.PG_CONNECT_TIMEOUT_MS ?? (d.WR_ROLE === 'http' ? PG_CONNECT_TIMEOUT_MS_HTTP : undefined),
    adminEnabled: d.ADMIN_ENABLED ? d.ADMIN_ENABLED === 'true' : !prod,
  };
}

export function loadConfigOrExit(env: Env = process.env): AppConfig {
  try {
    return loadConfig(env);
  } catch (e) {
    console.error(`[queue] ${(e as Error).message}`);
    process.exit(1);
  }
}
