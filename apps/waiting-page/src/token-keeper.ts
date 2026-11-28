// The buyer's access token on the waiting page (15 min, spec 04 §4.2). The web app renews it with the dt_rt
// cookie (POST /v1/auth/refresh); the waiting page did not, so a buyer waiting longer than 15 minutes (or opening
// the queue in a new tab) was sent to /login. TokenKeeper renews it the same way: before it lapses, when it is
// missing, and once after a 401; only when the cookie session is really over does the page go to /login.

/** Renew this long before exp (clock skew, the request in flight). */
export const RENEW_BEFORE_MS = 60_000;
/** A 401 right after a renewal is not retried again: the session is gone (or the account blocked). */
export const RENEW_LOOP_GUARD_MS = 10_000;

export interface TokenKeeperDeps {
  read(): string | null;
  write(token: string | null): void;
  /** POST /v1/auth/refresh (same origin, JSON, cookie): the new access token, or null when refused. */
  refresh(): Promise<string | null>;
  now?: () => number;
}

/** The token's exp (ms since epoch), or null when unreadable. */
export function tokenExpMs(jwt: string | null | undefined): number | null {
  if (!jwt) return null;
  try {
    const b64 = jwt.split('.')[1]!.replace(/-/g, '+').replace(/_/g, '/');
    const p = JSON.parse(atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4))) as { exp?: unknown };
    return typeof p.exp === 'number' ? p.exp * 1000 : null;
  } catch {
    return null;
  }
}

export class TokenKeeper {
  private inflight: Promise<boolean> | null = null;
  private renewedAt = Number.NEGATIVE_INFINITY;
  private readonly now: () => number;

  constructor(private readonly d: TokenKeeperDeps) {
    this.now = d.now ?? Date.now;
  }

  current(): string | null {
    return this.d.read();
  }

  /** A token good for the next request: renewed first when missing or about to lapse; null = sign in again. */
  async get(): Promise<string | null> {
    const t = this.d.read();
    const exp = tokenExpMs(t);
    if (t && (exp === null || exp - this.now() > RENEW_BEFORE_MS)) return t;
    return (await this.renew()) ? this.d.read() : null;
  }

  /** One renewal at a time; true when a new token is stored. */
  renew(): Promise<boolean> {
    this.inflight ??= (async () => {
      try {
        const t = await this.d.refresh();
        if (!t) return false;
        this.d.write(t);
        this.renewedAt = this.now();
        return true;
      } catch {
        return false;
      } finally {
        this.inflight = null;
      }
    })();
    return this.inflight;
  }

  /** After a 401: true when a renewal worked (retry the call), false when the buyer must sign in again. */
  async recover(): Promise<boolean> {
    if (this.now() - this.renewedAt < RENEW_LOOP_GUARD_MS) return false; // renewed just now and still refused
    return this.renew();
  }
}

/** The page's refresh call: POST /v1/auth/refresh, same origin, JSON (the api's login-CSRF rule), cookie only. */
export async function refreshAccessToken(fetchFn: typeof fetch = (...a) => globalThis.fetch(...a)): Promise<string | null> {
  const r = await fetchFn('/v1/auth/refresh', {
    method: 'POST', credentials: 'same-origin',
    headers: { 'content-type': 'application/json', accept: 'application/json' }, body: '{}',
  });
  if (!r.ok) return null;
  const d = (await r.json().catch(() => null)) as { accessToken?: unknown } | null;
  return typeof d?.accessToken === 'string' && d.accessToken ? d.accessToken : null;
}
