// node --test tools/invariants: the shared invariants file has the ten checks, and every consumer runs it
// (no private copy of the SQL left).
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { invariantsUnionSql, loadInvariants } from './invariants.mjs';

const ROOT = fileURLToPath(new URL('../../', import.meta.url));
const WANT = [
  'I1 GA oversold', 'I1 bucket oversold', 'I1 buckets ≠ ticket_type', 'I2 held_count ≠ ACTIVE holds',
  'I2 bucket held_count ≠ ACTIVE holds', 'I2 hold line on a missing bucket', 'I3 sold_count ≠ paid order items',
  'I4 held seat without ACTIVE hold', 'I4 SEATED line ≠ held seats', 'I6 quota ≠ ACTIVE holds',
];

test('invariants.sql has the ten checks, each one SELECT', () => {
  const list = loadInvariants();
  assert.deepEqual(list.map((x) => x.name), WANT);
  for (const x of list) assert.match(x.sql, /^SELECT /, x.name);
  const union = invariantsUnionSql(list);
  for (const n of WANT) assert.ok(union.includes(`'${n}'`), n);
});

for (const [consumer, file] of [['e2e', 'e2e/checkout-fixtures.ts'], ['k6 analyzer', 'tools/loadtest/wr/analyze.mjs']]) {
  test(`${consumer} runs the shared file, no copy of its SQL`, () => {
    const src = readFileSync(ROOT + file, 'utf8');
    assert.match(src, /invariants\/invariants\.mjs/);
    assert.match(src, /invariantsUnionSql|loadInvariants/);
    for (const frag of ['held_count + sold_count > capacity', 'FROM customer_show_quota', 'hold line on a missing bucket']) {
      assert.ok(!src.includes(frag), `${file} still carries "${frag}"`);
    }
  });
}

test('Go embeds the same file', () => {
  const go = readFileSync(ROOT + 'backend/internal/inventory/invariants.go', 'utf8');
  assert.match(go, /\/\/go:embed invariants\.sql/);
});

// Every service schema has its own outbox, inbox, job, periodic_lease and audit_log (migration 00018 and the
// per-schema inits), and the dticket role's search_path moves each schema in front of public as its tables
// move: an unqualified one of those names would then read another schema's table. The invariants (run by e2e
// psql and the k6 analyzer as dticket) and the e2e / tools SQL must name them schema-qualified.
const REPEATED = /\b(?:FROM|INTO|UPDATE|JOIN|TABLE)\s+(outbox|inbox|job|periodic_lease|audit_log)\b(?!\.)/gi;

test('invariants name no table that repeats across schemas unqualified', () => {
  for (const { name, sql } of loadInvariants()) {
    assert.deepEqual([...sql.matchAll(REPEATED)].map((m) => m[0]), [], name);
  }
});

// ticket_type repeats too since plan services-split Task 12 (catalog's definition, commerce's inventory row): the
// invariants (commerce's checks) name it commerce.ticket_type since Task 14 (they no longer rely on commerce
// coming before catalog in the dticket role's search_path; in Go they run on commerce's pool, whose own table it
// is), and so do the e2e / tools SQL.
const TICKET_TYPE = /\b(?:FROM|INTO|UPDATE|JOIN|TABLE)\s+(ticket_type|catalog_ticket_type_def)\b(?!\.)/gi;

test('invariants name ticket_type schema-qualified', () => {
  for (const { name, sql } of loadInvariants()) {
    assert.deepEqual([...sql.matchAll(TICKET_TYPE)].map((m) => m[0]), [], name);
  }
});

test('e2e and tools SQL qualify the tables that repeat across schemas', () => {
  const files = ['e2e/chaos/ch16-18.spec.ts', 'e2e/chaos/chaos.spec.ts', 'e2e/security/security.spec.ts', 'e2e/security/sec.ts',
    'e2e/checkout-fixtures.ts', 'e2e/chaos/harness.ts', 'tools/dev/order-paid.ts', 'tools/loadtest/wr/analyze.mjs'];
  for (const f of files) {
    const src = readFileSync(ROOT + f, 'utf8');
    const hits = [...src.matchAll(REPEATED), ...src.matchAll(TICKET_TYPE)].map((m) => m[0]);
    assert.deepEqual(hits, [], f);
  }
});
