import { Controller, Get, Header, Inject, Res } from '@nestjs/common';
import type { FastifyReply } from 'fastify';
import { HTTP_DEPS, type HttpDeps } from './deps.js';
import { StatusService } from './status.service.js';

export const STATUS_CACHE_CONTROL = 'public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300';

/** Public routes: no auth, no cfg gate (§7). */
@Controller('wr/v1')
export class StatusRoutes {
  constructor(
    @Inject(StatusService) private readonly status: StatusService,
    @Inject(HTTP_DEPS) private readonly d: HttpDeps,
  ) {}

  @Get('status')
  async get(@Res({ passthrough: true }) reply: FastifyReply): Promise<string> {
    const body = await this.status.body(); // throws before any 200 header is set
    reply.header('cache-control', STATUS_CACHE_CONTROL).type('application/json; charset=utf-8');
    return body;
  }

  @Get('.well-known/jwks.json')
  @Header('cache-control', 'public, max-age=600')
  jwks() {
    return this.d.signer.jwks();
  }
}
