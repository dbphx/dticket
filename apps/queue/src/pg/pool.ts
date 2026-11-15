import pg from 'pg';

/** node-postgres returns int8 as a string; the repo converts explicitly with Number(), so no global parser is installed. */
export function createPool(connectionString: string, max = 10): pg.Pool {
  return new pg.Pool({ connectionString, max });
}

export type { Pool } from 'pg';
