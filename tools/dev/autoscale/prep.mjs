// dev:autoscale step 1: one fresh ON_SALE event for this run (own show, GA capacity below the number of buyers) and a
// waiting-room session driven to ACTIVE, both through the dev-hpa backoffice (:18081, X-Dev-Staff). Prints one JSON line.
// Refuses when a live session of the main queue already exists (it would be the user's); `AUTOSCALE_END_LIVE_SESSIONS=1` ends it.
//   usage: node prep.mjs end <sessionId>   ends the run's session
import { randomUUID } from 'node:crypto';

const ADMIN = process.env.DEV_HPA_ADMIN ?? 'http://localhost:18081';
const STAFF = '00000000-0000-4000-8000-00000000b001';
const CATEGORY = '01900000-0000-7000-8000-000000000001';
const VENUE = '01900000-0000-7000-8000-000000000002'; // dev seed, GA only
const COVER = '01900000-0000-7000-8000-000000000031';
const CAPACITY = Number(process.env.CAPACITY ?? 12000);
const BUCKETS = Number(process.env.BUCKETS ?? 8);
const RATE = Number(process.env.WR_RATE ?? 300);
const HOLD_RATE = Number(process.env.WR_HOLD_RATE ?? 400);
const DAY = 86_400_000;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function admin(method, path, body) {
  const r = await fetch(`${ADMIN}${path}`, {
    method, headers: { 'x-dev-staff': STAFF, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(30_000),
  });
  const text = await r.text();
  if (r.status >= 300) throw new Error(`${method} ${path} -> ${r.status} ${text}`);
  return text ? JSON.parse(text) : {};
}
const SESS = '/admin/v1/waiting-room/sessions';

async function waitState(sid, state) {
  for (let i = 0; i < 300; i++) {
    const l = await admin('GET', `${SESS}/${sid}/live`);
    if (l.live && l.state === state) return;
    await sleep(200);
  }
  throw new Error(`session ${sid} never reached ${state}`);
}

if (process.argv[2] === 'end') {
  await admin('POST', `${SESS}/${process.argv[3]}/actions/end`, { force: true, reason: 'dev:autoscale teardown' });
  console.log(`ended ${process.argv[3]}`);
  process.exit(0);
}

// the run uses the site-wide queue (main); sessions of other queues (a per-event gate) are not in its way and stay
const MAIN_QUEUE = '01900000-0000-7000-8000-000000000011';
const live = ((await admin('GET', SESS)).sessions ?? []).filter((s) => s.state !== 'ENDED' && s.queueId === MAIN_QUEUE);
if (live.length && process.env.AUTOSCALE_END_LIVE_SESSIONS !== '1') {
  console.error(`dev:autoscale: waiting-room session(s) already live: ${live.map((s) => `${s.id} ${s.state}`).join(', ')}. Set AUTOSCALE_END_LIVE_SESSIONS=1 to end them.`);
  process.exit(2);
}
for (const s of live) await admin('POST', `${SESS}/${s.id}/actions/end`, { force: true, reason: 'dev:autoscale setup' });

const now = Date.now();
const iso = (ms) => new Date(now + ms).toISOString();
const slug = `autoscale-${now.toString(36)}`;
const ev = await admin('POST', '/v1/admin/events', { slug, title: `dev:autoscale ${slug}`, summary: 'dev:autoscale', categoryId: CATEGORY, organizerName: 'dticket dev-hpa', saleOpensAt: iso(-60_000), coverMediaId: COVER });
const show = await admin('POST', `/v1/admin/events/${ev.id}/shows`, { venueId: VENUE, startsAt: iso(7 * DAY), endsAt: iso(7 * DAY + 3 * 3600_000) });
const tt = await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, { code: 'GA', name: 'Vé thường', price: 100000, capacity: CAPACITY, saleStartsAt: iso(-60_000), saleEndsAt: iso(6 * DAY) });
if (BUCKETS > 1) await admin('PATCH', `/v1/admin/ticket-types/${tt.id}`, { inventoryBuckets: BUCKETS });
await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});

const s = await admin('POST', SESS, { prequeueAt: iso(30 * 60_000), opensAt: iso(60 * 60_000), rate: RATE, holdRate: HOLD_RATE });
await admin('POST', `${SESS}/${s.id}/actions/open-prequeue`, {});
await waitState(s.id, 'PREQUEUE');
await admin('POST', `${SESS}/${s.id}/actions/open`, {});
await waitState(s.id, 'ACTIVE');
console.log(JSON.stringify({ slug, eventId: ev.id, showId: show.id, ttId: tt.id, capacity: CAPACITY, sessionId: s.id, runId: randomUUID() }));
