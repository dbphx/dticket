import { PostgreSqlContainer } from '@testcontainers/postgresql';

export interface TestService {
  url: string;
  stop(): Promise<void>;
}

export async function startPg(): Promise<TestService> {
  const container = await new PostgreSqlContainer('postgres:16-alpine').start();
  return {
    url: container.getConnectionUri(),
    stop: async () => {
      await container.stop();
    },
  };
}
