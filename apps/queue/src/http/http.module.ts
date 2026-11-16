import 'reflect-metadata';
import { Module, type DynamicModule, type Type } from '@nestjs/common';
import { NestFactory } from '@nestjs/core';
import { FastifyAdapter, type NestFastifyApplication } from '@nestjs/platform-fastify';
import { consoleLog, HTTP_DEPS, type HttpDeps } from './deps.js';
import { AdminService } from '../admin/admin.service.js';
import { AdminRoutes } from './admin.routes.js';
import { ErrorFilter } from './error-filter.js';
import { FlagRecorder } from './flag-recorder.js';
import { DevInternalRoutes, InternalRoutes } from './internal.routes.js';
import { QueueRoutes } from './queue.routes.js';
import { QueueService } from './queue.service.js';
import { StatusRoutes } from './status.routes.js';
import { StatusService } from './status.service.js';
import { WriterLifecycle } from './writer-lifecycle.js';

export type { HttpDeps } from './deps.js';

// No decorator metadata at runtime (tsx/esbuild): every injection names its token with @Inject.
@Module({})
export class HttpModule {
  static forRoot(deps: HttpDeps): DynamicModule {
    // AdminRoutes: deliberate deviation from spec 06 §7.7 (which puts admin on `api`); the logic lives in
    // AdminService so it can move there later.
    const controllers: Type[] = [StatusRoutes, QueueRoutes, InternalRoutes];
    if (deps.adminEnabled ?? deps.nodeEnv !== 'production') controllers.push(AdminRoutes);
    if (deps.nodeEnv !== 'production') controllers.push(DevInternalRoutes);
    return {
      module: HttpModule,
      controllers,
      providers: [
        { provide: HTTP_DEPS, useValue: deps },
        FlagRecorder,
        { provide: QueueService, useFactory: (d: HttpDeps, f: FlagRecorder) => new QueueService(d, f), inject: [HTTP_DEPS, FlagRecorder] },
        {
          provide: AdminService,
          useFactory: (d: HttpDeps) => new AdminService({ repo: d.repo, store: d.store, qid: d.qid, log: d.log }),
          inject: [HTTP_DEPS],
        },
        { provide: StatusService, useFactory: (d: HttpDeps) => new StatusService(d), inject: [HTTP_DEPS] },
        WriterLifecycle,
      ],
    };
  }
}

/** Builds and initialises the app (routes registered, writer started); the caller listens or injects. */
export async function createHttpApp(deps: HttpDeps, opts: { nestLogs?: boolean } = {}): Promise<NestFastifyApplication> {
  const tp = deps.trustProxy ?? 1;
  // hop count as a function (same as proxy-addr's numeric form; the adapter's option type omits numbers)
  const trustProxy = typeof tp === 'number' ? (_addr: string, hop: number) => hop < tp : tp;
  const adapter = new FastifyAdapter({ trustProxy, bodyLimit: 16 * 1024 });
  const app = await NestFactory.create<NestFastifyApplication>(HttpModule.forRoot(deps), adapter, {
    logger: opts.nestLogs ? ['log', 'warn', 'error'] : false,
    abortOnError: false,
  });
  app.useGlobalFilters(new ErrorFilter(deps.log ?? consoleLog));
  await app.init();
  await app.getHttpAdapter().getInstance().ready();
  return app;
}
