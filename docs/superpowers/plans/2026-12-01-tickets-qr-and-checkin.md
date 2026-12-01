# Ticket QR, "Vé của tôi" and Check-in Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the MVP (P1) gap after the sale: every ticket carries an Ed25519-signed QR, buyers see their tickets with the QR in "Vé của tôi" (also offline), refunded or cancelled tickets are voided, staff check tickets in at the gate with an offline PWA, and staff export attendees and scans as CSV.

**Architecture:** The `ticketing` service owns all of it (schema `ticketing`). It gains a public HTTP listener (buyer `/v1/me/tickets*`, device `/v1/checkin/*`, staff `/v1/admin/shows/{id}/checkin*` and CSV) behind the gateway; its health listener moves to an internal port. Commerce only adds two fields to its order events (ticket type number per item, refunded item ids). QR encode/sign/verify exists twice, in Go (`internal/tickets/qr`) and TS (`packages/qr`), pinned by one shared test-vector file. The check-in PWA is a new Vite app `apps/checkin` served at `/checkin/` on the buyer edge.

**Tech Stack:** Go (chi, pgx, goose, franz-go via kafkax), Vite + vanilla TS, `qrcode-generator@1.4.4` (render), `jsqr@1.4.0` (decode fallback when `BarcodeDetector` is missing), `@noble/ed25519@2.1.0` (verify fallback when WebCrypto Ed25519 is missing), Playwright.

**Spec:** `docs/superpowers/specs/dticket/03-tickets-checkin.md` (§2–§5, §7–§10). Base phases: `docs/superpowers/specs/2026-11-15-dticket-design.md` §7 (P1).

## Global Constraints

