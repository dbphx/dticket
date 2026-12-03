// Client for the dticket api on the same origin (nginx :8080 → api /v1/). The access token lives in this
// tab's sessionStorage under the waiting page's key; the refresh token is the HttpOnly dt_rt cookie
// (Path=/v1/auth), so a 401 is answered by one POST /v1/auth/refresh and one retry. The auth POSTs always
// carry a JSON body: the api refuses any other Content-Type there (415, login CSRF).
import { sdel, sget, sset } from './storage.js';

/** Same key as apps/waiting-page/src/session.ts ACCESS_KEY: the waiting page reads the token from here. */
export const ACCESS_KEY = 'dt_access';

/** The longest wait a Retry-After header can impose (s): a huge value must never lock a button or stall a poll. */
export const RETRY_AFTER_MAX_S = 300;

/**
 * The Retry-After header as whole seconds to wait: delta-seconds ("12") or an HTTP-date ("Wed, 03 Dec 2026
 * 15:00:00 GMT", counted from `nowMs`). Missing, unreadable, negative, zero or past → null (no wait named);
 * anything longer than RETRY_AFTER_MAX_S is cut to it.
 */
export function parseRetryAfter(raw: string | null | undefined, nowMs: number = Date.now()): number | null {
  const v = raw?.trim();
  if (!v) return null;
  let s: number;
  if (/^\d+(\.\d+)?$/.test(v)) s = Number(v);
  else if (/[a-z]/i.test(v)) s = (Date.parse(v) - nowMs) / 1000; // an HTTP-date always has a day / month name
  else return null; // "-5", "1e9", "soon!"…
  if (!Number.isFinite(s) || s <= 0) return null;
  return Math.min(RETRY_AFTER_MAX_S, Math.ceil(s));
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly details: Record<string, unknown> = {},
    readonly retryAfterS: number | null = null,
  ) {
    super(code);
    this.name = 'ApiError';
  }
}

export interface ApiOptions {
  storage: Storage;
  fetch?: typeof fetch;
  base?: string;
}

export interface CallOptions {
  auth?: boolean;
  body?: unknown;
  headers?: Record<string, string>;
  /** fetch `keepalive`: the request survives the page navigating away (a best-effort write before a redirect). */
  keepalive?: boolean;
  /**
   * Skip the browser's HTTP cache (fetch `cache: 'no-cache'`, revalidate with the server). For a re-read right
   * after the server said our copy is out of date (SEAT_UNAVAILABLE, SOLD_OUT, …): the catalog answers carry
   * max-age 1–2 s, so a plain re-read inside that window gets the very copy that was just refused.
   */
  fresh?: boolean;
}

export interface LoginAnswer {
  accessToken: string;
  expiresIn?: number;
  customer?: { id: string; fullName?: string | null; phone?: string | null };
  isNewCustomer?: boolean;
}

export class Api {
  private readonly storage: Storage;
  private readonly f: typeof fetch;
  private readonly base: string;
  private inflight: Promise<boolean> | null = null;

  constructor(o: ApiOptions) {
    this.storage = o.storage;
    this.f = o.fetch ?? ((...a) => globalThis.fetch(...a));
    this.base = o.base ?? '';
  }

  token(): string | null {
    return sget(this.storage, ACCESS_KEY);
  }

  setToken(t: string): void {
    sset(this.storage, ACCESS_KEY, t);
  }

  clearToken(): void {
    sdel(this.storage, ACCESS_KEY);
  }

  /**
   * POST /v1/auth/refresh with the dt_rt cookie; one request at a time. True when a new token was stored,
   * false when the api says the session is gone (401). Network errors and 5xx are thrown: the buyer is not
   * signed out by a blip, the caller shows an error and keeps the current token.
   */
  refresh(): Promise<boolean> {
    this.inflight ??= (async () => {
      try {
        const r = await this.send('POST', '/v1/auth/refresh', { body: {} });
        const t = (r.data as LoginAnswer | null)?.accessToken;
        if (!t) return false;
        this.setToken(t);
        return true;
      } catch (e) {
        if (e instanceof ApiError && e.status === 401) return false;
        throw e;
      } finally {
        this.inflight = null;
      }
    })();
    return this.inflight;
  }

  async call<T = unknown>(method: string, path: string, o: CallOptions = {}): Promise<{ status: number; data: T }> {
    if (!o.auth) return this.send<T>(method, path, o);
    if (!this.token() && !(await this.refresh())) throw new ApiError(401, 'UNAUTHENTICATED');
    try {
      return await this.send<T>(method, path, o, this.token());
    } catch (e) {
      if (!(e instanceof ApiError) || e.status !== 401) throw e;
    }
    if (!(await this.refresh())) {
      this.clearToken();
      throw new ApiError(401, 'UNAUTHENTICATED');
    }
    return this.send<T>(method, path, o, this.token());
  }

  async logout(): Promise<void> {
    try {
      await this.send('POST', '/v1/auth/logout', { body: {} });
    } catch {
      // the local token goes anyway
    }
    this.clearToken();
  }

  private async send<T>(method: string, path: string, o: CallOptions, bearer?: string | null): Promise<{ status: number; data: T }> {
    const headers: Record<string, string> = { accept: 'application/json', ...o.headers };
    if (bearer) headers.authorization = `Bearer ${bearer}`;
    if (o.body !== undefined) headers['content-type'] = 'application/json';
    let res: Response;
    try {
      res = await this.f(this.base + path, {
        method, headers, credentials: 'same-origin',
        body: o.body === undefined ? undefined : JSON.stringify(o.body),
        ...(o.fresh ? { cache: 'no-cache' as RequestCache } : {}),
        ...(o.keepalive ? { keepalive: true } : {}),
      });
    } catch {
      throw new ApiError(0, 'NETWORK');
    }
    const text = await res.text().catch(() => '');
    let data: unknown = null;
    try {
      data = text ? JSON.parse(text) : null;
    } catch {
      data = null;
    }
    if (res.ok) return { status: res.status, data: data as T };
    const err = (data as { error?: { code?: unknown; details?: unknown } } | null)?.error;
    const code = typeof err?.code === 'string' && err.code ? err.code : `HTTP_${res.status}`;
    const details = err?.details && typeof err.details === 'object' ? err.details as Record<string, unknown> : {};
    throw new ApiError(res.status, code, details, parseRetryAfter(res.headers.get('retry-after')));
  }
}
