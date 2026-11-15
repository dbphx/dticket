import pg from 'pg';

export interface PoolOpts {
  max?: number;
  connectionTimeoutMillis?: number;
  /** Called on idle-client errors (PG restart/failover). Defaults to console.error. Always attached so pg's 'error' event never crashes the process. */
  onError?: (e: Error) => void;
}

/** node-postgres returns int8 as a string; the repo converts explicitly with Number(), so no global parser is installed. */
export function createPool(connectionString: string, opts: PoolOpts = {}): pg.Pool {
  const pool = new pg.Pool({
    connectionString,
    max: opts.max ?? 10,
    connectionTimeoutMillis: opts.connectionTimeoutMillis,
  });
  const onError = opts.onError ?? ((e: Error) => console.error('[pg pool] idle client error', e));
  pool.on('error', onError);
  return pool;
}

export type { Pool } from 'pg';
