// The inventory invariants for the Node consumers (e2e/checkout-fixtures.ts, tools/loadtest/wr/analyze.mjs): read
// from backend/internal/inventory/invariants.sql, the one source the Go api embeds too (inventory.CheckInvariants).
// Each block is a line "-- name: <name>" then one SELECT (one text column: the offending row) ended by ";".
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

export const INVARIANTS_FILE = fileURLToPath(new URL('../../backend/internal/inventory/invariants.sql', import.meta.url));

/** [{ name, sql }] in file order (sql without the trailing ";"). */
export function parseInvariants(src) {
  const marks = [...src.matchAll(/^-- name: (.+)$/gm)];
  return marks.map((m, i) => {
    const start = m.index + m[0].length;
    const end = i + 1 < marks.length ? marks[i + 1].index : src.length;
    const body = src.slice(start, end);
    const semi = body.indexOf(';');
    if (semi < 0) throw new Error(`invariants.sql: block ${m[1]} has no ';'`);
    return { name: m[1].trim(), sql: body.slice(0, semi).trim() };
  });
}

export function loadInvariants() {
  return parseInvariants(readFileSync(INVARIANTS_FILE, 'utf8'));
}

/** One SQL statement returning "<name>: <row>" for every violation (empty = healthy). */
export function invariantsUnionSql(list = loadInvariants()) {
  return list.map(({ name, sql }) => `SELECT '${name.replace(/'/g, "''")}' || ': ' || v FROM (${sql}) AS t(v)`).join('\nUNION ALL\n');
}
