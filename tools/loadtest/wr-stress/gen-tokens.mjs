// N buyer access tokens from POST /dev/token (identity through the compose :4020 facade) → tokens.json
// [{c, t}]. Like tools/loadtest/wr/gen-tokens.ts, but a failed mint retries with a FRESH customer id: /dev/token
// derives an 8-digit synthetic phone from the id (identity dev.go DevPhone), so a big batch hits
// customer_phone_key collisions (500) and a retry with the same id fails forever.
//
//   node gen-tokens.mjs N [--concurrency=128] [--out=tokens.json] [--newAccounts]   (--newAccounts: account_created_at = now)
//   node gen-tokens.mjs --refresh=tokens.json [--out=…]   fresh tokens (15 min) for the SAME customers (re-run before
//                                                          a later phase: opening / redeem of the pre-queue joiners)
import { randomBytes } from 'node:crypto';
import { readFileSync, writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const args = process.argv.slice(2);
const opt = (name, def) => args.find((a) => a.startsWith(`--${name}=`))?.split('=')[1] ?? def;
const refresh = opt('refresh', '') ? JSON.parse(readFileSync(opt('refresh', ''), 'utf8')).map((x) => x.c) : null;
const n = refresh ? refresh.length : Number(args.find((a) => /^\d+$/.test(a)) ?? 1000);
const concurrency = Number(opt('concurrency', '128'));
const out = opt('out', fileURLToPath(new URL('./tokens.json', import.meta.url)));
const identity = process.env.IDENTITY_URL ?? 'http://127.0.0.1:4020';
const newAccounts = args.includes('--newAccounts');

function uuidv7() {
  const b = randomBytes(16);
  const ts = BigInt(Date.now());
  for (let i = 0; i < 6; i++) b[i] = Number((ts >> BigInt(8 * (5 - i))) & 0xffn);
  b[6] = (b[6] & 0x0f) | 0x70;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = b.toString('hex');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

let retries = 0;
async function mint(fixed) {
  for (let attempt = 0; ; attempt++) {
    const customerId = fixed ?? uuidv7();
    try {
      const body = { customerId, phoneVerified: true };
      if (newAccounts) body.accountCreatedAt = Date.now() / 1000;
      const r = await fetch(`${identity}/dev/token`, {
        method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body),
      });
      if (!r.ok) throw new Error(`/dev/token → ${r.status}`);
      return { c: customerId, t: (await r.json()).accessToken };
    } catch (e) {
      retries++;
      if (attempt >= 8) throw e;
      await new Promise((res) => setTimeout(res, 100 * (attempt + 1)));
    }
  }
}

const started = Date.now();
const tokens = new Array(n);
let next = 0;
await Promise.all(Array.from({ length: Math.min(concurrency, n) }, async () => {
  while (next < n) {
    const i = next++;
    tokens[i] = await mint(refresh ? refresh[i] : undefined);
  }
}));
writeFileSync(out, JSON.stringify(tokens));
const ms = Date.now() - started;
console.log(`gen-tokens: ${n} tokens in ${ms} ms (${Math.round(n / (ms / 1000))}/s, ${retries} retries) → ${out}`);