- QR payload exactly spec 03 §3.1: big-endian; `fmt=0x01`, `flags` (bit0 seated), `kid` u16, `ticket_id` 16 B, `show_id` 16 B, `ticket_type_no` u16, `version` u8, `issued_at` u32 unix s, `seat_len` u8 (≤ 24), `seat_label` UTF-8, `sig` 64 B Ed25519 over `"dticket/qr/v1" ‖ bytes-before-sig`; text form `DT1:` + base45 (RFC 9285). No show time, price or name in the QR.
- Signing keys from env only: `TICKET_SIGNING_KEYS` = JSON `[{"kid":1,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":"…","d":"…"}}]`, `TICKET_SIGNING_ACTIVE_KID`. Public keys are upserted into `ticketing.ticket_signing_key(kid smallint PK, public_key bytea, status ACTIVE|RETIRED|REVOKED, activated_at, retired_at, revoked_at)` at start. Dev keys via `pnpm keys:dev` / `cmd/keys`. A ticket is never stored without `qr_payload` once signing is configured; issue fails (job retries) when the key cannot sign.
- Ticket status machine: `VALID → CHECKED_IN`, `VALID → VOID`, `CHECKED_IN → VOID` only for `void_reason = SHOW_CANCELLED` (logged `alert=P1`). Every status change takes `nextval('ticketing.ticket_change_seq')` into `change_seq`. `UNIQUE (order_item_id) WHERE status IN ('VALID','CHECKED_IN')`.
- Void reasons: `REFUND`, `SHOW_CANCELLED`, `ADMIN`. Refund events whose refund kind is `SALE_CANCELLED` map to `SHOW_CANCELLED`; others to `REFUND`.
- Lock order in ticketing: `order_state` (FOR UPDATE) → `ticket` rows ↑ id → `checkin_scan`. `outbox.Add` after the aggregate lock (golden `internal/outbox/addafterlock_test.go` must list every new site).
- Ports: ticketing public HTTP `TICKETING_HTTP_ADDR` `:4024`; health/metrics moves to `TICKETING_INTERNAL_ADDR` `:9124` (same pattern as identity `:9121`, catalog `:9122`, notification `:9125`).
- Gateway (:8080 buyer edge, :4020 dev facade): `^~ /v1/me/tickets` → ticketing, `^~ /v1/checkin/` → ticketing, `/checkin/` → static PWA. Backoffice :8081: `~ ^/v1/admin/shows/[^/]+/(checkin|attendees)` → ticketing, before the `/v1/admin/` catch-all. `/v1/checkin/enroll` rate-limited per IP (nginx `limit_req` 10 r/min burst 5).
- Device auth: `Authorization: Device <token>` (32 random bytes, base64url, stored as SHA-256) plus `X-Device-Sig` = ECDSA P-256 (WebCrypto, non-extractable) over `method ‖ "\n" ‖ path ‖ "\n" ‖ X-Device-Ts ‖ "\n" ‖ hex(sha256(body))`, `X-Device-Ts` within ±5 min. Failure → `401 DEVICE_SIGNATURE_INVALID`; revoked/expired → `401 DEVICE_REVOKED`.
- Device screen results and copy (spec 03 §4.5 order): `VÉ KHÔNG HỢP LỆ` (red; "Không đọc được mã" / "Vé giả hoặc đã bị thay thế" / "Không có trong danh sách" / "Vé đã huỷ"), `SAI SUẤT` (orange), `SAI KHU` (orange; "Vé {hạng} — vui lòng đến {cổng}"), `ĐÃ QUÉT` (red; "lúc hh:mm ở {cổng} (máy {nhãn})"), `OK` (green; hạng vé, khu/ghế). Same-`ticket_id` frames ignored for 3 s. OK closes after 1.5 s, errors wait for a tap.
- Device offline store holds no PII (no names, e-mails, phones). Sync every 5 s when online. Batch upload ≤ 200 scans, idempotent by device-generated UUIDv7 `scan.id`.
- Server conflict rule (spec 03 §4.6): first-scan-wins by `scanned_at`, tie by `scan.id`; losers `server_result=DUPLICATE, conflict=true`; scan accepted on device for a VOID ticket → `server_result=VOID`, listed as anomaly.
- Staff routes use the existing `adapters.StaffAuth` (dev `X-Dev-Staff`); real staff auth stays out of scope (spec 04).
- Vietnamese UI copy, buyer page title "Vé của tôi". Commits `GO-API-96…` in task order, each ending with the Co-Authored-By line. Never commit `go.work.sum`, `.idea/`, `.claude/`, `docs/superpowers/production-100k.html`.
- Out of scope (deferred, recorded): ticket PDF (§2.4), shift PIN (§4.2 step 4), SSE + Redis counters (§5: polling `stats` every 5 s instead), re-entry and phone lookup (P2), transfers, dynamic QR, Wallet (P3), key rotation job `tickets.reissue-by-kid` (only `RETIRED` verify is built).

## Review Focus

1. A refund or show cancellation that lands after devices bootstrapped: the VOID reaches an online device within one sync (≤ 5 s + request) and the device then says "Vé đã huỷ". (Task 6 test `TestSyncReturnsVoidAfterSince`, Task 8 e2e.)
2. Two offline devices admit the same ticket and upload in reverse time order: earliest `scanned_at` wins, the other is `DUPLICATE, conflict=true`, the dashboard lists it. (Task 6 `TestFirstScanWinsOutOfOrder`.)
3. Old tickets issued before this plan (no QR, no type number) still work: they get a QR by the backfill job and appear in "Vé của tôi" and in bootstrap. (Task 2 `TestBackfillSignsLegacyTickets`.)
4. A QR signed by another key, a QR with one flipped bit, a QR of another show, and random text: each gives the right red/orange result and never crashes the scanner. (Task 1 vectors, Task 8 unit tests.)
5. Buyer opens "Vé của tôi" without network at the venue after one online visit: tickets and QR still show, marked with the last sync time. (Task 4 e2e `my tickets offline`.)

---

### Task 1: QR format, keys, shared vectors

**Files:**
- Create: `backend/internal/tickets/qr/{qr.go,base45.go,keys.go,qr_test.go}`, `backend/internal/tickets/qr/testdata/vectors.json`, `packages/qr/{package.json,src/index.ts,src/base45.ts,test/qr.test.ts,tsconfig.json}`
- Modify: `backend/cmd/keys/main.go`, `tools/dev/keys-dev.ts` (emit `TICKET_SIGNING_KEYS`, `TICKET_SIGNING_ACTIVE_KID=1`), `.env.example`

