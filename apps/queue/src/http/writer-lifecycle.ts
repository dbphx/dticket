import { Inject, Injectable, type OnApplicationBootstrap, type OnApplicationShutdown } from '@nestjs/common';
import { wrKeys } from '@dticket/wr-core';
import { consoleLog, HTTP_DEPS, type HttpDeps } from './deps.js';

export const WRITER_LAG_TTL_S = 30;

/**
 * The http role owns the TicketWriter: started on bootstrap, stopped with a final flush on close.
 * Publishes its lag to `wr:{qid}:writerLag` (HASH {instanceId: 'lagMs:publishedAtMs'}, TTL 30 s); the
 * controller hard-pauses when the freshest max exceeds 30 s (§9.2).
 */
@Injectable()
export class WriterLifecycle implements OnApplicationBootstrap, OnApplicationShutdown {
  private timer: NodeJS.Timeout | null = null;

  constructor(@Inject(HTTP_DEPS) private readonly d: HttpDeps) {}

  onApplicationBootstrap(): void {
    this.d.writer.start();
    this.timer = setInterval(() => void this.publishLag(), this.d.writerLagIntervalMs ?? 5_000);
    this.timer.unref();
  }

  async publishLag(): Promise<void> {
    const key = wrKeys(this.d.qid).writerLag;
    try {
      // `lagMs:publishedAtMs`: the controller ignores fields an instance stopped refreshing (store.maxWriterLagMs)
      const value = `${this.d.writer.lagMs()}:${Date.now()}`;
      await this.d.redis.multi().hset(key, this.d.instanceId, value).expire(key, WRITER_LAG_TTL_S).exec();
    } catch (err) {
      (this.d.log ?? consoleLog).warn('writer lag publish failed', { err });
    }
  }

  async onApplicationShutdown(): Promise<void> {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
    await this.d.writer.stop();
  }
}
