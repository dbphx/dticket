import { Redis, type RedisOptions } from 'ioredis';

/** One ioredis connection to redis-core. Callers own its lifecycle (`quit()` on shutdown). */
export function createRedis(url: string, opts: RedisOptions = {}): Redis {
  return new Redis(url, { maxRetriesPerRequest: 2, enableReadyCheck: true, ...opts });
}