**Interfaces:**
- Produces (Go): `type Payload struct{ Kid uint16; TicketID, ShowID uuid.UUID; TypeNo uint16; Version uint8; IssuedAt time.Time; Seat string }`; `func Sign(p Payload, key ed25519.PrivateKey) (string, error)` (returns `DT1:…`); `func Parse(s string) (Payload, []byte /*signed*/, []byte /*sig*/, error)` with `ErrMalformed`; `func Verify(s string, keys map[uint16]ed25519.PublicKey) (Payload, error)` with `ErrBadSignature`, `ErrUnknownKid`; `type Signer struct` from `LoadSigner(env func(string) string) (*Signer, error)` with `Sign(Payload) (string, error)`, `ActiveKid() uint16`, `PublicKeys() map[uint16]ed25519.PublicKey`.
- Produces (TS, `@dticket/qr`): `parse(text): {ok:true, payload, signed, sig} | {ok:false, code:'MALFORMED'}`, `verify(text, keys: Map<number, Uint8Array>): Promise<VerifyResult>` with codes `OK | MALFORMED | BAD_SIGNATURE | UNKNOWN_KID`; `encodeBase45`, `decodeBase45`.

- [ ] **Step 1:** Write `TestVectors` (Go) reading `testdata/vectors.json` (fixed seed key, GA ticket, seat `A-12`, seat 24 bytes, seat with multi-byte UTF-8): `Sign` output equals the stored `text`; `Verify` returns the payload. Write `TestTamper`: flipping any one bit of the decoded bytes (loop all positions) or using prefix `DT2:` → error, never panic. `TestMalformed`: `fmt=0x02`, `seat_len` > remaining, bad base45, empty → `ErrMalformed`.
- [ ] **Step 2:** Run `cd backend && go test ./internal/tickets/qr/` — FAIL (package missing).
- [ ] **Step 3:** Implement per Global Constraints; base45 per RFC 9285 (alphabet `0-9A-Z $%*+-./:`). Generate `vectors.json` with a `-update` flag on the test.
- [ ] **Step 4:** Write `packages/qr/test/qr.test.ts` (vitest) running the same `vectors.json` (import by relative path `../../../backend/internal/tickets/qr/testdata/vectors.json`): parse + verify OK for each, bit flip → `BAD_SIGNATURE`, `DT2:` → `MALFORMED`. Verify uses WebCrypto `Ed25519` when `crypto.subtle.importKey('raw', …, {name:'Ed25519'})` works, else `@noble/ed25519`.
- [ ] **Step 5:** Run `go test ./internal/tickets/qr/` and `pnpm --filter @dticket/qr test` — PASS. `pnpm keys:dev` writes both new env lines.
- [ ] **Step 6:** Commit `GO-API-96 feat(tickets): signed QR format (Go + TS) with shared vectors`.

### Task 2: Ticket model, QR on issue, void on refund

**Files:**
- Create: `backend/migrations/ticketing/00004_ticket_model.sql`, `backend/internal/tickets/{void.go,backfill.go,signingkeys.go}`, tests `void_int_test.go`, `backfill_int_test.go`
- Modify: `proto/dticket/events/v1/order.proto` (`OrderSnapshotItem.ticket_type_no` int32 = next free number; `OrderRefunded.order_item_ids` repeated string, `OrderRefunded.refund_kind` string), `backend/internal/payments/order_paid.go` (`readSnapshot` selects `ticket_type.seq_no`), `backend/internal/payments/refund.go` (`refundOrder` fills item ids and kind), `backend/internal/tickets/{issue.go,snapshot.go,consumer.go}`, `backend/cmd/ticketing/main.go` (load signer, upsert public keys, register `tickets.sign_missing`), `backend/internal/outbox/addafterlock_test.go`, `backend/internal/platform/outboxrelay/routes.go` (`ticket.voided` → `dticket.ticketing.ticket.v1`), `proto/dticket/events/v1/ticketing.proto` (`TicketVoided{ticket_id, order_id, order_item_id, show_id, reason}`)

