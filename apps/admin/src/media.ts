// Cover image upload (spec 01 §1.6): presign on the api, PUT the file straight to the object store with the
// signed headers (Content-Length is signed too; the browser sets it from the body), complete, then poll until
// the media.process job has re-encoded it (READY) or refused it (FAILED). Slugs: the event.slug CHECK.
import { AdminApi, ApiError } from './api.js';

export const SLUG_RE = /^[a-z0-9]+(-[a-z0-9]+)*$/;

/** A slug the api accepts: lower-case letters and digits in groups joined by single hyphens, ≤ 120 chars. */
export function validSlug(s: string): boolean {
  return s.length >= 1 && s.length <= 120 && SLUG_RE.test(s);
}

export const COVER_MIMES = ['image/jpeg', 'image/png', 'image/webp'] as const;
export const MAX_COVER_BYTES = 10 * 1024 * 1024;

export interface MediaView {
  id: string;
  status: 'PENDING' | 'READY' | 'FAILED';
  url?: string;
  srcset?: string;
  variants?: Record<string, string>;
  error?: string;
  width?: number;
  height?: number;
}

interface Presign { id: string; uploadUrl: string; headers: Record<string, string> }

export interface UploadOptions {
  api: AdminApi;
  /** fetch for the PUT to the store (tests) */
  fetch?: typeof fetch;
  sleep?: (ms: number) => Promise<void>;
  now?: () => number;
  pollMs?: number;
  timeoutMs?: number;
  /** progress for the UI: uploading → processing */
  onStage?: (stage: 'uploading' | 'processing') => void;
}

const wait = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));

/**
 * Uploads one image and resolves with the READY media (its id goes into PATCH coverMediaId). Refusals are
 * ApiErrors with the api's codes (MEDIA_TYPE, MEDIA_TOO_LARGE, MEDIA_INVALID), plus UPLOAD_FAILED (the store
 * refused the PUT) and MEDIA_TIMEOUT (not processed within timeoutMs).
 */
export async function uploadCover(file: Blob, o: UploadOptions): Promise<MediaView> {
  const f = o.fetch ?? ((...a) => globalThis.fetch(...a));
  const sleep = o.sleep ?? wait;
  const now = o.now ?? Date.now;
  const pollMs = o.pollMs ?? 1000;
  const timeoutMs = o.timeoutMs ?? 30_000;
  if (!(COVER_MIMES as readonly string[]).includes(file.type)) throw new ApiError(415, 'MEDIA_TYPE');
  if (file.size > MAX_COVER_BYTES) throw new ApiError(413, 'MEDIA_TOO_LARGE');
  o.onStage?.('uploading');
  const p = await o.api.call<Presign>('POST', '/v1/admin/media/presign', { mime: file.type, bytes: file.size });
  let put: Response;
  try {
    put = await f(p.uploadUrl, { method: 'PUT', headers: p.headers, body: file });
  } catch {
    throw new ApiError(0, 'UPLOAD_FAILED');
  }
  if (!put.ok) throw new ApiError(put.status, 'UPLOAD_FAILED');
  await o.api.call('POST', `/v1/admin/media/${p.id}/complete`);
  o.onStage?.('processing');
  const deadline = now() + timeoutMs;
  for (;;) {
    const v = await o.api.call<MediaView>('GET', `/v1/admin/media/${p.id}`);
    if (v.status === 'READY') return v;
    if (v.status === 'FAILED') throw new ApiError(422, v.error ?? 'MEDIA_INVALID');
    if (now() >= deadline) throw new ApiError(0, 'MEDIA_TIMEOUT');
    await sleep(pollMs);
  }
}
