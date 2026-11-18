// Buyer access tokens for the k6 scenarios: N calls to POST /dev/token (the Go api identity on :4020 with
// IDENTITY_DEV=1, or tools/mock-identity on :4010 for WR_API_IMPL=ts: set IDENTITY_URL), in parallel, each
// with a fresh uuidv7 customerId and phoneVerified=true. Writes tools/loadtest/wr/tokens.json (gitignored)
// as [{ "c": customerId, "t": accessToken }]; k6 loads it with SharedArray.
//
//   tsx tools/loadtest/wr/gen-tokens.ts [N=10000] [--concurrency=64] [--out=path]
//
// access tokens live 15 min, so run-scenario.sh regenerates the file before each run.
import { randomBytes } from 'node:crypto';
import { writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const args = process.argv.slice(2);
const opt = (name: string, def: string) => args.find((a) => a.startsWith(`--${name}=`))?.split('=')[1] ?? def;
const n = Number(args.find((a) => /^\d+$/.test(a)) ?? 10_000);
const concurrency = Number(opt('concurrency', '64'));
const out = opt('out', fileURLToPath(new URL('./tokens.json', import.meta.url)));
const identity = process.env.IDENTITY_URL ?? 'http://127.0.0.1:4020';

/** RFC 9562 uuidv7: 48-bit ms timestamp, version 7, variant 10, random rest. */
function uuidv7(): string {
  const b = randomBytes(16);
  const ts = BigInt(Date.now());
  for (let i = 0; i < 6; i++) b[i] = Number((ts >> BigInt(8 * (5 - i))) & 0xffn);
  b[6] = (b[6]! & 0x0f) | 0x70;
  b[8] = (b[8]! & 0x3f) | 0x80;
  const h = b.toString('hex');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

async function mint(customerId: string): Promise<string> {
  for (let attempt = 0; ; attempt++) {
    try {
      const r = await fetch(`${identity}/dev/token`, {
        method: 'POST', headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ customerId, phoneVerified: true }),
      });
      if (!r.ok) throw new Error(`/dev/token → ${r.status}`);
      return ((await r.json()) as { accessToken: string }).accessToken;
    } catch (e) {
      if (attempt >= 3) throw e;
      await new Promise((res) => setTimeout(res, 200 * (attempt + 1)));
    }
  }
}

const started = Date.now();
const tokens: { c: string; t: string }[] = new Array(n);
let next = 0;
await Promise.all(Array.from({ length: Math.min(concurrency, n) }, async () => {
  while (next < n) {
    const i = next++;
    const c = uuidv7();
    tokens[i] = { c, t: await mint(c) };
  }
}));
writeFileSync(out, JSON.stringify(tokens));
const ms = Date.now() - started;
console.log(`gen-tokens: ${n} tokens in ${ms} ms (${Math.round(n / (ms / 1000))}/s) → ${out}`);
