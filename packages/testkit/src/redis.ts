import { RedisContainer } from '@testcontainers/redis';
import type { TestService } from './pg.js';

export async function startRedis(): Promise<TestService> {
  const container = await new RedisContainer('redis:7-alpine')
    .withCommand(['redis-server', '--maxmemory-policy', 'noeviction'])
    .start();
  return {
    url: container.getConnectionUrl(),
    stop: async () => {
      await container.stop();
    },
  };
}
