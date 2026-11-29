// pnpm dev:seed-demo: makes the dev site look like a real ticket site, through the backoffice API (:8081, mock staff
// auth X-Dev-Staff) the way staff do it. `pnpm dev:seed-seated` runs it at the end, so one command is enough.
//   - the two map events from dev:seed-seated get their own cover (hoa-nhac-mua-dong: orchestra, fan-meeting-zones:
//     fan event) instead of the dev seed placeholder;
//   - six GA events (no seat map, GA ticket types with a capacity) with Vietnamese titles, summaries and
//     descriptions. Names, artists and line-ups are fictional.
// A cover is uploaded like the admin UI does it (apps/admin/src/media.ts): presign, PUT to the returned URL, complete,
// poll the media until READY, then coverMediaId on the event. The photos are in tools/dev/covers (CREDITS.md).
// Idempotent: an event already on sale on its slug keeps its data and only gets its cover while it still has the dev
// seed cover (or none); a run that stopped half-way (a draft on the slug) is picked up where it stopped. Needs the
// stack running (`pnpm full:up` or `pnpm dev`) and, for the two map events, `pnpm dev:seed-seated` (which calls this).
import { readFileSync } from 'node:fs';
import { fileURLToPath, pathToFileURL } from 'node:url';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:seed-demo refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const ADMIN = process.env.ADMIN_URL ?? 'http://localhost:8081';
const EDGE = process.env.EDGE_URL ?? 'http://localhost:8080';
const STAFF = process.env.DEV_STAFF_ID ?? '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc" (the only category the dev seed has)
const DEV_COVERS = new Set([
  '01900000-0000-7000-8000-000000000031', '01900000-0000-7000-8000-000000000032', '01900000-0000-7000-8000-000000000033',
]); // dev seed placeholder covers
const PHU_THO = '01900000-0000-7000-8000-000000000002'; // Nhà thi đấu Phú Thọ
const HOA_BINH = '01900000-0000-7000-8000-000000000003'; // Nhà hát Hoà Bình
const BEN_THANH = '01900000-0000-7000-8000-000000000004'; // Nhà hát Bến Thành
const DAY = 86_400_000;
const HOUR = 3_600_000;
const VN = 7 * HOUR; // Vietnam is UTC+7, no DST

interface TT { code: string; name: string; description?: string; price: number; capacity: number }
interface GaEvent {
  slug: string; title: string; summary: string; descriptionHtml: string; organizer: string; tags: string[];
  cover: string; venue: string; inDays: number; hourVN: number; hours: number; types: TT[];
}

/** The two events dev:seed-seated makes: only their cover changes here. */
const MAP_COVERS: { slug: string; cover: string }[] = [
  { slug: 'hoa-nhac-mua-dong', cover: 'orchestra.jpg' },
  { slug: 'fan-meeting-zones', cover: 'fan-lightsticks.jpg' },
];

