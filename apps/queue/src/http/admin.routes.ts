import { Body, Controller, Get, HttpCode, Inject, Param, Patch, Post, Query, Req } from '@nestjs/common';
import type { FastifyRequest } from 'fastify';
import { AdminService, type CreateSessionInput, type PatchSessionInput } from '../admin/admin.service.js';
import { HTTP_DEPS, type HttpDeps } from './deps.js';

const obj = (b: unknown): Record<string, unknown> => (b && typeof b === 'object' ? (b as Record<string, unknown>) : {});
const str = (v: unknown): string | undefined => (typeof v === 'string' && v ? v : undefined);

/**
 * Spec 06 §7.7, thin adapter over AdminService. Deliberate deviation: served by queue-http under
 * /admin/v1/waiting-room (the spec puts it on `api`); see admin.service.ts.
 * Auth: StaffAuth (mock: `X-Dev-Staff: <uuid>`); missing/invalid → 401.
 * TODO(spec 04): RBAC `waiting_room.control` + 2FA step-up for every write route.
 */
@Controller('admin/v1/waiting-room/sessions')
export class AdminRoutes {
  constructor(
    @Inject(AdminService) private readonly svc: AdminService,
    @Inject(HTTP_DEPS) private readonly d: HttpDeps,
  ) {}

  private async staff(req: FastifyRequest): Promise<string> {
    return (await this.d.adapters.staffAuth.verify(req)).staffId;
  }

  @Get()
  async list(@Req() req: FastifyRequest) {
    await this.staff(req);
    return { sessions: await this.svc.listSessions() };
  }

  @Post()
  @HttpCode(201)
  async create(@Req() req: FastifyRequest, @Body() body: unknown) {
    const staffId = await this.staff(req);
    return this.svc.createSession(obj(body) as CreateSessionInput, staffId);
  }

  @Get(':id')
  async get(@Req() req: FastifyRequest, @Param('id') id: string) {
    await this.staff(req);
    return this.svc.getSession(id);
  }

  @Patch(':id')
  async patch(@Req() req: FastifyRequest, @Param('id') id: string, @Body() body: unknown) {
    const staffId = await this.staff(req);
    return this.svc.patchSession(id, obj(body) as PatchSessionInput, staffId);
  }

  @Post(':id/actions/:action')
  @HttpCode(200)
  async action(@Req() req: FastifyRequest, @Param('id') id: string, @Param('action') action: string, @Body() body: unknown) {
    const staffId = await this.staff(req);
    return this.svc.action(id, action, staffId, obj(body));
  }

  /** Poll-friendly JSON (§7.7 allows poll 2 s instead of SSE). */
  @Get(':id/live')
  async live(@Req() req: FastifyRequest, @Param('id') id: string) {
    await this.staff(req);
    return this.svc.live(id);
  }

  @Post(':id/revoke')
  @HttpCode(200)
  async revoke(@Req() req: FastifyRequest, @Param('id') id: string, @Body() body: unknown) {
    const staffId = await this.staff(req);
    const b = obj(body);
    return this.svc.revoke(id, b.customerIds as string[], b.reason as string, staffId);
  }

  @Get(':id/flags')
  async flags(@Req() req: FastifyRequest, @Param('id') id: string, @Query() q: Record<string, unknown>) {
    await this.staff(req);
    return { flags: await this.svc.flags(id, { rule: str(q.rule), status: str(q.status) }) };
  }

  @Post(':id/flags/:flagId/dismiss')
  @HttpCode(204)
  async dismiss(@Req() req: FastifyRequest, @Param('id') id: string, @Param('flagId') flagId: string): Promise<void> {
    const staffId = await this.staff(req);
    await this.svc.dismissFlag(id, flagId, staffId);
  }

  @Get(':id/report')
  async report(@Req() req: FastifyRequest, @Param('id') id: string) {
    await this.staff(req);
    return this.svc.report(id);
  }
}
