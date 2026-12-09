// pnpm dev:seed-seated: the two map demo events, ON_SALE, made through the backoffice API (:8081, mock staff auth
// X-Dev-Staff) the way staff do it: upload the venue's seat map, create the event and a show, make the show's seats
// / zones from the map, add the ticket types, publish, open the sale.
//   - "Hoà nhạc Mùa Đông" (hoa-nhac-mua-dong) at Nhà hát Hoà Bình: 272 seats in 3 sections, one SEATED ticket type
//     per section (tools/dev/seatmaps/nha-hat-hoa-binh.json): buyers pick seats.
//   - "Fan Meeting — chọn khu" (fan-meeting-zones) at Nhà hát Bến Thành: 12 zones, no seats, one GA ticket type
//     per zone (tools/dev/seatmaps/nha-hat-ben-thanh-zones.json): buyers pick an area, then a quantity.
// Idempotent: an event already on sale on its slug is left as it is; a run that stopped half-way (a draft on the
// slug) is picked up where it stopped. At the end it runs the demo seed (tools/dev/seed-demo.ts, also `pnpm
// dev:seed-demo`): their own covers and six GA events. The venues come from the dev seed (backend/migrations/seed/catalog.sql); needs
// the stack running (`pnpm full:up` or `pnpm dev`).
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { seedDemo } from './seed-demo.js';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:seed-seated refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const ADMIN = process.env.ADMIN_URL ?? 'http://localhost:8081';
const EDGE = process.env.EDGE_URL ?? 'http://localhost:8080';
const STAFF = process.env.DEV_STAFF_ID ?? '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"
const COVER = '01900000-0000-7000-8000-000000000031'; // dev seed cover
const DAY = 86_400_000;

interface TypeSpec { code: string; name: string; price: number; section?: string; zone?: string; capacity?: number }
interface DemoEvent { slug: string; title: string; summary: string; venue: string; map: string; inDays: number; types: TypeSpec[] }

const zone = (code: string, name: string, price: number, capacity: number): TypeSpec => ({ code, name, price, zone: code, capacity });

const EVENTS: DemoEvent[] = [
  {
    slug: 'hoa-nhac-mua-dong', title: 'Hoà nhạc Mùa Đông', summary: 'Đêm hoà nhạc giao hưởng, chọn chỗ ngồi trên sơ đồ.',
    venue: '01900000-0000-7000-8000-000000000003', map: 'nha-hat-hoa-binh.json', inDays: 21, // dev seed "Nhà hát Hoà Bình"
    types: [
      { code: 'VIP', name: 'Ghế VIP', price: 1_500_000, section: 'VIP' },
      { code: 'STD', name: 'Ghế thường', price: 800_000, section: 'STD' },
      { code: 'BC', name: 'Ghế ban công', price: 400_000, section: 'BC' },
    ],
  },
  {
    slug: 'fan-meeting-zones', title: 'Fan Meeting — chọn khu', summary: 'Buổi gặp gỡ người hâm mộ: chọn khu vực trên sơ đồ, không cần chọn ghế.',
    venue: '01900000-0000-7000-8000-000000000004', map: 'nha-hat-ben-thanh-zones.json', inDays: 7, // dev seed "Nhà hát Bến Thành"
    types: [
      ...[1, 2, 3, 4].map((n) => zone(`VIP${n}`, `VIP ${n}`, 6_000_000, 50)),
      ...[1, 2, 3, 4].map((n) => zone(`A${n}`, `Zone A${n}`, 3_700_000, 100)),
      ...[1, 2, 3, 4].map((n) => zone(`B${n}`, `Zone B${n}`, 2_300_000, 150)),
    ],
  },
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

interface AdminShow { id: string; ticketTypes: { id: string; code: string }[] }

async function seed(d: DemoEvent): Promise<void> {
  if ((await fetch(`${EDGE}/v1/events/${d.slug}`)).ok) {
    console.log(`dev:seed-seated: ${EDGE}/events/${d.slug} already exists, left as it is`);
    return;
  }
  const found = (await admin<{ items: { id: string; slug: string }[] }>('GET', `/v1/admin/events?q=${d.slug}`))
    .items.find((e) => e.slug === d.slug);
  const map = readFileSync(fileURLToPath(new URL(`./seatmaps/${d.map}`, import.meta.url)), 'utf8');
  await admin('PUT', `/v1/admin/venues/${d.venue}/seatmap`, undefined, map);

  const now = Date.now();
  const starts = new Date(now + d.inDays * DAY);
  starts.setUTCHours(13, 0, 0, 0); // 20:00 in Vietnam
  const ev = found ?? await admin<{ id: string }>('POST', '/v1/admin/events', {
    slug: d.slug, title: d.title, summary: d.summary, categoryId: CATEGORY, organizerName: 'DTicket Live',
    saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: COVER,
  });
  const shows = found ? (await admin<{ shows: AdminShow[] }>('GET', `/v1/admin/events/${ev.id}`)).shows : [];
  const show: AdminShow = shows[0] ?? { ticketTypes: [], ...await admin<{ id: string }>('POST', `/v1/admin/events/${ev.id}/shows`, {
    venueId: d.venue, startsAt: starts.toISOString(), endsAt: new Date(starts.getTime() + 2.5 * 3600_000).toISOString(),
  }) };
  const sale = { saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(starts.getTime() - 3600_000).toISOString() };
  await admin('POST', `/v1/admin/shows/${show.id}/seats/materialize`, {}); // idempotent: seats and zones from the map
  for (const t of d.types) {
    const have = show.ticketTypes.find((x) => x.code === t.code);
    if (t.zone) {
      if (!have) {
        await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
          code: t.code, name: t.name, price: t.price, capacity: t.capacity, zoneCode: t.zone, ...sale,
        });
      }
      continue;
    }
    const tt = have ?? await admin<{ id: string }>('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
      code: t.code, name: t.name, price: t.price, mode: 'SEATED', ...sale,
    });
    await admin('POST', `/v1/admin/shows/${show.id}/seats/assign`, { ticketTypeId: tt.id, sectionCodes: [t.section] });
  }
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  console.log(`dev:seed-seated: ${EDGE}/events/${d.slug} is on sale (event ${ev.id}, show ${show.id})`);
}

try {
  for (const d of EVENTS) await seed(d);
  await seedDemo(); // covers for these two events and the six GA demo events (tools/dev/seed-demo.ts)
} catch (e) {
  console.error(`dev:seed-seated failed: ${(e as Error).message}`);
  process.exit(1);
}