const GA_EVENTS: GaEvent[] = [
  {
    slug: 'dem-nhac-sao-dem-live-in-concert', title: 'Đêm Nhạc Sao Đêm — Live in Concert', organizer: 'Sao Đêm Entertainment',
    summary: 'Đêm nhạc live hoành tráng với dàn nghệ sĩ trẻ, ban nhạc sống và hệ thống ánh sáng sân khấu quy mô lớn.',
    descriptionHtml: '<p>Sao Đêm Live in Concert quy tụ ba giọng ca trẻ Lam Khuê, Minh Trạch và nhóm Vệt Sáng cùng ban nhạc sống 12 người. '
      + 'Hơn hai giờ biểu diễn với những bản hit được phối lại, kết hợp màn trình diễn ánh sáng và laser trên sân khấu 24 mét.</p>'
      + '<p>Cửa mở lúc 18:00. Khu Fanzone đứng sát sân khấu, khu VIP có lối vào riêng và quầy nước.</p>',
    tags: ['concert', 'live'], cover: 'concert-crowd.jpg', venue: PHU_THO, inDays: 9, hourVN: 19.5, hours: 3,
    types: [
      { code: 'GA', name: 'Vé thường', price: 550_000, capacity: 2000 },
      { code: 'FANZONE', name: 'Fanzone', description: 'Đứng khu sát sân khấu', price: 1_200_000, capacity: 500 },
      { code: 'VIP', name: 'VIP', description: 'Lối vào riêng, quầy nước', price: 2_500_000, capacity: 150 },
    ],
  },
  {
    slug: 'le-hoi-edm-song-dem-2026', title: 'Lễ hội EDM Sóng Đêm 2026', organizer: 'Sóng Đêm Festival',
    summary: 'Một đêm EDM với bốn DJ, sân khấu laser và màn hình LED khổng lồ. Mở cửa từ 17:00, âm nhạc đến nửa đêm.',
    descriptionHtml: '<p>Sóng Đêm 2026 là lễ hội nhạc điện tử ngoài trời với line-up DJ Kairo, Nova Linh, Hải Âm và bộ đôi The Pulse. '
      + 'Sân khấu chính có hệ thống laser, pháo giấy và màn hình LED toàn cảnh.</p>'
      + '<p>Khu VIP có sàn nhảy riêng, bar và lối thoát nhanh. Khu Platinum đứng ngay giữa sân khấu, có phục vụ đồ uống.</p>',
    tags: ['edm', 'festival'], cover: 'edm-festival.jpg', venue: PHU_THO, inDays: 21, hourVN: 17, hours: 6,
    types: [
      { code: 'GA', name: 'Vé thường', price: 750_000, capacity: 3000 },
      { code: 'VIP', name: 'VIP', description: 'Sàn nhảy riêng, bar', price: 1_800_000, capacity: 600 },
      { code: 'PLAT', name: 'Platinum', description: 'Khu giữa sân khấu, đồ uống', price: 3_500_000, capacity: 100 },
    ],
  },
  {
    slug: 'kich-nguoi-gac-den-bien', title: 'Kịch: Người Gác Đèn Biển', organizer: 'Nhà hát Kịch Hải Âu',
    summary: 'Vở kịch nói về người gác đèn biển cuối cùng và lá thư chưa gửi. Hai tiếng, một nhân vật chính, nhiều lớp cảm xúc.',
    descriptionHtml: '<p>Người Gác Đèn Biển kể về ông Tư, người trông hải đăng suốt ba mươi năm, và cô gái trẻ đến mang theo một lá thư đến muộn. '
      + 'Vở diễn do đạo diễn Hoài Thương dàn dựng với sự tham gia của nghệ sĩ Quốc Bảo và Thu Hà.</p>'
      + '<p>Thời lượng khoảng 110 phút, có một lần nghỉ giữa giờ. Khuyến nghị cho khán giả từ 12 tuổi.</p>',
    tags: ['kịch', 'sân khấu'], cover: 'theatre.jpg', venue: HOA_BINH, inDays: 14, hourVN: 20, hours: 2,
    types: [
      { code: 'B', name: 'Hạng B', price: 300_000, capacity: 150 },
      { code: 'A', name: 'Hạng A', price: 550_000, capacity: 100 },
    ],
  },
  {
    slug: 'hai-doc-thoai-cuoi-ra-nuoc-mat', title: 'Hài độc thoại: Cười Ra Nước Mắt', organizer: 'Mic & Cười',
    summary: 'Đêm hài độc thoại với bốn nghệ sĩ trẻ: chuyện đi làm, chuyện nhà trọ, chuyện yêu đương và cả chuyện không dám kể với mẹ.',
    descriptionHtml: '<p>Cười Ra Nước Mắt có sự góp mặt của bốn comedian Tuấn Rô, Bảo Ngọc, Khoa Bép và Mai Mỉa, mỗi người 20 phút với chất liệu riêng. '
      + 'Chương trình dành cho khán giả từ 16 tuổi, có nội dung hài đời thường.</p>'
      + '<p>Khu Bàn VIP có phục vụ đồ uống và ngồi sát sân khấu, số lượng giới hạn.</p>',
    tags: ['hài', 'độc thoại'], cover: 'comedy-mic.jpg', venue: BEN_THANH, inDays: 5, hourVN: 20, hours: 2,
    types: [
      { code: 'GA', name: 'Vé thường', price: 350_000, capacity: 250 },
      { code: 'VIPTBL', name: 'Bàn VIP', description: 'Ngồi sát sân khấu, kèm đồ uống', price: 800_000, capacity: 40 },
    ],
  },
  {
    slug: 'giao-huu-sai-gon-stars-ha-noi-legends', title: 'Giao hữu bóng đá: Sài Gòn Stars vs Hà Nội Legends', organizer: 'Quỹ Bóng Đá Vì Cộng Đồng',
    summary: 'Trận giao hữu từ thiện giữa hai đội cựu cầu thủ, đêm hội bóng đá với màn trình diễn mở màn và pháo hoa kết thúc.',
    descriptionHtml: '<p>Sài Gòn Stars gặp Hà Nội Legends trong trận giao hữu gây quỹ học bổng cho trẻ em vùng cao. '
      + 'Hai đội gồm các cựu cầu thủ cùng khách mời là những gương mặt quen thuộc của làng bóng Việt Nam.</p>'
      + '<p>Khai mạc 18:30, bóng lăn lúc 19:00, pháo hoa sau trận. Vé khán đài A có mái che và ghế riêng.</p>',
    tags: ['bóng đá', 'từ thiện'], cover: 'stadium-night.jpg', venue: PHU_THO, inDays: 35, hourVN: 19, hours: 3,
    types: [
      { code: 'C', name: 'Khán đài C', price: 300_000, capacity: 5000 },
      { code: 'B', name: 'Khán đài B', price: 600_000, capacity: 3000 },
      { code: 'A', name: 'Khán đài A', description: 'Có mái che', price: 1_200_000, capacity: 1500 },
    ],
  },
  {
    slug: 'indie-night-may-lang-thang', title: 'Indie Night: Mây Lang Thang', organizer: 'Mây Lang Thang Crew',
    summary: 'Đêm nhạc indie bốn ban nhạc trẻ trong không gian ấm, gần sân khấu, nhạc mới và những bài cũ chơi lại.',
    descriptionHtml: '<p>Mây Lang Thang quy tụ Hạt Mưa Đầu Mùa, Phố Không Tên, Ngọn Đèn Xa và Kim Đồng Hồ với những ca khúc tự sáng tác. '
      + 'Đêm nhạc không gian mở, đứng tự do, có khu nghỉ và quầy cà phê.</p>'
      + '<p>Vé Early Bird số lượng giới hạn, hết là trở về giá thường.</p>',
    tags: ['indie', 'live'], cover: 'rock-band.jpg', venue: BEN_THANH, inDays: 49, hourVN: 19.5, hours: 3.5,
    types: [
      { code: 'EARLY', name: 'Early Bird', price: 400_000, capacity: 100 },
      { code: 'GA', name: 'Vé thường', price: 480_000, capacity: 400 },
    ],
  },
];