**Interfaces:**
- Consumes: Task 1 `qr.Signer`, `qr.Payload`.
- Produces: `ticketing.ticket` columns `status text NOT NULL DEFAULT 'VALID' CHECK (status IN ('VALID','CHECKED_IN','VOID'))`, `version smallint NOT NULL DEFAULT 1`, `owner_customer_id uuid`, `ticket_type_id uuid`, `ticket_type_no smallint`, `ticket_type_name text`, `show_seat_id uuid`, `seat_label text`, `zone_code text`, `signing_kid smallint`, `qr_payload text`, `issued_at timestamptz NOT NULL DEFAULT now()`, `checked_in_at timestamptz`, `first_scan_id uuid`, `voided_at timestamptz`, `void_reason text`, `change_seq bigint NOT NULL DEFAULT nextval('ticketing.ticket_change_seq')`; indexes `(show_id, change_seq)`, `(owner_customer_id, show_id)`; the old `UNIQUE(order_item_id)` replaced by the partial unique. Go: `func VoidOrderTickets(ctx, tx pgx.Tx, orderID uuid.UUID, itemIDs []uuid.UUID /*nil = all*/, reason string) (int, error)`; job `tickets.sign_missing` (periodic 60 s, leased) signs `qr_payload IS NULL` tickets in batches of 500.

- [ ] **Step 1:** Tests (int):
  - `TestIssueWritesSignedQR`: paid order with a GA item and a seated item → each ticket has `qr_payload` that `qr.Verify` accepts with the started signer's keys; payload ShowID/TypeNo/Seat match the snapshot; `status=VALID`, `owner_customer_id` = snapshot customer.
  - `TestRefundVoidsTickets`: `order.refunded` with kind `SALE_CANCELLED` and both item ids → both tickets `VOID`, `void_reason=SHOW_CANCELLED`, `change_seq` increased, one `ticket.voided` outbox row each; kind `CUSTOMER` → `REFUND`; redelivery → no new rows.
  - `TestPartialRefundVoidsOnlyItsItems`: `order.partially_refunded` with one item id → only that ticket VOID.
  - `TestRefundVoidsCheckedInOnlyForShowCancel`: CHECKED_IN ticket + `SALE_CANCELLED` → VOID with P1 log; + `CUSTOMER` → stays CHECKED_IN, P1 log "refund of a checked-in ticket".
  - `TestRefundBeforeIssueStillNoTickets` (existing behaviour kept).
  - `TestBackfillSignsLegacyTickets`: insert a ticket row without QR/type number (as before this task) → `sign_missing` run fills `qr_payload`, `ticket_type_no` (from the stored `order_snapshot` item, `0` when the snapshot lacks it), `owner_customer_id`, seat/zone/type name.
- [ ] **Step 2:** Run `cd backend && go test -tags int ./internal/tickets/ ./internal/payments/` — FAIL.
- [ ] **Step 3:** Migration 00004 (sequence, columns, backfill of display columns from `order_snapshot.payload` in SQL, partial unique; Down reverses). Snapshot consumer path: `applyState` for REFUNDED/PARTIALLY_REFUNDED also calls `VoidOrderTickets` in the same tx after `order_state` lock (item ids from the event; empty list on `order.refunded` = all items). Issue signs inside the tx; signer missing → job error (retry), never an unsigned ticket.
- [ ] **Step 4:** Run the tests — PASS. Run `make proto-check` and `go test ./internal/outbox/` — PASS.
- [ ] **Step 5:** Commit `GO-API-97 feat(tickets): QR on every ticket, void on refund and show cancel`.

### Task 3: Ticketing public HTTP — "Vé của tôi" API and gateway

**Files:**
- Create: `backend/internal/tickets/http/{router.go,me.go,me_int_test.go}`
- Modify: `backend/cmd/ticketing/main.go` (public listener `:4024` with buyer auth `api.NewRemoteBuyerAuth`, internal `:9124`), `backend/cmd/routes/main.go` (ticketing router), `tools/gateway/routes.test.mjs` (service set + :80 table), `infra/compose/nginx.conf`, `infra/local/nginx.conf`, `tools/loadtest/wr/nginx.bench.conf`, `docker-compose.yml` (ticketing env, health port), `deploy/k8s/base/ticketing/{deployment.yaml,service.yaml,configmap.yaml}`, `tools/k8s/manifests.test.mjs`

