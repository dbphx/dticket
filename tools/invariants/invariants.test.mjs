// node --test tools/invariants: the shared invariants file has the ten checks, and every consumer runs it
// (no private copy of the SQL left).
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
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

// ---------------------------------------------------------------- one database per query (GO-API-147)
// Every service owns its own database (spec 2026-12-09-db-per-service §1): one SQL statement reaches one database,
// so no SQL string in e2e / tools names two service schemas, and an e2e psql() / sqlValue() whose SQL qualifies a
// schema other than commerce (the default database) names that database as its second argument. e2e SQL names its
// tables schema-qualified, so the database a statement needs can be read off its text.
const SERVICE_SCHEMAS = ['identity', 'catalog', 'commerce', 'waitingroom', 'ticketing', 'notification'];
const SCHEMA_REF = new RegExp(`(?<![\\w.])(${SERVICE_SCHEMAS.join('|')})\\.[a-z_]`, 'g');
const SQLISH = /\b(SELECT|INSERT\s+INTO|UPDATE|DELETE\s+FROM)\b[\s\S]*\b(FROM|INTO|SET|WHERE)\b|\bSELECT\b\s+\S/i;
const schemasOf = (sql) => [...new Set([...sql.matchAll(SCHEMA_REF)].map((m) => m[1]))].sort();

/**
 * The string literals of a JS / TS source: { text, start, end } ('…', "…", `…` with its ${…} text kept), comments
 * and regular expression literals skipped.
 */
export function stringLiterals(src) {
  const out = [];
  let i = 0;
  let prev = ''; // last significant character, for the regex-or-division call
  const regexAllowed = () => prev === '' || '(,=:[!&|?{};+-*%<>~^'.includes(prev);
  const skipTemplate = (from) => { // from = index after the opening backtick; returns the index after the closing one
    let j = from;
    while (j < src.length) {
      const c = src[j];
      if (c === '\\') { j += 2; continue; }
      if (c === '`') return j + 1;
      if (c === '$' && src[j + 1] === '{') { j = skipCode(j + 2, '}'); continue; }
      j++;
    }
    return j;
  };
  const skipQuoted = (from, q) => {
    let j = from;
    while (j < src.length && src[j] !== q) j += src[j] === '\\' ? 2 : 1;
    return j + 1;
  };
  function skipCode(from, close) { // nested code inside ${…}: returns the index after its closing brace
    let j = from;
    let depth = 0;
    while (j < src.length) {
      const c = src[j];
      if (c === '`') { j = skipTemplate(j + 1); continue; }
      if (c === '\'' || c === '"') { j = skipQuoted(j + 1, c); continue; }
      if (c === '{') depth++;
      if (c === '}') { if (depth === 0 && close === '}') return j + 1; depth--; }
      j++;
    }
    return j;
  }
  while (i < src.length) {
    const c = src[i];
    if (c === '/' && src[i + 1] === '/') { i = src.indexOf('\n', i); if (i < 0) break; continue; }
    if (c === '/' && src[i + 1] === '*') { i = src.indexOf('*/', i + 2) + 2; if (i < 2) break; continue; }
    if (c === '/' && regexAllowed()) {
      let j = i + 1;
      let cls = false;
      while (j < src.length && src[j] !== '\n') {
        if (src[j] === '\\') { j += 2; continue; }
        if (src[j] === '[') cls = true; else if (src[j] === ']') cls = false; else if (src[j] === '/' && !cls) break;
        j++;
      }
      i = j + 1; prev = ')';
      continue;
    }
    if (c === '\'' || c === '"' || c === '`') {
      const end = c === '`' ? skipTemplate(i + 1) : skipQuoted(i + 1, c);
      out.push({ text: src.slice(i + 1, end - 1), start: i, end });
      i = end; prev = ')';
      continue;
    }
    if (!/\s/.test(c)) prev = /[\w$)\]]/.test(c) ? ')' : c;
    i++;
  }
  return out;
}