async function admin<T = Record<string, unknown>>(method: string, path: string, body?: unknown): Promise<T> {
  const r = await fetch(`${ADMIN}${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${path} → ${r.status} ${text}`);
  return (text ? JSON.parse(text) : {}) as T;
}

const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));
const log = (m: string) => console.log(`dev:seed-demo: ${m}`);

interface Presign { id: string; uploadUrl: string; headers: Record<string, string> }
interface MediaView { id: string; status: 'PENDING' | 'READY' | 'FAILED'; error?: string }

/** One cover through presign, PUT, complete, then poll until media.process made it READY. Resolves with the media id. */
async function uploadCover(file: string): Promise<string> {
  const data = readFileSync(fileURLToPath(new URL(`./covers/${file}`, import.meta.url)));
  const p = await admin<Presign>('POST', '/v1/admin/media/presign', { mime: 'image/jpeg', bytes: data.length });
  const put = await fetch(p.uploadUrl, { method: 'PUT', headers: p.headers, body: data });
  if (!put.ok) throw new Error(`PUT ${file} to the object store → ${put.status} ${await put.text()}`);
  await admin('POST', `/v1/admin/media/${p.id}/complete`);
  const deadline = Date.now() + 60_000;
  for (;;) {
    const v = await admin<MediaView>('GET', `/v1/admin/media/${p.id}`);
    if (v.status === 'READY') return v.id;
    if (v.status === 'FAILED') throw new Error(`media ${p.id} (${file}) FAILED: ${v.error ?? 'MEDIA_INVALID'}`);
    if (Date.now() >= deadline) throw new Error(`media ${p.id} (${file}) not READY after 60s: is the queue worker running?`);
    await sleep(1000);
  }
}

