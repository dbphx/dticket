// pnpm dev:seed-seated: an ON_SALE event with a seat map ("Hoà nhạc Mùa Đông", Nhà hát Hoà Bình, 272 seats in
// 3 sections: VIP / Thường / Ban công), made through the backoffice API (:8081, mock staff auth X-Dev-Staff) the
// way staff do it: upload the venue's seat map (tools/dev/seatmaps/nha-hat-hoa-binh.json), create the event and
// a show, one SEATED ticket type per section, materialize the show's seats, assign each section, publish, open
// the sale. Idempotent: an event already on sale on this slug is left as it is; a run that stopped half-way
// (a draft on the slug) is picked up where it stopped. The venue comes from the dev seed
// (backend/migrations/seed/dev.sql); needs the stack running (`pnpm full:up` or `pnpm dev`).
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:seed-seated refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const ADMIN = process.env.ADMIN_URL ?? 'http://localhost:8081';
const EDGE = process.env.EDGE_URL ?? 'http://localhost:8080';
const STAFF = process.env.DEV_STAFF_ID ?? '00000000-0000-4000-8000-0000000000e2';
const VENUE = '01900000-0000-7000-8000-000000000003'; // dev seed "Nhà hát Hoà Bình"
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"
const COVER = '01900000-0000-7000-8000-000000000031'; // dev seed cover
const SLUG = 'hoa-nhac-mua-dong';
const DAY = 86_400_000;
const TYPES = [
  { code: 'VIP', name: 'Ghế VIP', price: 1_500_000, section: 'VIP' },
  { code: 'STD', name: 'Ghế thường', price: 800_000, section: 'STD' },
  { code: 'BC', name: 'Ghế ban công', price: 400_000, section: 'BC' },
];

async function admin<T = Record<string, unknown>>(method: string, path: string, body?: unknown, raw?: string): Promise<T> {
  const r = await fetch(`${ADMIN}${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF, ...(body !== undefined || raw ? { 'content-type': 'application/json' } : {}) },
    body: raw ?? (body === undefined ? undefined : JSON.stringify(body)),
  });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${path} → ${r.status} ${text}`);
  return (text ? JSON.parse(text) : {}) as T;
}

try {
  const existing = await fetch(`${EDGE}/v1/events/${SLUG}`);
  if (existing.ok) {
    console.log(`dev:seed-seated: ${EDGE}/events/${SLUG} already exists, left as it is`);
    process.exit(0);
  }
  interface AdminShow { id: string; ticketTypes: { id: string; code: string }[] }
  const found = (await admin<{ items: { id: string; slug: string; status: string }[] }>('GET', `/v1/admin/events?q=${SLUG}`))
    .items.find((e) => e.slug === SLUG);
  const map = readFileSync(fileURLToPath(new URL('./seatmaps/nha-hat-hoa-binh.json', import.meta.url)), 'utf8');
  await admin('PUT', `/v1/admin/venues/${VENUE}/seatmap`, undefined, map);

  const now = Date.now();
  const starts = new Date(now + 21 * DAY);
  starts.setUTCHours(13, 0, 0, 0); // 20:00 in Vietnam
  const ev = found ?? await admin<{ id: string }>('POST', '/v1/admin/events', {
    slug: SLUG, title: 'Hoà nhạc Mùa Đông', summary: 'Đêm hoà nhạc giao hưởng, chọn chỗ ngồi trên sơ đồ.',
    categoryId: CATEGORY, organizerName: 'Dticket Live', saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: COVER,
  });
  const shows = found ? (await admin<{ shows: AdminShow[] }>('GET', `/v1/admin/events/${ev.id}`)).shows : [];
  const show: AdminShow = shows[0] ?? { ticketTypes: [], ...await admin<{ id: string }>('POST', `/v1/admin/events/${ev.id}/shows`, {
    venueId: VENUE, startsAt: starts.toISOString(), endsAt: new Date(starts.getTime() + 2.5 * 3600_000).toISOString(),
  }) };
  const sale = { saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(starts.getTime() - 3600_000).toISOString() };
  await admin('POST', `/v1/admin/shows/${show.id}/seats/materialize`, {}); // idempotent
  for (const t of TYPES) {
    const tt = show.ticketTypes.find((x) => x.code === t.code) ?? await admin<{ id: string }>('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
      code: t.code, name: t.name, price: t.price, mode: 'SEATED', ...sale,
    });
    await admin('POST', `/v1/admin/shows/${show.id}/seats/assign`, { ticketTypeId: tt.id, sectionCodes: [t.section] });
  }
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  console.log(`dev:seed-seated: ${EDGE}/events/${SLUG} is on sale (event ${ev.id}, show ${show.id})`);
} catch (e) {
  console.error(`dev:seed-seated failed: ${(e as Error).message}`);
  process.exit(1);
}
