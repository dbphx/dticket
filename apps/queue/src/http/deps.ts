import type { Redis } from 'ioredis';
import type { TicketKeyring } from '@dticket/wr-core';
import type { Adapters } from '../adapters/index.js';
import type { EntryRestorer } from '../controller/recovery.js';
import type { Logger } from '../controller/tick.js';
import type { AdmissionSigner } from '../keys/admission-signer.js';
import type { WrRepo } from '../pg/repo.js';
import type { TicketWriter } from '../pg/ticket-writer.js';
import type { WrStore } from '../redis/store.js';

/** Everything the http role needs; main.ts builds it from config, tests build it by hand. */
export interface HttpDeps {
  redis: Redis;
  store: WrStore;
  repo: WrRepo;
  ring: TicketKeyring;
  signer: AdmissionSigner;
  adapters: Adapters;
  /** Started on app bootstrap, stopped (final flush) on app close. */
  writer: TicketWriter;
  restorer: EntryRestorer;
  /** Guards POST /internal/redis-events; undefined = always 401. */
  internalToken: string | undefined;
  /** 'production' disables the /internal/dev/* routes. */
  nodeEnv: string | undefined;
  /** Field name in `wr:{qid}:writerLag`. */
  instanceId: string;
  qid: 'main';
  /**
   * Fastify trustProxy: hops (default 1 = the local nginx / one ALB) or trusted proxy CIDRs. The client IP
   * is req.ip, i.e. the address the trusted proxy appended, never a client-supplied X-Forwarded-For entry.
   */
  trustProxy?: number | string[];
  /** Prefer CloudFront-Viewer-Address (only behind CloudFront, which overwrites it). */
  trustCloudfrontHeader?: boolean;
  /**
   * Register the admin routes (§7.7, temporarily on queue-http). Undefined = on unless nodeEnv is
   * 'production'. Production deployments that set it must also restrict /admin/* at the edge.
   */
  adminEnabled?: boolean;
  /** Default 5 000. */
  writerLagIntervalMs?: number;
  log?: Logger;
}

export const HTTP_DEPS = Symbol('HTTP_DEPS');

export const consoleLog: Logger = {
  info: (m, x) => console.info(`[queue-http] ${m}`, x ?? ''),
  warn: (m, x) => console.warn(`[queue-http] ${m}`, x ?? ''),
  error: (m, x) => console.error(`[queue-http] ${m}`, x ?? ''),
};