/** The calls `name(` of a source: { args: [{ raw, literal }], line } (top-level arguments, literal = text or null). */
export function callsOf(src, names) {
  const lits = stringLiterals(src);
  const inLiteral = (k) => lits.some((l) => k > l.start && k < l.end);
  const litAt = new Map(lits.map((l) => [l.start, l]));
  const calls = [];
  for (const m of src.matchAll(new RegExp(`(?<![\\w.$])(${names.join('|')})\\(`, 'g'))) {
    if (inLiteral(m.index) || /function\s+$/.test(src.slice(Math.max(0, m.index - 12), m.index))) continue;
    const args = [];
    let k = m.index + m[0].length;
    let depth = 0;
    let from = k;
    for (; k < src.length; k++) {
      const l = litAt.get(k);
      if (l) { k = l.end - 1; continue; }
      const c = src[k];
      if ('([{'.includes(c)) depth++;
      else if (')]}'.includes(c)) { if (depth === 0) break; depth--; } else if (c === ',' && depth === 0) { args.push(src.slice(from, k)); from = k + 1; }
    }
    args.push(src.slice(from, k));
    const parsed = args.map((raw) => raw.trim()).filter((raw, n) => raw !== '' || n === 0).map((raw) => {
      const l = /^[`'"]/.test(raw) ? stringLiterals(raw) : [];
      return { raw, literal: l.length === 1 && l[0].start === 0 && l[0].end === raw.length ? l[0].text : null };
    });
    if (/^\s*\w+\s*:/.test(args[0] ?? '')) continue; // a declaration `psql(sql: string, …)`
    calls.push({ name: m[1], args: parsed, line: src.slice(0, m.index).split('\n').length });
  }
  return calls;
}

const tracked = () => execFileSync('git', ['ls-files', 'e2e', 'apps/*/e2e/*', 'tools'], { cwd: ROOT, encoding: 'utf8' })
  .split('\n').filter((f) => /\.(ts|mts|mjs|js|sh)$/.test(f) && !/(^|\/)(results|node_modules)\//.test(f) && f !== 'tools/invariants/invariants.test.mjs');

test('the literal scanner: quotes, templates with nested templates, comments and regex literals', () => {
  const src = "const a = /'/g; // it's\nconst b = `x ${c.map((d) => `'${d}'`).join(',')} y`; /* \" */ const e = 'f\\'g';";
  assert.deepEqual(stringLiterals(src).map((l) => l.text), ["x ${c.map((d) => `'${d}'`).join(',')} y", "f\\'g"]);
  const calls = callsOf("await psql(`SELECT 1 FROM catalog.event WHERE a = '${x(1, 2)}'`, 'catalog'); sqlValue(q); function psql(sql: string) {}", ['psql', 'sqlValue']);
  assert.deepEqual(calls.map((c) => [c.name, c.args.map((a) => a.literal ?? a.raw)]),
    [['psql', ["SELECT 1 FROM catalog.event WHERE a = '${x(1, 2)}'", "catalog"]], ['sqlValue', ['q']]]);
});

test('no SQL string in e2e or tools names two service schemas', () => {
  const bad = [];
  for (const f of tracked()) {
    const src = readFileSync(ROOT + f, 'utf8');
    const units = f.endsWith('.sh') ? src.split('\n').map((text) => ({ text })) : stringLiterals(src);
    for (const { text } of units) {
      const s = schemasOf(text);
      if (s.length > 1 && SQLISH.test(text)) bad.push(`${f}: ${s.join(' + ')}: ${text.replace(/\s+/g, ' ').slice(0, 140)}`);
    }
  }
  assert.deepEqual(bad, []);
});

test('every e2e psql() / sqlValue() names the database its SQL needs, and qualifies its tables', () => {
  const bad = [];
  const UNQUALIFIED = /\b(?:FROM|JOIN|INTO|UPDATE)\s+(?!\(|LATERAL\b|ONLY\b)([a-z_][a-z0-9_]*)\b(?![.(])/gi;
  for (const f of tracked().filter((x) => /^(e2e|apps\/[^/]+\/e2e)\//.test(x) && !x.endsWith('.sh'))) {
    const src = readFileSync(ROOT + f, 'utf8');
    for (const c of callsOf(src, ['psql', 'sqlValue'])) {
      const sql = c.args[0]?.literal;
      if (sql == null) continue; // a variable or a builder (invariantsUnionSql: commerce)
      const where = `${f}:${c.line} ${c.name}`;
      const s = schemasOf(sql);
      const db = c.args[1] ? (c.args[1].literal ?? `<${c.args[1].raw}>`) : 'commerce';
      if (s.length > 1) bad.push(`${where}: one statement on ${s.join(' + ')}`);
      else if (s.length === 1 && s[0] !== db) bad.push(`${where}: SQL on ${s[0]}, database ${db}`);
      const ctes = new Set([...sql.matchAll(/\b(\w+)\s+AS\s*\(/gi)].map((m) => m[1].toLowerCase()));
      for (const m of sql.matchAll(UNQUALIFIED)) {
        if (!ctes.has(m[1].toLowerCase()) && !/^(now|unnest|generate_series)$/i.test(m[1])) bad.push(`${where}: unqualified table ${m[1]}`);
      }
    }
  }
  assert.deepEqual(bad, []);
});
