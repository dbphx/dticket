import Fastify from 'fastify';
import { exportJWK, generateKeyPair, importJWK, SignJWT, type JWK } from 'jose';
import { v7 as uuidv7 } from 'uuid';
import { fileURLToPath } from 'node:url';

export interface MockIdentityOpts {
  privateJwk?: JWK;
  kid?: string;
  /** Fastify logger: true = info (every request), or a level (LOG_LEVEL). */
  logger?: boolean | { level: string };
  /** Token lifetime in seconds (default 900 = 15 min). Tests may pass a negative value to mint expired tokens. */
  ttlSeconds?: number;
}

export const MOCK_ISSUER = 'mock-identity';
export const MOCK_AUDIENCE = 'dticket';

/** Dev-only identity provider: JWKS plus an unauthenticated token minting endpoint. */
export async function buildMockIdentity(opts: MockIdentityOpts = {}) {
  const kid = opts.kid ?? 'mid-dev-1';
  const privateJwk = opts.privateJwk
    ?? await exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
  const { d: _d, ...pub } = privateJwk;
  void _d;
  const publicJwk: JWK = { ...pub, kid, alg: 'EdDSA', use: 'sig' };
  const key = await importJWK(privateJwk, 'EdDSA');

  const app = Fastify({ logger: opts.logger ?? false });

  app.get('/.well-known/jwks.json', async (_req, reply) => {
    reply.header('cache-control', 'public, max-age=60');
    return { keys: [publicJwk] };
  });

  app.post('/dev/token', async (req) => {
    const b = (req.body ?? {}) as { customerId?: string; phoneVerified?: boolean; blocked?: boolean; accountCreatedAt?: number };
    const customerId = typeof b.customerId === 'string' && b.customerId ? b.customerId : uuidv7();
    const claims: Record<string, unknown> = { phone_verified: b.phoneVerified ?? true, blocked: b.blocked ?? false };
    // account age (seconds since epoch) for the waiting room's NEW_ACCOUNT_BURST rule; omitted = unknown
    if (typeof b.accountCreatedAt === 'number' && Number.isFinite(b.accountCreatedAt)) {
      claims.account_created_at = Math.floor(b.accountCreatedAt);
    }
    const accessToken = await new SignJWT(claims)
      .setProtectedHeader({ alg: 'EdDSA', kid })
      .setIssuer(MOCK_ISSUER).setAudience(MOCK_AUDIENCE).setSubject(customerId)
      .setIssuedAt().setExpirationTime(Math.floor(Date.now() / 1000) + (opts.ttlSeconds ?? 900))
      .sign(key);
    return { accessToken, customerId };
  });

  // Task 12 ruling 1: a dev login page for the static waiting page. It mints a token through /dev/token
  // and goes back to `return` with `#token=<accessToken>` (the fragment never reaches a server log).
  // `return` must be an http(s) URL on localhost / 127.0.0.1 (any port), checked here (400 otherwise) and
  // again by the page script, so a minted token is never handed to another host. It is read client-side
  // from the query string and never echoed into the HTML.
  app.get('/dev/login', async (req, reply) => {
    const ret = (req.query as Record<string, unknown> | undefined)?.return;
    if (!isLocalReturn(ret)) {
      return reply.code(400).type('text/plain; charset=utf-8')
        .send('return must be an http(s) URL on localhost or 127.0.0.1');
    }
    reply.header('cache-control', 'no-store').type('text/html; charset=utf-8');
    return DEV_LOGIN_HTML;
  });

  return app;
}

const LOCAL_HOSTS = new Set(['localhost', '127.0.0.1']);

/** /dev/login only returns tokens to the local machine. */
export function isLocalReturn(raw: unknown): boolean {
  if (typeof raw !== 'string' || !raw) return false;
  try {
    const u = new URL(raw);
    return (u.protocol === 'http:' || u.protocol === 'https:') && LOCAL_HOSTS.has(u.hostname);
  } catch {
    return false;
  }
}

const DEV_LOGIN_HTML = `<!doctype html>
<html lang="vi">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>Đăng nhập (giả lập) — dticket</title>
<style>
  body { font: 16px/1.5 system-ui, sans-serif; max-width: 28rem; margin: 3rem auto; padding: 0 1rem; color: #1a1a1a; }
  label { display: block; margin: .75rem 0 .25rem; }
  input[type=text] { width: 100%; padding: .5rem; font: inherit; box-sizing: border-box; }
  button { margin-top: 1rem; padding: .6rem 1.2rem; font: inherit; }
  :focus-visible { outline: 3px solid #0b5fff; outline-offset: 2px; }
  .err { color: #b00020; }
</style>
</head>
<body>
<h1>Đăng nhập (giả lập)</h1>
<p>Chỉ dùng khi phát triển: cấp access token từ mock-identity.</p>
<form id="f">
  <label for="customerId">customerId (UUID, để trống để tạo mới)</label>
  <input type="text" id="customerId" name="customerId" autocomplete="off">
  <label><input type="checkbox" id="phoneVerified" name="phoneVerified" checked> Đã xác minh số điện thoại (phoneVerified)</label>
  <label for="accountCreatedAt">accountCreatedAt (giây từ epoch, tuỳ chọn)</label>
  <input type="text" id="accountCreatedAt" name="accountCreatedAt" inputmode="numeric" autocomplete="off">
  <button type="submit" id="submit">Đăng nhập</button>
  <p id="err" class="err" role="alert"></p>
</form>
<script>
(function () {
  var ret = new URLSearchParams(location.search).get('return') || '';
  var target = null;
  try { var u = new URL(ret); if ((u.protocol === 'http:' || u.protocol === 'https:') && (u.hostname === 'localhost' || u.hostname === '127.0.0.1')) target = u; } catch (e) {}
  var err = document.getElementById('err');
  if (!target) err.textContent = 'Thiếu hoặc sai tham số return (phải là URL http/https trên localhost hoặc 127.0.0.1).';
  document.getElementById('f').addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (!target) return;
    var body = { phoneVerified: document.getElementById('phoneVerified').checked };
    var cid = document.getElementById('customerId').value.trim();
    if (cid) body.customerId = cid;
    var at = document.getElementById('accountCreatedAt').value.trim();
    if (at) body.accountCreatedAt = Number(at);
    fetch('/dev/token', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
      .then(function (r) { if (!r.ok) throw new Error('HTTP ' + r.status); return r.json(); })
      .then(function (j) { target.hash = ''; location.assign(target.toString() + '#token=' + encodeURIComponent(j.accessToken)); })
      .catch(function (e) { err.textContent = 'Không lấy được token: ' + e.message; });
  });
})();
</script>
</body>
</html>
`;

async function run() {
  const raw = process.env.MOCK_IDENTITY_PRIVATE_JWK;
  const app = await buildMockIdentity({
    privateJwk: raw ? (JSON.parse(raw) as JWK) : undefined,
    kid: process.env.MOCK_IDENTITY_KID,
    logger: process.env.LOG_LEVEL ? { level: process.env.LOG_LEVEL } : true,
  });
  await app.listen({ port: Number(process.env.PORT ?? 4010), host: process.env.HOST ?? '127.0.0.1' });
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  run().catch((e) => { console.error(e); process.exit(1); });
}
