# Security / abuse suite (Playwright project `security`)

End-to-end attack tests for the waiting room, the AdmissionGuard and buyer identity, against the whole stack
in containers. Every case has a positive control: the real buyer must still get through.

```sh
pnpm full:up               # compose project dticket-full, profile full (see e2e/chaos/README.md)
pnpm e2e:security          # E2E_SECURITY=1 E2E_COMPOSE_PROJECT=dticket-full playwright test --project security
pnpm e2e:security -g SEC-07 # one case
```

- Opt-in: the `security` project exists only with `E2E_SECURITY=1`; `pnpm e2e` never runs it. It shares the
  stack with the chaos suite: run them one after the other, never together, never with `pnpm dev`.
- Docker commands use `DOCKER_HOST` when set, else OrbStack's socket (`apps/waiting-page/e2e/helpers.ts`).
- Each case ends every live session it opened (afterEach) and opens its own. No case needs `FLUSHALL`: the
  Redis keys a case depends on are deleted by pattern (`wr:main:fl:*` flag index, `identity:otp:*` limits of the
  destinations it uses, `identity:otp:rl:ip1h:*` after every case). Config changes (`holdRate`, a customer's
  `status`, an event's title) are restored in `finally`. `afterAll` removes the side container and runs the
  chaos harness' `restoreStack()` (every service up and answering).
- Invariant of every case (afterEach): no answer the suite received was a 5xx other than 503.
- Test-side secrets: forgeries that need a real key (an admission with the wrong `aud` signed by the queue's
  key, an expired access token signed by the api's key, a ticket HMAC'd with the real ticket key) read the dev
  keys from the stack's `keys` volume (`/keys/.env.local`). OTP limit keys are HMACs of `OTP_PEPPER`, read the
  same way.

## Helpers (`sec.ts`)

`req()` (records every answer), `devToken()` (`/dev/token` with `phoneVerified` / `blocked`), `otpLogin()`
(request → `/dev/otp/last` → verify; returns the `dt_rt`), `openSession()` (ACTIVE session, rate 200, waits
until the guard enforces it), `joined()` / `admit()` / `admitted()` (queue buyers like the waiting page),
`order()` (`POST /v1/me/orders` through the edge), JWT / ticket forging (`tamper`, `flipSig`, `unsigned`,
`hs256`, `signAdmission`, `signAccess`, `signTicket`), `inNetwork()` (busybox `wget` from a container on the
compose network, straight to `queue-http:3000`), `startRealModeQueue()` (a third queue-http on
127.0.0.1:3901 with `STAFF_AUTH_MODE=real`, `TURNSTILE_MODE=real` and Cloudflare's always-fail test secret;
not behind the edge), `runImage()` (`docker run --network none` of a stack image with an env, for boot checks).

## Cases

| ID | Attack | Expected defence | Status |
|---|---|---|---|
| SEC-01 | Forged queue ticket: HMAC flipped, seq / cid / kid altered, garbage, wrong types; a ticket HMAC'd with the real key but a seq never issued | `/redeem` 400 `WR_TICKET_INVALID`; real-key ticket → 409 `WR_TICKET_STALE` with the server's ticket; `/me` ignores it (own entry) or 404 (no entry, nothing restored); forged `existingTicket` does not waive Turnstile; no admission row until the real ticket redeems | pass |
| SEC-02 | B uses A's ticket on `/redeem`, `/join` (`existingTicket`), `/me` (header, cookie), `DELETE /me` | 400 / 403 / 404; A keeps seq and admission; B never sees A's admission | pass |
| SEC-03 | Forged admission: signature flipped; seq / sub / exp altered; own key (real or unknown kid); real key with wrong `aud` / `iss`, no `aud`, no `exp`, future `nbf`, a jti the entry does not hold; `alg: none`; HS256 keyed with the JWKS `x`; expired | 403 `ADMISSION_INVALID` (expired: `ADMISSION_EXPIRED`; none: `ADMISSION_REQUIRED` + `queueUrl`); no budget burned; the real admission → 201 | pass |
| SEC-04 | B uses A's admission (header or `dt_wr` cookie) | 403 `ADMISSION_INVALID`; A's `holdsUsed` stays 0 | pass |
| SEC-05 | Admission / ticket of an ended session (old `ep`), also a fresh real-key admission with the previous `ep` | refused in the next session; by design (spec 06 §4.2) no gating while OFF | pass |
| SEC-06 | Admin revokes a customer who holds a live admission | guard refuses within the 1 s revocation cache (§7.9 step 4, +1 s margin); redeem / join / me → 403 `WR_REVOKED`, also after leave + rejoin; other buyers unaffected | pass |
| SEC-07a | One admission orders twice in < 3 s, then 7 times | 429 `HOLD_BUDGET_EXCEEDED` with `retryAfterMs ≤ 3000`; 7th → 429 (used up); redeem / join again return the same admission, budget not reset | pass |
| SEC-07b | 24 admissions order at once with `holdRate` 3 | 201s ≤ holdRate + refill; others 503 `INVENTORY_BUSY`, `Retry-After: 1`, no budget burned; all get through on retry; ≤ 2 × holdRate in any 1 s window | pass |
| SEC-08 | Join with no / garbage / expired / tampered / foreign-key / `alg: none` / wrong aud or iss / non-customer sub / admission-as-bearer token; `phone_verified=false`; `blocked=true`; real email login; real SMS login of a locked customer | 401 `UNAUTHENTICATED`; 403 `PHONE_NOT_VERIFIED` / `ACCOUNT_BLOCKED`; a session with `requirePhoneVerified=false` admits the unverified buyer, not the blocked one | pass |
| SEC-09 | 12 parallel joins from one customer | 5 × 200 (same seq), 7 × 429 `RATE_LIMITED`; `issued` +1; one PG row; 30 other buyers from the same IP all join (no app-level IP limit, §7.2) | pass |
| SEC-10 | 9 accounts behind one IP (edge, with spoofed `X-Forwarded-For`); 4 accounts on one `X-Device-Hash`; 9 accounts on one IP and 9 on 9 IPs inside the compose network (XFF from a trusted hop) | exactly the 9th+ account per IP gets `IP_FANOUT`, the 4th device account `DEVICE_FANOUT` (score 80, priority); spoofed XFF ignored at the edge; no flag for distinct IPs; flags in PG and the admin API; no revocation, the flagged account still buys | pass |
| SEC-11 | 4 bots on one IP redeem every 25 ms and get called on the same tick; a human waits 2.5 s | `SUPERHUMAN_REDEEM` (latency < 300 ms, ≥ 2 accounts) on bots only; no revocation | pass |
| SEC-12a | 5 wrong OTP codes, then the right one | 4 × 400 `OTP_INVALID` (attemptsLeft 4…1), 429 `OTP_LOCKED`, right code still 429; no session | pass |
| SEC-12b | 3 exhausted challenges on one destination | destination locked 15 min (`retryAfter` 900) for request and verify; other destinations fine | pass |
| SEC-12c | Request flood | 1 / 60 s, 5 / h per destination; 20 / h per IP (429 `RATE_LIMITED` + `retryAfter`) | pass |
| SEC-12d | Account enumeration; SMS pumping | known vs unknown destination (phone and email): same status, headers, length and body (ids / times normalised), also when rate limited; non-+84 numbers → 400, no challenge row | pass |
| SEC-13 | Reuse a rotated refresh token after the 10 s grace; logout; logout-all | whole family revoked (`reuse_detected`), both tokens 401; logout kills the refresh; logout-all kills every family | pass |
| SEC-14 | Login CSRF on `otp/request`, `otp/verify`, `refresh`, `logout`: text/plain, form, multipart, no type; `Sec-Fetch-Site: cross-site`; foreign / `null` / look-alike Origin; a real browser auto-submitting a text/plain form from another site | 415 `UNSUPPORTED_MEDIA_TYPE`, 403 `CROSS_SITE_REQUEST`, no `Set-Cookie`; same-origin JSON passes | pass |
| SEC-15a | `#token=` on a production build of the waiting page (built without `VITE_DEV_TOKEN_FRAGMENT`, served through `page.route`) | token not stored, fragment stripped, tab sent to `/login`; control: the stack's dev build takes it | pass |
| SEC-15b | Boot the api image with `APP_ENV=production` and `IDENTITY_DEV=1`, `OTP_MODE=log` (or unset), `COOKIE_INSECURE=1`, no pepper / key; `NODE_ENV=production` with a dev `APP_ENV`; no `APP_ENV`. Boot the queue image with `NODE_ENV=production` and each adapter on mock, or a short `INTERNAL_TOKEN` | non-zero exit with the specific `invalid configuration` message; controls (dev api env, all-real queue env) pass the config check | pass |
| SEC-16a | Join with no / empty / wrong / non-string Turnstile token (stack: mock verifier, `managed`) | 403 `BOT_CHECK_FAILED`; `pass` → 200; a valid own `existingTicket` re-joins without it (§7.2 step 4) | pass |
| SEC-16b | Session `turnstileMode: strict`: redeem without / with a wrong token | 403 `BOT_CHECK_FAILED`; `pass` → admitted | pass |
| SEC-16c | `TURNSTILE_MODE=real` (side instance, always-fail test secret): join without a token, with the mock's `pass` | 403 `BOT_CHECK_FAILED` (fails closed) | pass |
| SEC-17 | Every admin route without staff auth, with a non-UUID / doubled `X-Dev-Staff`, with a buyer bearer; `STAFF_AUTH_MODE=real` (side instance) even with `X-Dev-Staff`; `/admin` and `/internal` on the public edge | 401 `UNAUTHENTICATED` on all; session unchanged; edge 404; `/internal/redis-events` without token 401/403 | pass |
| SEC-18a | `/login?next=` and `/waiting?return=` with `//evil.com`, `https://evil.com`, backslash, encoded and dot-segment tricks, `javascript:`, userinfo | always this origin, no request to evil.com, no dialog; same-site targets honoured | pass |
| SEC-18b | Event title / summary / description and a waiting-room message with `<script>`, `onerror`, `javascript:` (written straight to PG / via admin) | rendered as text (description sanitised), no handler, no script ran | pass |
| SEC-19a | SQL-ish / oversized / wrong-type OTP destinations, malformed JSON, odd slugs and query strings, SQL-ish admin ids | 4xx (or 200 for a harmless valid email), never 500; table counts unchanged | pass |
| SEC-19b | `X-Device-Hash`: SQL-ish, invalid UTF-8 (FF FE C3 28), lone continuation bytes, 6 KB, blank, JSON; 10 KB | 200, stored literally (latin1-decoded, truncated to 128, blank → NULL), the writer batch with honest buyers lands; 10 KB → nginx 4xx | pass |
| SEC-19c | join / redeem bodies: 2 MB, invalid JSON, two values, XML, array, 5 000-deep nesting, NUL in a string | 4xx, never 500 | pass |
| SEC-19d | NUL / control byte inside an OTP email destination | 400 | pass (was bug SEC-B1: 500) |
| SEC-21 | Buyer edge `:8080` asked for `/v1/admin/*` and `/backoffice/`; backoffice listener `:8081` | 404 on the edge; the listener serves the SPA (strict CSP) and the admin API only | pass |
| SEC-19e | NUL byte in an admin session message (vi, en) | 400 | pass (was bug SEC-B2: 500) |

Bugs and evidence: `.superpowers/sdd/2026-11-18-go-api-web/security-report.md`.

## Not covered here (and why)

- Real Cloudflare Turnstile success path and `TURNSTILE_LOWSCORE`: needs a real site key / widget; the real
  verifier is only shown to fail closed (SEC-16c).
- `NEW_ACCOUNT_BURST`: needs > 20 new accounts in one /24 within 2 min of PREQUEUE; the rule is unit-tested
  (`internal/wr/controller`), and the IP plumbing it shares is covered by SEC-10.
- WAF / Cloud Armor edge rules (spec 06 §8.1): not part of the local stack.
