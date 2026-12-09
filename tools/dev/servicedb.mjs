// One database per service (GO-API-147, spec docs/superpowers/specs/2026-12-09-db-per-service-design.md §1): where
// the dev tools find each service's database. A query reaches one database; data of two services is read with two
// queries and joined in JavaScript.
//   ownerClient(pg, db)   a node-postgres Client on <DB>_OWNER_DATABASE_URL (default: .env.example's host-run URL on
//                         the compose instance's published port), search_path = that schema
//   dockerPsql(db, sql)   psql -X -A -t through `docker exec <project>-<instance>-1` (COMPOSE_PROJECT, default
//                         dticket-full), owner role, search_path = that schema; returns the output lines
import { execFileSync } from 'node:child_process';

export const SERVICE_DBS = ['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'];

/** The compose Postgres instance that holds each database (spec §1: A commerce · B waitingroom+catalog · C the rest). */
export const PG_INSTANCE = {
  commerce: 'pg-commerce', catalog: 'pg-wrcat', waitingroom: 'pg-wrcat', identity: 'pg-core', ticketing: 'pg-core', notification: 'pg-core',
};

/** The instances' published host ports in docker-compose.yml (127.0.0.1). */
export const PG_HOST_PORT = { 'pg-commerce': 5441, 'pg-wrcat': 5442, 'pg-core': 5443 };

function check(db) {
  if (!SERVICE_DBS.includes(db)) throw new Error(`unknown service database ${JSON.stringify(db)} (one of ${SERVICE_DBS.join(', ')})`);
}

/** <DB>_OWNER_DATABASE_URL, else the dev default of .env.example. */
export function ownerUrl(db, env = process.env) {
  check(db);
  return env[`${db.toUpperCase()}_OWNER_DATABASE_URL`] || `postgres://dticket:dticket@localhost:${PG_HOST_PORT[PG_INSTANCE[db]]}/${db}`;
}

/** A node-postgres Client (not connected) on one service's database, its schema first in search_path. */
export function ownerClient(pg, db, env = process.env) {
  return new pg.Client({ connectionString: ownerUrl(db, env), options: `-c search_path=${db}` });
}

/** `docker exec … psql` argument list on one service's database (owner role dticket, search_path = its schema). */
export function dockerPsqlArgs(db, { project = process.env.COMPOSE_PROJECT || 'dticket-full', separator = ' ' } = {}) {
  check(db);
  return ['exec', '-i', '-e', `PGOPTIONS=-c search_path=${db}`, `${project}-${PG_INSTANCE[db]}-1`,
    'psql', '-U', 'dticket', '-d', db, '-X', '-A', '-t', '-F', separator, '-v', 'ON_ERROR_STOP=1'];
}

/** Runs one SQL text (stdin: no argument-length limit) on one service's database; the non-empty output lines. */
export function dockerPsql(db, sql, opts = {}) {
  return execFileSync('docker', dockerPsqlArgs(db, opts), { input: sql, maxBuffer: 256 << 20 }).toString()
    .split('\n').filter((l) => l.length > 0);
}

/** A SQL literal list ('a','b') of uuids / plain ids; `null` (matches nothing) when empty. */
export function sqlList(ids) {
  for (const id of ids) if (!/^[0-9A-Za-z_-]+$/.test(String(id))) throw new Error(`sqlList: not a plain id: ${id}`);
  return ids.length ? ids.map((id) => `'${id}'`).join(',') : 'NULL';
}