**Interfaces:**
- Produces: `GET /v1/me/tickets?upcoming=true|false` (default true: shows whose start is after now − 6 h) → `{shows:[{showId, eventId, eventTitle, showName, startsAt, venueName, venueAddress, tickets:[{id, code, status, ticketTypeName, seatLabel, zoneCode, qr, checkedInAt, voidReason}]}]}` sorted by `startsAt` asc (past: desc); VOID tickets included with `qr` omitted. `GET /v1/me/tickets/{id}` → one ticket with its show fields; another customer's id → `404 TICKET_NOT_FOUND`. `func NewRouter(pool *pgxpool.Pool, auth *api.BuyerAuth, log *slog.Logger) chi.Router` (later tasks mount device and staff routes on it).

- [ ] **Step 1:** Tests: list for owner returns grouped shows with `qr` that verifies; other customer sees nothing; VOID ticket has no `qr` and `status=VOID`; no token → 401; `upcoming=false` includes past shows.
- [ ] **Step 2:** Run `go test -tags int ./internal/tickets/http/` — FAIL.
- [ ] **Step 3:** Implement (display fields from `ticketing.order_snapshot` payload by `order_id`). Gateway per Global Constraints; `node --test tools/gateway/routes.test.mjs` adds `ticketing`.
- [ ] **Step 4:** Run the tests, `node --test tools/gateway/routes.test.mjs`, `pnpm k8s:validate`, `nginx -t` on all three confs (nginx:1.27-alpine) — PASS.
- [ ] **Step 5:** Commit `GO-API-98 feat(tickets): GET /v1/me/tickets behind the gateway`.

### Task 4: Web page "Vé của tôi" and ticket e-mail link

**Files:**
- Create: `apps/web/tickets.html`, `apps/web/src/tickets-page.ts`, `apps/web/src/tickets-sw.ts` (service worker, scope `/tickets`), `apps/web/test/tickets-page.test.ts`, `e2e/web/my-tickets.spec.ts`
- Modify: `apps/web/vite.config.ts` (input `tickets`, SW build), `apps/web/src/nav.ts` (link "Vé của tôi"), `apps/web/src/i18n.ts`, `apps/web/src/payment-result.ts` (button "Xem vé"), nginx confs (`location = /tickets`, SW file no-cache), `backend/internal/mail/templates/ticket.{html,txt}.tmpl` + `render.go` (link `{WEB_BASE_URL}/tickets`, keep codes), `apps/web/package.json` (`qrcode-generator@1.4.4`)

**Interfaces:**
- Consumes: Task 3 API.
- Produces: page `/tickets`; localStorage key `dt_my_tickets_v1` = last response + `savedAt` (wrapped in try/catch).

- [ ] **Step 1:** Unit tests: render groups by show with date/time in `Asia/Ho_Chi_Minh`; QR element rendered in alphanumeric mode for `qr`; VOID shows "Vé đã huỷ" and no QR; CHECKED_IN shows "Đã vào cổng lúc hh:mm"; cached render shows "Cập nhật lúc hh:mm" banner when fetch fails. E2E `my-tickets.spec.ts`: buy (mock pay) → `/tickets` shows the ticket, the rendered QR decodes (jsqr in the test) to a string `@dticket/qr` verifies with the dev public key; `context.setOffline(true)` + reload → still shows; staff cancels the show → after refund the ticket shows "Vé đã huỷ". Mail render test: html and text contain the `/tickets` link.
- [ ] **Step 2:** Run `pnpm --filter web test` and `pnpm e2e -g "my tickets"` — FAIL.
- [ ] **Step 3:** Implement; "Phóng to QR" button opens a full-screen white QR; page asks for a bright screen with a hint line.
- [ ] **Step 4:** Run the tests and `cd backend && go test ./internal/mail/` — PASS.
- [ ] **Step 5:** Commit `GO-API-99 feat(web): Vé của tôi with QR, offline cache, link from e-mail`.

