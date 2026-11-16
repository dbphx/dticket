import { timingSafeEqual } from 'node:crypto';
import { Body, Controller, HttpCode, Inject, Post, Req, Res } from '@nestjs/common';
import type { FastifyReply, FastifyRequest } from 'fastify';
import { z } from 'zod';
import { DevMetrics, RedisHealthMetrics } from '../adapters/metrics.js';
import type { RedisEvent } from '../adapters/redis-events.js';
import { ApiError } from './api-error.js';
import { consoleLog, HTTP_DEPS, type HttpDeps } from './deps.js';

const healthSchema = z.object({ holdP95Ms: z.number().finite(), pgCpu: z.number().finite(), api5xxPct: z.number().finite() });

/** Dev only (not registered when NODE_ENV=production): feeds the brake (§6.4) without CloudWatch. */
@Controller('internal/dev')
export class DevInternalRoutes {
  private readonly health: RedisHealthMetrics;
  constructor(@Inject(HTTP_DEPS) private readonly d: HttpDeps) {
    this.health = new RedisHealthMetrics(d.redis, d.qid);
  }

  @Post('health')
  @HttpCode(204)
  async setHealth(@Body() body: unknown): Promise<void> {
    const p = healthSchema.safeParse(body);
    if (!p.success) throw new ApiError('BAD_REQUEST', 400, { issues: p.error.issues.map((i) => `${i.path.join('.')}: ${i.message}`) });
    const h = { ...p.data, ts: Date.now() };
    if (this.d.adapters.metrics instanceof DevMetrics) this.d.adapters.metrics.set(h);
    // the controller runs in another process and reads this hash (RedisHealthMetrics)
    await this.health.write(h);
  }
}

type EventType = RedisEvent['type'];

/** `{type}` directly (dev), or an SNS envelope whose Message names an ElastiCache event. null = not ours. */
export function eventTypeOf(body: unknown): EventType | null {
  let b = body;
  if (typeof b === 'string') {
    try { b = JSON.parse(b); } catch { return null; }
  }
  if (!b || typeof b !== 'object') return null;
  const o = b as Record<string, unknown>;
  if (o.type === 'FAILOVER' || o.type === 'REBOOT') return o.type;
  if (o.Type !== 'Notification' || typeof o.Message !== 'string') return null;
  let names: string[];
  try {
    const m = JSON.parse(o.Message) as unknown;
    names = m && typeof m === 'object' ? Object.keys(m) : [String(m)];
  } catch {
    names = [o.Message];
  }
  if (names.some((n) => /Failover/i.test(n))) return 'FAILOVER';
  if (names.some((n) => /Reboot|NodeReplace|Recovery/i.test(n))) return 'REBOOT';
  return null;
}

function tokenMatches(expected: string | undefined, given: unknown): boolean {
  if (!expected || typeof given !== 'string') return false;
  const a = Buffer.from(expected);
  const b = Buffer.from(given);
  return a.length === b.length && timingSafeEqual(a, b);
}

/** §9.1: ElastiCache failover/reboot notifications. The controller picks the event up from Redis. */
@Controller('internal')
export class InternalRoutes {
  constructor(@Inject(HTTP_DEPS) private readonly d: HttpDeps) {}

  @Post('redis-events')
  async redisEvent(@Req() req: FastifyRequest, @Res() reply: FastifyReply, @Body() body: unknown): Promise<void> {
    if (!tokenMatches(this.d.internalToken, req.headers['x-internal-token'])) {
      throw new ApiError('UNAUTHENTICATED', 401);
    }
    const type = eventTypeOf(body);
    if (!type) {
      await reply.status(200).send({ ignored: true });
      return;
    }
    const ev: RedisEvent = { type, at: Date.now() };
    await this.d.store.publishFailoverEvent(ev);
    (this.d.log ?? consoleLog).warn('redis event received', ev);
    await reply.status(202).send({ accepted: true, type });
  }
}
