// wr-stress setup against the running compose stack (`pnpm full:up`): one fresh `[TEST-WR]` event (own show, one
// GA type) and a waiting-room session of that event's own queue (qid = eventId), so the shared `main` queue and the
// user's sessions are never touched. Every event made here is titled `[TEST-WR] …` (a later cleanup finds them by it).
//
//   node prep.mjs create [--capacity=N] [--maxActive=N] [--rate=N] [--holdRate=N] [--holdBudget=N]
//                        [--admissionTtlS=N] [--redeemWindowS=N] [--turnstileMode=managed|strict] [--state=PREQUEUE|ACTIVE]
//        → one JSON line {eventId, slug, showId, ttId, sessionId, qid, epoch}
//   node prep.mjs open <sessionId>      PREQUEUE → OPENING → ACTIVE (waits for ACTIVE)
//   node prep.mjs end <sessionId>       force-ends the session
//   node prep.mjs live <sessionId>      prints GET …/live
//
// Env: ADMIN (backoffice listener, default http://127.0.0.1:8081), QUEUE (queue-http admin, default http://127.0.0.1:3000)
const ADMIN = process.env.ADMIN ?? 'http://127.0.0.1:8081';
const QUEUE = process.env.QUEUE ?? 'http://127.0.0.1:3000';
const STAFF = '00000000-0000-4000-8000-00000000b001';
const CATEGORY = '01900000-0000-7000-8000-000000000001';
const VENUE = '01900000-0000-7000-8000-000000000002'; // dev seed, GA only
const COVER = '01900000-0000-7000-8000-000000000031';
const DAY = 86_400_000;
const SESS = '/admin/v1/waiting-room/sessions';
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const args = process.argv.slice(2);
const opt = (name, def) => {
  const a = args.find((x) => x.startsWith(`--${name}=`));
  return a ? a.slice(name.length + 3) : def;
};

async function call(base, method, path, body) {
  const r = await fetch(`${base}${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30_000),
  });
  const text = await r.text();
  if (r.status >= 300) throw new Error(`${method} ${path} -> ${r.status} ${text}`);
  return text ? JSON.parse(text) : {};
}
const admin = (m, p, b) => call(ADMIN, m, p, b);
const queue = (m, p, b) => call(QUEUE, m, p, b);

async function waitState(sid, state, timeoutMs = 60_000) {
  const until = Date.now() + timeoutMs;
  let last;
  while (Date.now() < until) {
    last = await queue('GET', `${SESS}/${sid}/live`);
    if (last.live && last.state === state) return last;
    await sleep(200);
  }
  throw new Error(`session ${sid} not ${state} (last ${JSON.stringify(last && { live: last.live, state: last.state })})`);
}

const cmd = args[0];
if (cmd === 'open') {
  const t0 = Date.now();
  await queue('POST', `${SESS}/${args[1]}/actions/open`, {});
  await waitState(args[1], 'ACTIVE', 180_000);
  console.log(JSON.stringify({ opened: args[1], ms: Date.now() - t0 }));
} else if (cmd === 'end') {
  await queue('POST', `${SESS}/${args[1]}/actions/end`, { force: true, reason: 'wr-stress teardown' });
  console.log(JSON.stringify({ ended: args[1] }));
} else if (cmd === 'live') {
  console.log(JSON.stringify(await queue('GET', `${SESS}/${args[1]}/live`)));
} else if (cmd === 'create') {
  const now = Date.now();
  const iso = (ms) => new Date(now + ms).toISOString();
  const slug = `test-wr-${now.toString(36)}`;
  const ev = await admin('POST', '/v1/admin/events', {
    slug, title: `[TEST-WR] ${slug}`, summary: '[TEST-WR] waiting-room stress test data (safe to delete)',
    categoryId: CATEGORY, organizerName: 'dticket wr-stress', saleOpensAt: iso(-60_000), coverMediaId: COVER,
  });
  const show = await admin('POST', `/v1/admin/events/${ev.id}/shows`, { venueId: VENUE, startsAt: iso(7 * DAY), endsAt: iso(7 * DAY + 3 * 3600_000) });
  const tt = await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
    code: 'GA', name: 'Vé thường', price: 100000, capacity: Number(opt('capacity', 5000)), saleStartsAt: iso(-60_000), saleEndsAt: iso(6 * DAY),
  });
  const buckets = Number(opt('buckets', 8));
  if (buckets > 1) await admin('PATCH', `/v1/admin/ticket-types/${tt.id}`, { inventoryBuckets: buckets });
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  const params = { eventId: ev.id, prequeueAt: iso(30 * 60_000), opensAt: iso(60 * 60_000) };
  for (const k of ['maxActive', 'rate', 'holdRate', 'holdBudget', 'admissionTtlS', 'redeemWindowS', 'burst']) {
    if (opt(k) !== undefined) params[k] = Number(opt(k));
  }
  if (opt('turnstileMode')) params.turnstileMode = opt('turnstileMode');
  // the waiting room learns the event from catalog's Kafka snapshot: retry while it answers EVENT_STATE_PENDING
  let s;
  for (let i = 0; ; i++) {
    try {
      s = await queue('POST', SESS, params);
      break;
    } catch (e) {
      if (i > 60 || !/EVENT_STATE_PENDING|503/.test(String(e))) throw e;
      await sleep(500);
    }
  }
  await queue('POST', `${SESS}/${s.id}/actions/open-prequeue`, {});
  await waitState(s.id, 'PREQUEUE');
  if (opt('state', 'PREQUEUE') === 'ACTIVE') {
    await queue('POST', `${SESS}/${s.id}/actions/open`, {});
    await waitState(s.id, 'ACTIVE');
  }
  console.log(JSON.stringify({ eventId: ev.id, slug, showId: show.id, ttId: tt.id, sessionId: s.id, qid: ev.id, epoch: s.epoch, params }));
} else {
  console.error('usage: node prep.mjs create|open|end|live …');
  process.exit(2);
}