### Task 5: Check-in setup — gates, devices, enroll, device auth

**Files:**
- Create: `backend/migrations/ticketing/00005_checkin.sql`, `backend/internal/checkin/{gates.go,devices.go,deviceauth.go,admin_routes.go,device_routes.go,*_int_test.go,deviceauth_test.go}`
- Modify: `backend/internal/tickets/http/router.go` (mount), `backend/cmd/ticketing/main.go` (StaffAuth via `STAFF_AUTH_MODE`), nginx confs (`/v1/checkin/`, :8081 regex, `limit_req` on enroll), `tools/gateway/routes.test.mjs`

**Interfaces:**
- Produces tables: `checkin_gate(id, show_id, name, allowed_ticket_type_ids uuid[] NOT NULL DEFAULT '{}', allowed_zone_codes text[] NOT NULL DEFAULT '{}', created_at)`, `checkin_device(id, label, show_id, gate_id, status PENDING|ACTIVE|REVOKED|EXPIRED, enroll_code_hash, enroll_expires_at, token_hash, device_public_key jsonb, expires_at, enrolled_by, enrolled_at, revoked_by, revoked_at, revoked_reason, last_seen_at, last_sync_seq, pending_scan_count, app_version, user_agent, battery_level)`.
- Staff: `GET/POST /v1/admin/shows/{id}/checkin/gates`, `PATCH/DELETE …/gates/{gateId}`; `POST /v1/admin/shows/{id}/checkin/devices {label, gateId}` → `{deviceId, enrollCode, expiresAt}` (8 chars Crockford, 15 min, stored hashed); `GET …/checkin/devices`; `PATCH /v1/admin/checkin/devices/{id} {gateId?, label?}`; `POST /v1/admin/checkin/devices/{id}/revoke {reason}`. Show id validated against `order_snapshot`/ticket rows? No: staff passes any show id; gates of a show with no tickets are allowed.
- Device: `POST /v1/checkin/enroll {enrollCode, publicKey (JWK P-256), appVersion}` → `{deviceToken, device:{id,label}, show:{id}, gate:{id,name,allowedTicketTypeIds,allowedZoneCodes}, serverTime}`; reuse of a used/expired code → `409 ENROLL_CODE_INVALID`. `func (a *DeviceAuth) Middleware(next http.Handler) http.Handler` puts `checkin.Device` in ctx; `expires_at` default = latest ticket show start + 18 h, else now + 24 h.

- [ ] **Step 1:** Tests: enroll happy path; code reused → 409; expired → 409; signed request OK; same token without signature / wrong key / ts skew 6 min → `401 DEVICE_SIGNATURE_INVALID`; revoked → `401 DEVICE_REVOKED`; gate CRUD; non-staff → 401.
- [ ] **Step 2:** Run `go test -tags int ./internal/checkin/` — FAIL.
- [ ] **Step 3:** Implement (ECDSA P-256 verify with `crypto/ecdsa`, signature as raw r‖s 64 bytes from WebCrypto, base64url).
- [ ] **Step 4:** Tests + routes test — PASS.
- [ ] **Step 5:** Commit `GO-API-100 feat(checkin): gates, device enroll and signed device requests`.

### Task 6: Check-in sync, scans, conflicts, stats and CSV

**Files:**
- Create: `backend/migrations/ticketing/00006_checkin_scan.sql`, `backend/internal/checkin/{sync.go,scans.go,stats.go,csv.go,*_int_test.go}`
- Modify: `backend/internal/checkin/{device_routes.go,admin_routes.go}`, `backend/internal/outbox/addafterlock_test.go`, `backend/internal/platform/outboxrelay/routes.go` (`ticket.checked_in`, `checkin.duplicate_detected` → ticket topic)

