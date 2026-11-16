import { Catch, HttpException, type ArgumentsHost, type ExceptionFilter } from '@nestjs/common';
import type { FastifyReply } from 'fastify';
import { HTTP_STATUS, WrError } from '@dticket/wr-core';
import { AuthError } from '../adapters/access-token.js';
import type { Logger } from '../controller/tick.js';
import { ApiError, messageFor } from './api-error.js';

interface Rendered { status: number; code: string; message: string; details?: object; retryAfterS?: number; setCookie?: string }

/** `{error:{code,message,details}}` for every failure (spec 06 §7.8, base spec §6). */
@Catch()
export class ErrorFilter implements ExceptionFilter {
  constructor(private readonly log: Logger) {}

  catch(err: unknown, host: ArgumentsHost): void {
    const reply = host.switchToHttp().getResponse<FastifyReply>();
    const r = this.render(err);
    if (r.retryAfterS !== undefined) reply.header('retry-after', String(r.retryAfterS));
    if (r.setCookie) reply.header('set-cookie', r.setCookie);
    reply.header('cache-control', 'no-store');
    const error: Record<string, unknown> = { code: r.code, message: r.message };
    if (r.details !== undefined) error.details = r.details;
    void reply.status(r.status).send({ error });
  }

  private render(err: unknown): Rendered {
    if (err instanceof ApiError) {
      return { status: err.status, code: err.code, message: err.message, details: err.details, ...err.opts };
    }
    if (err instanceof WrError) {
      const status = HTTP_STATUS[err.code];
      return { status, code: err.code, message: messageFor(err.code), details: err.details, retryAfterS: status === 503 ? 5 : undefined };
    }
    if (err instanceof AuthError) return { status: 401, code: 'UNAUTHENTICATED', message: messageFor('UNAUTHENTICATED') };
    if (err instanceof HttpException) {
      const status = err.getStatus();
      if (status < 500) return { status, code: status === 404 ? 'NOT_FOUND' : 'BAD_REQUEST', message: err.message };
    }
    // Fastify's own 4xx (bad JSON, unsupported media type, body too large)
    const sc = (err as { statusCode?: unknown } | null)?.statusCode;
    if (typeof sc === 'number' && sc >= 400 && sc < 500) {
      return { status: sc, code: 'BAD_REQUEST', message: (err as Error).message || messageFor('BAD_REQUEST') };
    }
    this.log.error('unhandled error', { err });
    return { status: 500, code: 'INTERNAL', message: messageFor('INTERNAL') };
  }
}
