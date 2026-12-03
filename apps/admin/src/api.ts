// Client for the api's staff routes (/v1/admin/*, internal/catalogadmin) on the same origin. Staff auth is
// the dev mock for now (X-Dev-Staff: <uuid>, spec 04 staff login not built); the id lives in this tab's
// sessionStorage. Writes always send JSON (the api answers 415 to anything else).

export const STAFF_KEY = 'dt_staff';

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly details: Record<string, unknown> = {},
    /** The Retry-After header (seconds), when the answer had one. */
    readonly retryAfterS: number | null = null,
  ) {
    super(code);
    this.name = 'ApiError';
  }
}

export interface AdminApiOptions {
  storage: Storage;
  fetch?: typeof fetch;
}

export class AdminApi {
  private readonly storage: Storage;
  private readonly f: typeof fetch;

  constructor(o: AdminApiOptions) {
    this.storage = o.storage;
    this.f = o.fetch ?? ((...a) => globalThis.fetch(...a));
  }

  staff(): string | null {
    try {
      return this.storage.getItem(STAFF_KEY);
    } catch {
      return null;
    }
  }

  setStaff(id: string | null): void {
    try {
      if (id) this.storage.setItem(STAFF_KEY, id);
      else this.storage.removeItem(STAFF_KEY);
    } catch {
      /* private mode: the id lives only in memory until reload */
    }
  }

  async call<T = unknown>(method: string, path: string, body?: unknown): Promise<T> {
    return this.request<T>(method, path, body === undefined ? undefined : JSON.stringify(body));
  }

  /** GETs a file (a CSV export) with the staff header; the bytes as a Blob. */
  async blob(path: string): Promise<Blob> {
    const headers: Record<string, string> = {};
    const staff = this.staff();
    if (staff) headers['x-dev-staff'] = staff;
    const res = await this.f(path, { method: 'GET', headers });
    if (!res.ok) {
      let json: any = null;
      try { json = await res.json(); } catch { json = null; }
      const e = json?.error ?? {};
      throw new ApiError(res.status, typeof e.code === 'string' ? e.code : `HTTP_${res.status}`, e.details ?? {});
    }
    return res.blob();
  }

  /** Sends text that already is JSON (an uploaded .json file) as the body, unchanged. */
  async sendJsonText<T = unknown>(method: string, path: string, text: string): Promise<T> {
    return this.request<T>(method, path, text);
  }

  private async request<T>(method: string, path: string, body: string | undefined): Promise<T> {
    const headers: Record<string, string> = { accept: 'application/json' };
    const staff = this.staff();
    if (staff) headers['x-dev-staff'] = staff;
    if (body !== undefined) headers['content-type'] = 'application/json';
    const res = await this.f(path, { method, headers, body });
    if (res.status === 204) return null as T;
    let json: any = null;
    try {
      json = await res.json();
    } catch {
      json = null;
    }
    if (!res.ok) {
      const e = json?.error ?? {};
      const ra = Number(res.headers?.get?.('retry-after'));
      throw new ApiError(res.status, typeof e.code === 'string' ? e.code : `HTTP_${res.status}`, e.details ?? {}, Number.isFinite(ra) && ra > 0 ? ra : null);
    }
    return json as T;
  }
}
