// Signed device requests (global constraints, device auth). Every call but enroll carries
//   Authorization: Device <token>, X-Device-Ts (unix ms, the server-corrected clock) and
//   X-Device-Sig = base64url, no padding, of the raw 64-byte r‖s ECDSA P-256 / SHA-256 signature (WebCrypto's
//   output as is) over  METHOD \n request-target exactly as sent \n ts \n lowercase-hex(sha256(body)).
// The server refuses a replay of one signature (same r) for 5 minutes, so each call signs afresh, retries too.

const enc = new TextEncoder();

export class ApiError extends Error {
  override name = 'ApiError';
  constructor(readonly status: number, readonly code: string, message = code) {
    super(message);
  }
}

/** No answer at all: offline, DNS, reset or the call's own timeout. */
export class NetworkError extends Error {
  override name = 'NetworkError';
}

export function b64url(bytes: Uint8Array): string {
  let s = '';
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

export function b64urlDecode(s: string): Uint8Array<ArrayBuffer> {
  const b = atob(s.replace(/-/g, '+').replace(/_/g, '/'));
  return Uint8Array.from(b, (c) => c.charCodeAt(0));
}

export async function sha256Hex(bytes: Uint8Array): Promise<string> {
  const d = new Uint8Array(await crypto.subtle.digest('SHA-256', bytes as BufferSource));
  return Array.from(d, (x) => x.toString(16).padStart(2, '0')).join('');
}

export function signingString(method: string, target: string, ts: number, bodyHex: string): string {
  return `${method}\n${target}\n${ts}\n${bodyHex}`;
}

export async function signRequest(key: CryptoKey, method: string, target: string, ts: number, body: Uint8Array): Promise<string> {
  const msg = enc.encode(signingString(method, target, ts, await sha256Hex(body)));
  return b64url(new Uint8Array(await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, key, msg)));
}

/** The device key: P-256, the private half never extractable (it lives as a CryptoKey in IndexedDB). */
export function generateDeviceKey(): Promise<CryptoKeyPair> {
  return crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, false, ['sign', 'verify']) as Promise<CryptoKeyPair>;
}

export async function publicJwk(pub: CryptoKey): Promise<{ kty: string; crv: string; x: string; y: string }> {
  const j = await crypto.subtle.exportKey('jwk', pub);
  return { kty: j.kty!, crv: j.crv!, x: j.x!, y: j.y! };
}

async function readError(r: Response): Promise<ApiError> {
  let code = `HTTP_${r.status}`;
  try {
    const j = (await r.json()) as { error?: { code?: string } };
    if (j?.error?.code) code = j.error.code;
  } catch { /* an HTML error page from a gateway */ }
  return new ApiError(r.status, code);
}

/** POST /v1/checkin/enroll: the enroll code and the public key; the only unsigned call. */
export async function enroll(code: string, publicKey: CryptoKey, appVersion: string, fetchImpl: typeof fetch = fetch): Promise<EnrollAnswer> {
  let r: Response;
  try {
    r = await fetchImpl('/v1/checkin/enroll', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ enrollCode: code, publicKey: await publicJwk(publicKey), appVersion }),
      signal: AbortSignal.timeout(20_000),
    });
  } catch {
    throw new NetworkError('enroll: no answer');
  }
  if (!r.ok) throw await readError(r);
  return (await r.json()) as EnrollAnswer;
}

export interface EnrollAnswer {
  deviceToken: string;
  device: { id: string; label: string };
  show: { id: string };
  gate: { id: string; name: string; allowedTicketTypeIds: string[]; allowedZoneCodes: string[] } | null;
  serverTime: string;
}

export interface ApiOpts { timeoutMs?: number; gzipOk?: boolean }

export interface ApiLike {
  request(method: string, target: string, body?: unknown, opts?: ApiOpts): Promise<{ status: number; json: any }>;
}

export class DeviceApi implements ApiLike {
  constructor(private readonly d: { token: string; key: CryptoKey; now: () => number; fetchImpl?: typeof fetch }) {}

  async request(method: string, target: string, body?: unknown, opts: ApiOpts = {}): Promise<{ status: number; json: any }> {
    const bytes = body === undefined ? new Uint8Array() : enc.encode(JSON.stringify(body));
    const ts = this.d.now();
    const headers = new Headers({
      authorization: `Device ${this.d.token}`,
      'x-device-ts': String(ts),
      'x-device-sig': await signRequest(this.d.key, method, target, ts, bytes),
    });
    if (body !== undefined) headers.set('content-type', 'application/json');
    let r: Response;
    try {
      r = await (this.d.fetchImpl ?? fetch)(target, {
        method, headers, body: body === undefined ? undefined : bytes as BufferSource, cache: 'no-store',
        signal: AbortSignal.timeout(opts.timeoutMs ?? 15_000),
      });
    } catch {
      throw new NetworkError(`${method} ${target}: no answer`);
    }
    if (!r.ok) throw await readError(r);
    let json: unknown = null;
    try {
      json = await r.json();
    } catch { /* empty body */ }
    return { status: r.status, json };
  }
}
