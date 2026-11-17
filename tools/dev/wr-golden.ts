// Generates backend/internal/wr/core/testdata/golden.json from the TS wr-core implementation.
// Run: pnpm exec tsx tools/dev/wr-golden.ts > backend/internal/wr/core/testdata/golden.json
import { wrKeys } from '../../packages/wr-core/src/keys.js';
import { seededShuffle } from '../../packages/wr-core/src/shuffle.js';
import { computeStep, type StepInput } from '../../packages/wr-core/src/stepper.js';
import { signTicket, type TicketKeyring, type TicketPayload } from '../../packages/wr-core/src/ticket.js';
import { retryAfterMs } from '../../packages/wr-core/src/retry.js';

const k = wrKeys('main');
const keys: Record<string, string> = {};
for (const [name, v] of Object.entries(k)) if (typeof v === 'string') keys[name] = v;
const keyFns = {
  entry: k.entry('c1'), rvJti: k.rvJti('j1'), rvCid: k.rvCid('c1'), stats: k.stats(1763640000), rlJoin: k.rlJoin('c1'),
};

const seedHex = '00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff';
const items = Array.from({ length: 20 }, (_, i) => i);
const shuffle = { seedHex, items, out: seededShuffle(items, Buffer.from(seedHex, 'hex')) };

const base: StepInput = { rate: 70, brakeFactor: 1, redeemRatio: 0.5, backlog: 0, active: 0, maxActive: 21000, issued: 1e6, serving: 0 };
const stepInputs: StepInput[] = [
  base,
  { ...base, rate: 10, redeemRatio: 0.3 },
  { ...base, backlog: 701 },
  { ...base, issued: 100, serving: 90 },
  { ...base, rate: 33.3, brakeFactor: 0.7, redeemRatio: 0.65, backlog: 100, active: 5000 },
];
const step = stepInputs.map((input) => ({ input, out: computeStep(input) }));

const keyHex = '0f'.repeat(32);
const ring: TicketKeyring = { activeKid: 'k1', keys: { k1: Buffer.from(keyHex, 'hex') }, compromised: new Set() };
const payload: TicketPayload = { v: 1, kid: 'k1', qid: 'main', ep: 7, cid: 'c1', seq: 10, iat: 1763640000 };
const payloadNull: TicketPayload = { ...payload, seq: null };
const ticket = {
  kid: 'k1', keyHex, payload, token: signTicket(payload, ring),
  payloadNullSeq: payloadNull, tokenNullSeq: signTicket(payloadNull, ring),
};

const rnd = [0, 0.25, 0.5, 1];
const retry = [[0, 100], [1_000_000, 10], [3, 0], [2000, 1000], [1234, 77]].flatMap(([b, r]) =>
  rnd.map((x) => ({ backlog: b, effRate: r, rand: x, out: retryAfterMs(b!, r!, () => x) })));

process.stdout.write(JSON.stringify({ keys, keyFns, shuffle, step, ticket, retry }, null, 2) + '\n');
