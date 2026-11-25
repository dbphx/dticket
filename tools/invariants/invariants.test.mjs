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