/** Sets the cover of an event that has none or still has the dev seed placeholder; any other cover is left alone. */
async function ensureCover(eventId: string, slug: string, file: string): Promise<void> {
  const ev = await admin<{ coverMediaId: string | null }>('GET', `/v1/admin/events/${eventId}`);
  if (ev.coverMediaId && !DEV_COVERS.has(ev.coverMediaId)) {
    log(`${slug} already has its own cover, left as it is`);
    return;
  }
  const media = await uploadCover(file);
  await admin('PATCH', `/v1/admin/events/${eventId}`, { coverMediaId: media });
  log(`${slug} cover = ${file} (media ${media})`);
}

async function findEvent(slug: string): Promise<{ id: string } | undefined> {
  return (await admin<{ items: { id: string; slug: string }[] }>('GET', `/v1/admin/events?q=${slug}`)).items.find((e) => e.slug === slug);
}

interface AdminShow { id: string; ticketTypes: { id: string; code: string }[] }

async function seedGa(d: GaEvent): Promise<void> {
  const onSale = (await fetch(`${EDGE}/v1/events/${d.slug}`)).ok;
  const found = await findEvent(d.slug);
  if (onSale && found) {
    log(`${EDGE}/events/${d.slug} already on sale, keeps its data`);
    await ensureCover(found.id, d.slug, d.cover);
    return;
  }
  const now = Date.now();
  const day = new Date(now + d.inDays * DAY + VN);
  const starts = new Date(Date.UTC(day.getUTCFullYear(), day.getUTCMonth(), day.getUTCDate()) + d.hourVN * HOUR - VN);
  const ends = new Date(starts.getTime() + d.hours * HOUR);
  const sale = { saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(starts.getTime() - HOUR).toISOString() };

  const media = found ? undefined : await uploadCover(d.cover); // a draft keeps what it has; ensureCover below covers it
  const ev = found ?? await admin<{ id: string }>('POST', '/v1/admin/events', {
    slug: d.slug, title: d.title, summary: d.summary, descriptionHtml: d.descriptionHtml, tags: d.tags, categoryId: CATEGORY,
    organizerName: d.organizer, saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: media,
  });
  if (found) await ensureCover(found.id, d.slug, d.cover);
  const shows = found ? (await admin<{ shows: AdminShow[] }>('GET', `/v1/admin/events/${ev.id}`)).shows : [];
  const show: AdminShow = shows[0] ?? { ticketTypes: [], ...await admin<{ id: string }>('POST', `/v1/admin/events/${ev.id}/shows`, {
    venueId: d.venue, startsAt: starts.toISOString(), endsAt: ends.toISOString(),
  }) };
  for (const t of d.types) {
    if (show.ticketTypes.some((x) => x.code === t.code)) continue;
    await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
      code: t.code, name: t.name, ...(t.description ? { description: t.description } : {}), price: t.price, capacity: t.capacity, mode: 'GA', ...sale,
    });
  }
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  log(`${EDGE}/events/${d.slug} is on sale (event ${ev.id}, show ${show.id})`);
}

export async function seedDemo(): Promise<void> {
  for (const m of MAP_COVERS) {
    const ev = await findEvent(m.slug);
    if (!ev) {
      log(`${m.slug} does not exist yet (run pnpm dev:seed-seated), cover skipped`);
      continue;
    }
    await ensureCover(ev.id, m.slug, m.cover);
  }
  for (const d of GA_EVENTS) await seedGa(d);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await seedDemo();
  } catch (e) {
    console.error(`dev:seed-demo failed: ${(e as Error).message}`);
    process.exit(1);
  }
}
