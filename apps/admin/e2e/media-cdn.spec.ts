import { request as httpRequest } from 'node:http';
import { readFileSync } from 'node:fs';
import { expect, test, type APIRequestContext } from '@playwright/test';
import { CDN_URL, S3_URL } from '../../waiting-page/e2e/helpers.js';

// Media store + fake CDN (01 §1.6; docker-compose services s3, s3-init, cdn; `pnpm full:up` or `pnpm dev`):
// a cover uploaded through the backoffice api (presign → PUT to the upload bucket → complete → media.process,
// which writes the media bucket) is served by the CDN on :8090, cached (MISS, then HIT) and immutable; the CDN
// serves nothing but processed media keys, and the store refuses anonymous reads of the upload bucket and any
// anonymous listing.
const STAFF = '00000000-0000-4000-8000-0000000000a1';
const CDN = CDN_URL;
const STORE = S3_URL;
const MEDIA_BUCKET = 'dticket-media-dev';
const UPLOAD_BUCKET = 'dticket-uploads-dev';
const JPEG = readFileSync(new URL('../../../infra/s3/seed/media/2026/01/01900000-0000-7000-8000-000000000032.jpg', import.meta.url));

interface Presign { id: string; uploadUrl: string; headers: Record<string, string> }
interface Media { id: string; status: string; url?: string; error?: string }

const admin = { 'x-dev-staff': STAFF, 'content-type': 'application/json' };

async function presign(request: APIRequestContext, bytes: number): Promise<Presign> {
  const r = await request.post('/v1/admin/media/presign', { headers: admin, data: { mime: 'image/jpeg', bytes } });
  expect(r.status()).toBe(201);
  return r.json();
}

/** GET as sent, without client-side path normalisation (`..` stays in the request line). */
function rawGet(url: string): Promise<number> {
  const u = new URL(url);
  const path = url.slice(u.origin.length);
  return new Promise((resolve, reject) => {
    const req = httpRequest({ host: u.hostname, port: u.port, path, method: 'GET' }, (res) => {
      res.resume();
      resolve(res.statusCode ?? 0);
    });
    req.on('error', reject);
    req.end();
  });
}

test('media: upload → processed → CDN MISS then HIT, immutable; nothing else is served', async ({ request }) => {
  const p = await presign(request, JPEG.length);
  const put = await request.put(p.uploadUrl, { headers: p.headers, data: JPEG });
  expect(put.status()).toBe(200);
  expect((await request.post(`/v1/admin/media/${p.id}/complete`, { headers: { 'x-dev-staff': STAFF } })).status()).toBe(202);

  let m: Media = { id: p.id, status: 'PENDING' };
  await expect.poll(async () => {
    m = await (await request.get(`/v1/admin/media/${p.id}`, { headers: { 'x-dev-staff': STAFF } })).json();
    return m.status;
  }, { timeout: 30_000, intervals: [1000] }).toBe('READY');
  expect(m.url).toMatch(new RegExp(`^${CDN}/media/\\d{4}/\\d{2}/${p.id}_w960\\.jpg$`));

  const first = await request.get(m.url!);
  expect(first.status()).toBe(200);
  expect(first.headers()['x-cache-status']).toBe('MISS');
  expect(first.headers()['cache-control']).toContain('immutable');
  expect(first.headers()['content-type']).toBe('image/jpeg');
  expect(first.headers()['x-content-type-options']).toBe('nosniff');
  expect(Object.keys(first.headers()).filter((h) => h.startsWith('x-amz-'))).toEqual([]);
  const second = await request.get(m.url!);
  expect(second.headers()['x-cache-status']).toBe('HIT');

  // nothing but processed keys: no traversal, no root, no bucket listing, no uploads/
  expect(await rawGet(`${CDN}/media/../uploads/x`)).toBe(404);
  expect(await rawGet(`${CDN}/`)).toBe(404);
  expect(await rawGet(`${CDN}/${MEDIA_BUCKET}/`)).toBe(404);
  expect(await rawGet(`${CDN}/${UPLOAD_BUCKET}/uploads/${p.id}`)).toBe(404);
  expect(await rawGet(`${CDN}/uploads/${p.id}`)).toBe(404);
  expect(await rawGet(m.url!.replace('_w960.jpg', '_w960.png'))).toBe(404); // variants are JPEG only
  expect(await rawGet(m.url!.replace('_w960.jpg', '.webp'))).toBe(404);
  expect((await request.post(m.url!)).status()).toBe(404);

  // an upload never completed stays in the upload bucket: the store refuses it to anonymous readers
  const q = await presign(request, JPEG.length);
  expect(new URL(q.uploadUrl).pathname).toBe(`/${UPLOAD_BUCKET}/uploads/${q.id}`);
  expect((await request.put(q.uploadUrl, { headers: q.headers, data: JPEG })).status()).toBe(200);
  expect(await rawGet(`${STORE}/${UPLOAD_BUCKET}/uploads/${q.id}`)).toBe(403);
  expect(await rawGet(`${STORE}/${UPLOAD_BUCKET}/`)).toBe(403);
  expect(await rawGet(`${STORE}/${UPLOAD_BUCKET}/?list-type=2&prefix=uploads/`)).toBe(403);
  // the media bucket: anonymous reads of objects only (infra/s3/s3.json), never a listing, never a write
  const key = new URL(m.url!).pathname; // /media/yyyy/mm/{id}_w960.jpg
  expect(await rawGet(`${STORE}/${MEDIA_BUCKET}${key}`)).toBe(200);
  expect(await rawGet(`${STORE}/${MEDIA_BUCKET}/`)).toBe(403);
  expect(await rawGet(`${STORE}/${MEDIA_BUCKET}/?list-type=2&prefix=media/`)).toBe(403);
  expect((await request.put(`${STORE}/${MEDIA_BUCKET}/media/evil.jpg`, { data: JPEG })).status()).toBe(403);
});

test('media: the presigned PUT is bound to its Content-Type and length', async ({ request }) => {
  const p = await presign(request, JPEG.length);
  expect((await request.put(p.uploadUrl, { headers: { 'Content-Type': 'text/html' }, data: JPEG })).status()).toBe(403);
  expect((await request.put(p.uploadUrl, { headers: p.headers, data: JPEG.subarray(0, JPEG.length - 1) })).status()).toBe(403);
});