**Interfaces:**
- Produces: `checkin_scan(id uuid PK /*device*/, show_id, gate_id, device_id, operator_label, ticket_id, ticket_version, raw_hash, method QR|MANUAL_CODE, direction IN, device_result, server_result, scanned_at, clock_offset_ms, was_offline, received_at, conflict bool)`; quarantine table `checkin_scan_rejected(id, device_id, body jsonb, reason, received_at)`.
- Device: `GET /v1/checkin/bootstrap` → `{show:{id}, gate, gates:[…], keys:[{kid, publicKey, status}], tickets:[{id, code, status, version, ticketTypeId, ticketTypeNo, ticketTypeName, zoneCode, seatLabel, checkedInAt, checkedInGateName, checkedInDeviceLabel}], syncSeq, serverTime}` gzip; `GET /v1/checkin/sync?since=` → same ticket shape for `change_seq > since` + `gate`, `keys`, `deviceRevoked`, `syncSeq`, `serverTime`; `POST /v1/checkin/scans {scans:[…≤200]}` → `{results:[{id, serverResult, conflict}]}`; `GET /v1/checkin/tickets/{id}`; `GET /v1/checkin/lookup?code=`; `POST /v1/checkin/heartbeat {battery, pendingScans, appVersion}`.
- Staff: `GET /v1/admin/shows/{id}/checkin/stats` → `{valid, checkedIn, byGate:[…], byTicketType:[…], scansPerMinute15:[…], errors:{…}, devices:[{id,label,gate,lastSeenAt,pendingScans,battery,appVersion,online}]}`; `GET …/checkin/anomalies`; `GET …/checkin/scans.csv`; `GET /v1/admin/shows/{id}/attendees.csv` (columns: `ticket_code, order_code, ticket_type, zone, seat, status, checked_in_at, buyer_email`; UTF-8 BOM; `Content-Disposition: attachment`).

- [ ] **Step 1:** Tests: `TestBootstrapHasAllTicketsAndKeys` (VALID, CHECKED_IN, VOID present; no e-mail/name fields); `TestSyncReturnsVoidAfterSince`; `TestScanChecksInOnce` (OK → CHECKED_IN, `ticket.checked_in` outbox); `TestUploadIdempotent` (same batch twice → one row each); `TestFirstScanWinsOutOfOrder` (later upload with earlier `scanned_at` takes `checked_in_at`/`first_scan_id`, the other `DUPLICATE, conflict=true`, one `checkin.duplicate_detected`); tie on `scanned_at` → lower `scan.id` wins; `TestScanOfVoidTicketIsAnomaly`; `TestRevokedDeviceScansQuarantined` (401 and a `checkin_scan_rejected` row); `TestAttendeesCSV` (header, BOM, VOID rows included with status, CSV injection guard: cells starting with `= + - @` prefixed by `'`); stats counts match.
- [ ] **Step 2:** Run `go test -tags int ./internal/checkin/` — FAIL.
- [ ] **Step 3:** Implement; scan processing per Global Constraints in one tx per scan (lock ticket FOR UPDATE).
- [ ] **Step 4:** Tests + `go test ./internal/outbox/` — PASS.
- [ ] **Step 5:** Commit `GO-API-101 feat(checkin): bootstrap, delta sync, scans with first-scan-wins, stats and CSV`.

### Task 7: Admin tab "Soát vé"

**Files:**
- Create: `apps/admin/src/checkin.ts`, `apps/admin/test/checkin.test.ts`, `e2e/admin/checkin.spec.ts`
- Modify: `apps/admin/src/readiness.ts` (`EventTab` adds `checkin`), `apps/admin/src/main.ts` (`EVENT_TABS` entry `['checkin','Soát vé']`, switch case), `apps/admin/package.json` (`qrcode-generator@1.4.4`)

**Interfaces:**
- Consumes: Task 5/6 staff APIs. Produces `checkinTab(api, ev, hooks): {el, stop}` (same shape as `waitingRoomTab`).

- [ ] **Step 1:** Tests: per show — gates list/add/edit (ticket types and zones as checkboxes), "Thêm thiết bị" shows the enroll code and its QR (content `DTENROLL:{code}`) with a 15-minute countdown, devices table with online dot (last seen < 30 s), revoke with in-page confirm "Thu hồi thiết bị {nhãn}? Máy sẽ không quét được nữa."; stats polled every 5 s (stops on `stop()`), anomalies list; buttons "Tải danh sách khách (CSV)" and "Tải lịch sử quét (CSV)" fetch with the staff header and save via Blob. E2E: create gate + device, see code, CSV downloads with header row.
- [ ] **Step 2:** Run `pnpm --filter admin test` — FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Tests + `pnpm e2e -g "admin checkin"` — PASS.
- [ ] **Step 5:** Commit `GO-API-102 feat(admin): Soát vé tab — gates, devices, live numbers, CSV`.

