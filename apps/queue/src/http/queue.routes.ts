import { Body, Controller, Delete, Get, HttpCode, Inject, Post, Req, Res } from '@nestjs/common';
import type { FastifyReply, FastifyRequest } from 'fastify';
import { HTTP_DEPS, type HttpDeps } from './deps.js';
import { QueueService } from './queue.service.js';
import { admissionCookie, authenticate, cookie, ticketCookie } from './request.js';

/**
 * Task 12 fix: origin responses carry `serverTime` (ms), the waiting page's clock source. Never added to
 * /status, which a CDN may serve stale.
 */
const stamped = <T extends object>(body: T): T & { serverTime: number } => ({ ...body, serverTime: Date.now() });

const obj = (b: unknown): Record<string, unknown> => (b && typeof b === 'object' ? (b as Record<string, unknown>) : {});

/** Spec 06 §7.2–7.5. Order on every route: cfg gate (503 WR_RECOVERING), then the bearer token. */
@Controller('wr/v1')
export class QueueRoutes {
  constructor(
    @Inject(QueueService) private readonly svc: QueueService,
    @Inject(HTTP_DEPS) private readonly d: HttpDeps,
  ) {}

  @Post('join')
  @HttpCode(200)
  async join(@Req() req: FastifyRequest, @Res({ passthrough: true }) reply: FastifyReply, @Body() body: unknown) {
    const cfg = await this.svc.requireCfg();
    const who = await authenticate(this.d.adapters.accessToken, req, this.d);
    const r = await this.svc.join(cfg, who, obj(body));
    reply.header('set-cookie', ticketCookie(r.ticket));
    return stamped(r);
  }

  @Post('redeem')
  @HttpCode(200)
  async redeem(@Req() req: FastifyRequest, @Res({ passthrough: true }) reply: FastifyReply, @Body() body: unknown) {
    const cfg = await this.svc.requireCfg();
    const who = await authenticate(this.d.adapters.accessToken, req, this.d);
    const r = await this.svc.redeem(cfg, who, obj(body));
    reply.header('set-cookie', admissionCookie(r.admission, (r.expiresAtMs - Date.now()) / 1000));
    return stamped({ admission: r.admission, expiresAt: new Date(r.expiresAtMs).toISOString() });
  }

  @Get('me')
  async me(@Req() req: FastifyRequest, @Res({ passthrough: true }) reply: FastifyReply) {
    const cfg = await this.svc.requireCfg();
    const who = await authenticate(this.d.adapters.accessToken, req, this.d);
    const r = await this.svc.me(cfg, who, [cookie(req, 'dt_wrt'), req.headers['x-queue-ticket']]);
    reply.header('set-cookie', ticketCookie(r.ticket));
    return stamped(r);
  }

  @Delete('me')
  @HttpCode(204)
  async leave(@Req() req: FastifyRequest): Promise<void> {
    const cfg = await this.svc.requireCfg();
    const who = await authenticate(this.d.adapters.accessToken, req, this.d);
    await this.svc.leave(cfg, who);
  }
}