### Task 8: Check-in PWA

**Files:**
- Create: `apps/checkin/{package.json,vite.config.ts,index.html,manifest.webmanifest,src/{main.ts,api.ts,store.ts,scan.ts,camera.ts,decode.worker.ts,ui.ts,sw.ts},test/*.test.ts}`, `e2e/checkin/checkin.spec.ts`
- Modify: `docker-compose.yml` / web image build (serve `apps/checkin/dist` at `/checkin/`), nginx confs (`location /checkin/`), `playwright.config.ts` (project `checkin`), root `package.json` scripts

**Interfaces:**
- Consumes: Task 1 `@dticket/qr`, Task 5/6 device APIs.
- Produces: `scan.ts` `decide(text, ctx): Result` (pure, ordered checks of Global Constraints); IndexedDB stores `meta`, `keys`, `tickets`, `scans_outbox`, `scans_local`; `window.__dtScan(text)` test hook only when `import.meta.env.MODE !== 'production'`.

- [ ] **Step 1:** Unit tests for `decide`: each result (malformed, bad signature, unknown kid, revoked kid, wrong show, unknown ticket → online lookup then invalid, VOID, stale version, wrong zone/type at gate, already scanned with time/gate/label, OK); debounce 3 s; manual code entry normalises `O→0`, `I/L→1` and finds the ticket offline with a second confirm. E2E (`checkin` project, `window.__dtScan`): enroll from the admin code; bootstrap; scan a bought ticket → OK; scan again → ĐÃ QUÉT; `context.setOffline(true)`, scan 20 tickets of the show → all OK queued; back online → 20 scans on the server (stats endpoint), in order; a ticket voided while the device is online shows "Vé đã huỷ" after the next sync; a second device scanning an already-checked-in ticket offline → after upload the anomaly list shows it.
- [ ] **Step 2:** Run `pnpm --filter checkin test` — FAIL.
- [ ] **Step 3:** Implement: camera with `getUserMedia({video:{facingMode:'environment', width:1280, height:720}})`, decode in a Worker (`BarcodeDetector` else `jsqr`), centre crop 60 %, torch toggle when supported, Wake Lock, camera off after 60 s idle; ECDSA key via WebCrypto non-extractable stored in IndexedDB; sync loop 5 s; status bar "Đồng bộ lúc hh:mm:ss" orange > 2 min, red > 10 min; clock offset from `serverTime`; `navigator.storage.persist()`; service worker precaches the app shell.
- [ ] **Step 4:** Tests + `pnpm e2e --project checkin` — PASS.
- [ ] **Step 5:** Commit `GO-API-103 feat(checkin): offline check-in PWA`.

### Task 9: Docs, runbook, ship gate

**Files:** `docs/system/{architecture,modules,flows,data-model,operations,testing}.md`, `docs/superpowers/specs/dticket/03-tickets-checkin.md` (mark what the Go build does, deferred items), `ops/runbooks/gate-day.md` (bootstrap 60 min before doors, spare device per gate, revoke a lost device, offline window), the two artifacts (controller).

- [ ] **Step 1:** Write the docs; link check over `docs/system` (0 broken).
- [ ] **Step 2:** Full ship gate: `make test-int`, `make lint`, `pnpm test`, `pnpm test:invariants`, `pnpm e2e`, `pnpm e2e:checkout`, `pnpm e2e:security`, `node --test tools/gateway/routes.test.mjs`, `pnpm k8s:validate`; reset demo data (`pnpm full:down -v && pnpm full:up && pnpm dev:seed-seated`).
- [ ] **Step 3:** Commit `GO-API-104 docs: tickets QR, Vé của tôi, check-in`.
