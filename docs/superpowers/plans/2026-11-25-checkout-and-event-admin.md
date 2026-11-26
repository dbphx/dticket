# Checkout (no oversell, seat contention, payment, cancel) + event admin (slug, cover) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace the `internal/orders` stub with the real ticket-selling flow of spec 07 (holds that cannot oversell, seat contention resolved with `SKIP LOCKED`, payments with exactly-once `Apply`, customer cancel, expiry, late/duplicate-payment auto refund), and let staff change an event's slug (with 301 from old slugs) and its cover/thumbnail from the backoffice.

**Architecture:** Postgres is the only inventory referee (spec 07 D1–D3). `orders` opens one `pgx.Tx` and calls `catalog.LockForSale` → `inventory` → `jobs.Enqueue` → `outbox.Add` → `idempotency.Complete` in that tx, in the global lock order of 07 §5. Payment results from IPN / return / query worker / reconciliation all go through `payments.Apply`. Background work is a Postgres `job` table polled with `FOR UPDATE SKIP LOCKED` by every api instance.

**Tech Stack:** Go 1.x, chi, pgx/v5, goose migrations, testcontainers (`make test-int`), TypeScript + Vite for `apps/web` and `apps/admin`, Playwright e2e.

**Spec:** `docs/superpowers/specs/dticket/07-checkout-go.md` (primary). It points into `01-catalog-inventory.md` §1.5, §1.6, §2.3, §3.1–§3.8, §8.3 and `02-orders-payments.md` §1, §2, §3, §4, §6.3, §8, §9. **Read 07 in full and the referenced sections before your task.** SQL in those sections is taken verbatim unless this plan says otherwise.

## Global Constraints

- Task ids in commits: spec 07 §9 numbered these GO-API-17…23, but git already used 17–19 for backoffice. This plan uses **GO-API-20 … GO-API-31** (one per task below). Commit format `GO-API-NN type(scope): description`, ending with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Lock order, every path (07 §5): `event → show → orders → payment_attempt → customer_show_quota → hold → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id) → refund`.
- Hot-path tx starts with `SET LOCAL lock_timeout = '2s'; SET LOCAL statement_timeout = '5s'`; `55P03`/`57014` → `503 INVENTORY_BUSY` + `Retry-After: 1`. `23514` on an inventory CHECK → `409 SOLD_OUT`, log ERROR and increment `inventory_check_violation_total`.
- `READ COMMITTED` only, never SERIALIZABLE. `txRetry` retries only `40P01`, `55P03`, max 2 retries.
- Deterministic ids (07 D5): `orderId = UUIDv5(nsOrder, customerId + "|" + key)`, `attemptId = UUIDv5(nsAttempt, orderId + "|" + key)`; `provider_ref = base32(attemptId bytes)[:20]` (std base32, no padding, upper case). Namespaces are fixed constants in `internal/orders/ids.go` (generate once, never change).
- Money is `int64` VND in Go, a JSON **string** of digits on the wire (`Money`, 01 §3.2).
- Error codes exactly as 01 §5.4 / 02 §9.4 / 07 §3.1. JSON error shape is `api.RenderError`.
- Idempotency-Key: ≤ 64 chars, `platform.PlainText`; missing → `400 IDEMPOTENCY_KEY_REQUIRED`.
- Promotions are **out of scope**: call sites are no-ops (07 §9 last line). Ticket issuance (spec 03) is out of scope: orders stop at `PAID` (no `FULFILLED`), I5 is skipped.
- All free text from admins goes through `platform.ValidText`/`PlainText` (existing `catalogadmin` `in` helpers).
- Every new route on the buyer edge must be reachable through the edge config (`infra/` nginx); admin routes stay on the loopback backoffice listener (commit 812f46d).

## Review Focus

1. **Two concurrent payment results for one order (IPN + query worker + return URL at once)** — exactly one `order.paid`, one `ConvertHoldToSold`; owned by Task 8, test `TestApplyStorm`.
2. **Customer cancels while the IPN success is in flight** — order ends `CANCELLED`, refund `LATE_PAYMENT` row exists (never "money without ticket", M3 = 0); owned by Task 8, test `TestCancelThenSuccessRefunds`.
3. **Seat ids from another show** — `422 INVALID_SEAT_SELECTION`, nothing held; duplicates in the request are deduped (01 §3.4); owned by Task 4, test `TestCreateHoldSeatsWrongShow` / dedupe in `TestCreateHoldSeatsDedupe`.
4. **Old slug after a rename, and a new event taking a slug that is in history** — old slug answers `301` with `Location: /v1/events/{new}`; creating/renaming to a slug in `event_slug_history` of another event → `409 SLUG_TAKEN`; owned by Task 10, test `TestSlugRenameRedirect`.
5. **Cover upload that is not an image (polyglot, SVG, > 5 MB, wrong Content-Type)** — `415`/`413`/`422 MEDIA_INVALID`, nothing stored; owned by Task 10, test `TestMediaUploadRejects`.

---

## File Structure

```
backend/migrations/00005_checkout.sql          hold, hold_line, customer_show_quota, ticket_type_bucket, venue_section, seat, show_seat,
                                               orders, order_item, order_status_history, payment_attempt, payment_callback_log,
                                               payment_incident, refund, idempotency_key, job
backend/migrations/00007_media_slug.sql        media_asset, event.cover_media_id, event_slug_history
backend/internal/pgerr/pgerr.go                Code(err), Constraint(err), IsUnique(err, name), TxRetry
backend/internal/jobs/                         jobs.go (Enqueue, Runner), jobs_int_test.go
backend/internal/outbox/outbox.go              Add(ctx, tx, aggregate, type, payload)
backend/internal/inventory/                    hold.go (CreateHold), release.go (Release/Convert/Reacquire/ReleaseSold),
                                               bucket.go, best.go (best available), invariants.go (I1–I4, I6), *_int_test.go
backend/internal/idempotency/                  idempotency.go (Begin/Complete/Release + middleware), *_int_test.go
backend/internal/orders/                       ids.go, pricing.go(+_test), state.go, repo.go, handler.go, expire.go, *_int_test.go
backend/internal/payments/                     provider.go, mock.go, vnpay.go, momo.go, apply.go, handler.go (create attempt, IPN, return),
                                               query.go (worker), refund.go (worker), reconcile.go, *_test.go, *_int_test.go
backend/migrations/00006_seatmap.sql           seat map columns (viewBox, section code/geometry, seat x/y)
backend/internal/catalogadmin/seatmap.go       seatmap/v1 JSON parse/validate; seats.go import/export, materialize, assign
backend/internal/catalogadmin/capacity.go      bucket-aware capacity change (07 §5.2) replacing CAPACITY_CHANGE_NEEDS_BUCKETS
backend/internal/media/                        store.go (S3/MinIO), media.go (presign/complete/status), process.go (job: validate, re-encode, variants)
infra/cdn/nginx.conf, infra/minio/init.sh     fake CDN in front of MinIO; bucket + policy + ILM
backend/internal/catalog/                      repo.go/handler.go: coverUrl, seats endpoint, slug history 301
backend/cmd/api/main.go                        wiring + worker start
apps/web/src/checkout.ts, seatmap.ts, payment-result.ts, checkout.html, payment-result.html
apps/admin/src/main.ts (+ media.ts, seats.ts)
e2e/…                                          checkout e2e, chaos CH-16..18
```

---

### Task 1 (GO-API-20): Checkout schema migration + pg error helpers

**Files:**
- Create: `backend/migrations/00005_checkout.sql`, `backend/internal/pgerr/pgerr.go`, `backend/internal/pgerr/pgerr_int_test.go`
- Modify: `backend/migrations/migrate_int_test.go`

**Schema decisions** (everything else verbatim from the spec section named):
- `hold`, `hold_line`, `customer_show_quota`: 01 §3.1. Add `hold.id uuid PRIMARY KEY` (the spec snippet omits it), `customer_show_quota.updated_at`.
- `ticket_type_bucket`: 01 §3.8, with `CONSTRAINT ticket_type_bucket_no_oversell CHECK (held_count >= 0 AND sold_count >= 0 AND held_count + sold_count <= capacity)`, PK `(ticket_type_id, bucket_no)`.
- Seats: `venue_section(id, venue_id, name, sort_order, priority)`, `seat(id, venue_id, section_id, row_label, seat_number, row_order, pos_in_row, attributes jsonb default '{}', is_deleted bool default false)` — minimal 01 §1.1 (no geometry). `show_seat` exactly 01 §2.3 plus `id uuid PRIMARY KEY`, `updated_at`, FK `hold_id → hold(id)`. Add `show.has_seating bool NOT NULL DEFAULT false`, `show.seats_materialized_at timestamptz`.
- `orders`, `order_item`, `order_status_history`, `payment_attempt`, `payment_callback_log`, `payment_incident`, `refund`, `idempotency_key`: 02 §1.1–§1.9, §1.11; drop promotion FKs/columns that reference tables not created (keep `discount_total` default 0). Must include `payment_attempt UNIQUE (provider, provider_ref)`, `refund UNIQUE (payment_attempt_id, kind)` (partial: `WHERE kind IN ('LATE_PAYMENT','DUPLICATE_PAYMENT','SALE_CANCELLED')`), `hold.order_id UNIQUE`, `orders.hold_id UNIQUE`, `orders.paid_attempt_id`.
- `job`: 07 §4.4 verbatim.
- No `uuidv7()` SQL function: Go generates ids.

**Interfaces — Produces:**
- `pgerr.Code(err error) string` (SQLSTATE or ""), `pgerr.Constraint(err error) string`, `pgerr.Is(err error, code, constraint string) bool` (constraint "" = any).
- `pgerr.TxRetry[T any](ctx context.Context, pool *pgxpool.Pool, hot bool, fn func(pgx.Tx) (T, error)) (T, error)` — BEGIN; if `hot` set the two `SET LOCAL` timeouts; retry `40P01`/`55P03` up to 2 times; rollback on error.

- [ ] **Step 1:** Extend `migrate_int_test.go`: `TestCheckoutSchema` applies migrations and asserts (a) inserting `ticket_type_bucket` with `held_count + sold_count > capacity` fails with constraint `ticket_type_bucket_no_oversell`; (b) a second `ACTIVE` hold for the same `(show_id, customer_id)` fails on `hold_one_active_per_customer_show`; (c) `show_seat` with `status='sold'` and `order_id IS NULL` fails a CHECK; (d) duplicate `(provider, provider_ref)` in `payment_attempt` fails.
- [ ] **Step 2:** `TestTxRetry` in `pgerr_int_test.go`: fn returning a `*pgconn.PgError{Code:"40P01"}` twice then success → called 3 times, returns the value; a third `40P01` → error after 3 calls; `23505` → 1 call. `hot=true` → inside fn `SHOW lock_timeout` = `2s`.
- [ ] **Step 3:** Run `cd backend && make test-int` (FAIL), write the migration and `pgerr`, run again: PASS.
- [ ] **Step 4:** Commit `GO-API-20 feat(db): checkout schema (holds, seats, buckets, orders, payments, refunds, idempotency, jobs)`.

### Task 2 (GO-API-21): `internal/jobs` + `internal/outbox`

**Files:** Create `backend/internal/jobs/jobs.go`, `jobs_int_test.go`, `backend/internal/outbox/outbox.go`, `outbox_int_test.go`.

**Interfaces — Produces:**
- `outbox.Add(ctx context.Context, tx pgx.Tx, aggregate, typ string, payload any) error` — UUIDv7 id, existing `outbox` table. The waiting-room controller already consumes `order.paid` (`payload.customerId`); keep that key name.
- `jobs.Enqueue(ctx context.Context, tx pgx.Tx, queue, dedupeKey string, payload any, runAt time.Time) error` — `ON CONFLICT (dedupe_key) DO NOTHING`.
- `type jobs.Handler func(ctx context.Context, payload json.RawMessage) error`; `jobs.ErrRetryAt{At time.Time}` (handler asks to be re-run at At without counting a failure).
- `jobs.NewRunner(pool *pgxpool.Pool, log *slog.Logger) *Runner`; `(*Runner).Handle(queue string, h Handler, lease time.Duration, batch int)`; `(*Runner).Every(name string, period time.Duration, fn func(ctx context.Context) error)` (guarded by `pg_try_advisory_lock(hashtext(name))`, session released after each run); `(*Runner).Run(ctx) error` (poll each queue every 500 ms; claim per 07 §4.4; backoff `min(2^attempts s, 10 min)`; after `max_attempts` set `done_at` and `last_error`, log ERROR); hourly cleanup of done jobs > 7 days.

- [ ] **Step 1:** Tests: `TestEnqueueDedupe` (same dedupe key twice in two txs → 1 row); `TestEnqueueRollback` (tx rolled back → 0 rows); `TestRunnerSkipLocked` (2 runners, 200 jobs, each handled exactly once — count in a sync map); `TestRunnerBackoff` (handler errors → `attempts=1`, `run_at > now()`, `last_error` set); `TestRunnerRetryAt`; `TestEveryAdvisory` (two runners, `Every` fn runs in one at a time — overlapping counter never > 1); `TestOutboxAdd` (row with aggregate/type/payload committed with tx).
- [ ] **Step 2:** Run `make test-int` → FAIL; implement; → PASS.
- [ ] **Step 3:** Commit `GO-API-21 feat(jobs): Postgres job table runner and in-tx outbox writer`.

### Task 3 (GO-API-22): Inventory — GA holds, buckets, release/convert/reacquire, invariants

**Files:** Create `backend/internal/inventory/{inventory.go,hold.go,release.go,bucket.go,invariants.go,errors.go}`, `inventory_int_test.go`, `concurrency_int_test.go`.

**Interfaces — Produces** (all take the caller's tx; never BEGIN; never lock `event`/`show`/`orders`):
```go
type Item struct{ TicketTypeID string; Qty int }
type HoldRequest struct{ OrderID, ShowID, CustomerID string; Items []Item; SeatIDs []string; TTL time.Duration; Limit int }
type HeldItem struct{ TicketTypeID string; ShowSeatID, SeatLabel *string; UnitPrice int64 }
type Hold struct{ ID string; ExpiresAt time.Time; Items []HeldItem }
type ReacquireItem struct{ TicketTypeID string; ShowSeatID *string }
func CreateHold(ctx context.Context, tx pgx.Tx, r HoldRequest) (Hold, error)
func ConvertHoldToSold(ctx context.Context, tx pgx.Tx, holdID, orderID string) (bool, error)
func ReleaseHold(ctx context.Context, tx pgx.Tx, holdID, reason string) (bool, error) // reason "" → EXPIRED/UNSPECIFIED rule of 01 §3.2
func Reacquire(ctx context.Context, tx pgx.Tx, showID, orderID, customerID string, items []ReacquireItem) (bool, error) // SAVEPOINT inside
func ReleaseSold(ctx context.Context, tx pgx.Tx, orderID string, restock bool) error
func CheckInvariants(ctx context.Context, q pgxQuerier) ([]Violation, error) // I1–I4, I6 of 01 §8.3; I5 skipped (no tickets)
```
Errors (`errors.go`): `*inventory.Error{Status int; Code string; Details map[string]any}` with codes `SOLD_OUT`, `INSUFFICIENT_QUANTITY`, `SEAT_UNAVAILABLE`, `SEATS_NOT_AVAILABLE_TOGETHER`, `QUANTITY_LIMIT_EXCEEDED`, `ACTIVE_ORDER_EXISTS` (details `orderId`), `SALES_CLOSED`, `TICKET_TYPE_NOT_FOUND`, `INVALID_SEAT_SELECTION`; plus `inventory.ErrBusy` for 55P03/57014. Status per 01 §5.4.

SQL: steps 1–3 of 01 §3.4, §3.5, buckets §3.8 (bucket chosen `hash(customerId) % n`, then `SKIP LOCKED` probing of the other buckets in `bucket_no` order). `UnitPrice` = `ticket_type.price` read in the same tx. Seats (step 4a/4b) are Task 4: this task's `CreateHold` returns `INVALID_SEAT_SELECTION` if `SeatIDs` non-empty or an item is SEATED — Task 4 replaces that.

- [ ] **Step 1:** Unit-integration tests (fixture helper `seedShow(t, pool, opts)` in `testfixtures_int_test.go` creating category/venue/event ON_SALE/show/ticket types): `TestCreateHoldGA` (held_count +qty, quota held, hold_line, expiresAt ≈ now+TTL); `TestCreateHoldSoldOut` / `TestCreateHoldInsufficient` (details.remaining); `TestCreateHoldPausedOrOutsideWindow` → SALES_CLOSED; `TestCreateHoldQuota` (limit 4: hold 3 then release then hold 4 ok; hold 5 → QUANTITY_LIMIT_EXCEEDED details scope `CUSTOMER_SHOW`); `TestCreateHoldActiveExists` (details.orderId = first); `TestConvertRelease` (convert moves held→sold in counters and quota; second convert false; release after convert false); `TestReleaseExpiredReason`; `TestReacquire` (enough → true, counters sold; not enough → false and **no** partial change); `TestBucketsSumCapacity`; `TestCheckViolationMapsSoldOut` (drop the WHERE guard via a test-only raw UPDATE path is not possible — instead assert `mapErr(23514 on ticket_type_no_oversell)` returns SOLD_OUT and increments the counter).
- [ ] **Step 2:** `TestConcurrentGA` in `concurrency_int_test.go`: capacity 100, 2 000 goroutines (tests run with pool size 50), each its own customer, qty 1, bucket 1 and bucket 8 sub-tests → exactly 100 successful holds, every other result is SOLD_OUT, INSUFFICIENT_QUANTITY or ErrBusy, `CheckInvariants` empty. (07 §8 says 10 000; 2 000 keeps CI time; note it in the test comment.)
- [ ] **Step 3:** `make test-int` FAIL → implement → PASS (run concurrency test 3× with `-count=3`).
- [ ] **Step 4:** Commit `GO-API-22 feat(inventory): GA holds with buckets, release/convert/reacquire, invariants I1-I4 I6`.

### Task 4 (GO-API-23): Seats — seat map JSON import, materialize, assign; seat holds, best available, seat map read

**Files:** Create `backend/migrations/00006_seatmap.sql`, `backend/internal/catalogadmin/seatmap.go` (parse + validate the JSON), `seatmap_test.go`, `seats.go` (import/export/materialize/assign handlers), `seats_int_test.go`, `backend/internal/inventory/seats.go`, `best.go`, `seats_int_test.go`, `docs/superpowers/specs/dticket/seatmap-v1.schema.json`, `backend/migrations/seed/seatmap-example.json`; modify `backend/internal/catalog/handler.go`, `repo.go` (seat map route), `backend/internal/catalogadmin/handler.go` (mount, publish precondition), `apps/admin/src/main.ts` + new `apps/admin/src/seatmap.ts`.

**Decisions:** No visual map editor. Staff **upload a seat map as a JSON file** per venue (user request 2026-11-25).
- Migration `00006_seatmap.sql`: `venue.seatmap_view_box int[4]`, `venue.seatmap_version int NOT NULL DEFAULT 0`, `venue_section.code text` (`UNIQUE (venue_id, code)`), `venue_section.geometry text` (SVG path, nullable), `venue_section.color text`; seat `x`, `y` numeric (nullable).
- Format `seatmap/v1` (also written as JSON Schema in `seatmap-v1.schema.json`, and an example file):
  ```json
  { "format": "seatmap/v1", "viewBox": [0, 0, 2000, 1500],
    "sections": [ { "code": "A", "name": "Khu A", "priority": 0, "sortOrder": 0, "geometry": "M0 0H400V300H0Z", "color": "#3b82f6",
        "rows": [ { "label": "A", "count": 20, "start": 1, "x": 100, "y": 50, "dx": 18 },
                  { "label": "B", "seats": [ { "number": "1", "x": 100, "y": 80 }, { "number": "2", "x": 118, "y": 80, "obstructed": true } ] } ] } ] }
  ```
  A row is either shorthand (`count` seats numbered `start..start+count-1`, default start 1; optional `x`,`y`,`dx` place seat i at `x + i*dx, y`) or explicit `seats`. `pos_in_row` = index in the row, `row_order` = row index in the section, `obstructed` → `attributes.obstructed`.
- Validation (`ParseSeatMap(b []byte) (SeatMap, []string)`, all issues collected, `422 SEATMAP_INVALID {issues}`): file ≤ 2 MB (413), `format == "seatmap/v1"`, unknown keys refused, 1..50 sections, section `code` `^[A-Za-z0-9_-]{1,20}$` unique, names 1..80 plain text, row label 1..10 plain text unique in section, seat number 1..10 plain text unique in row, total seats 1..50 000, coordinates finite and inside `viewBox` when both given, `geometry` ≤ 20 000 chars and only `[MmLlHhVvCcSsQqTtAaZz0-9 ,.\-eE]` (no markup), color `^#[0-9a-fA-F]{6}$`.
- `PUT /v1/admin/venues/{id}/seatmap` (body: the JSON, `Content-Type: application/json`; the admin UI reads the chosen `.json` file and sends its text) — one tx: lock the venue row `FOR UPDATE`; 409 `SEATMAP_IN_USE` if any `show_seat` of a show at this venue is `held`/`sold`; otherwise replace (soft-delete old seats `is_deleted=true`, delete old sections without seats referenced by `show_seat`, insert new), bump `seatmap_version`, audit log with seat count. Shows already materialized keep their snapshot until re-materialized. Response `{version, sections, seats}` counts. `?dryRun=true` validates and returns counts without writing.
- `GET /v1/admin/venues/{id}/seatmap` → the current map in the same `seatmap/v1` format (round-trips through PUT unchanged).
- `POST /v1/admin/shows/{id}/seats/materialize` → 01 §2.3 SQL (ids via `gen_random_uuid()`; also copies `x`,`y`), 409 `SEATS_IN_USE` if any held/sold; 422 `SEATMAP_MISSING` when the venue has no seats.
- `POST /v1/admin/shows/{id}/seats/assign {ticketTypeId, sectionCodes? , showSeatIds?}` → sets `ticket_type_id`, `status='available'`, `block_reason=NULL` for seats currently `blocked/UNASSIGNED` or `available`; ticket type must be SEATED and of the same show. `{block: true, showSeatIds}` → `blocked/ADMIN` for available seats.
- Public `GET /v1/shows/{id}/seats` → `{viewBox, sections:[{id, code, name, geometry, color}], seats:[{id, sectionId, row, number, x, y, ticketTypeId, status}]}` where status ∈ `available|unavailable` (held/sold/blocked all `unavailable`), `Cache-Control: public, max-age=2`.
- Publish precondition (01 §1.3) for SEATED ticket types: show materialized, every non-blocked seat has a ticket type.
- Admin UI: venue page with "Tải sơ đồ ghế (JSON)" file input → dry run shows counts/issues → confirm → PUT; "Tải xuống JSON" exports; show page has "Tạo ghế cho suất" (materialize) and assign-by-section form; a small SVG preview draws seats from x,y (grid fallback when absent).

**Interfaces — Consumes:** Task 3 `CreateHold`, `HoldRequest.SeatIDs`. **Produces:** `CreateHold` now handles 01 §3.4 step 4a (explicit seats) and 4b (best available for `Items` whose ticket type is SEATED, 01 §3.7: lowest `rank` contiguous block in one row, up to 3 candidates each in a SAVEPOINT); `ConvertHoldToSold`/`ReleaseHold`/`Reacquire`/`ReleaseSold` handle seats (sold seats get `order_id`, released go back to `available`, `hold_id` NULL, `version+1`).

- [ ] **Step 1:** Tests: `seatmap_test.go` unit — `TestParseSeatMapShorthandAndExplicit` (example file → 2 sections, seat positions from x+i*dx), `TestParseSeatMapRejects` (wrong format, duplicate section code, duplicate seat in row, coordinate outside viewBox, `<script>` in geometry, unknown key, 50 001 seats — each yields its issue). Admin int: `TestSeatMapImportMaterializeAssign` (import 2 sections × 3 rows × 10 → GET export equals input semantically; materialize → 60 show_seat blocked until assigned, then available); `TestSeatMapDryRunWritesNothing`; `TestSeatMapReplaceRefusedWhenSold` → 409 SEATMAP_IN_USE; `TestSeatMapTooLarge413`; `TestPublishNeedsAssignedSeats`. Admin UI unit test: file → dry run → confirm calls PUT with the file text. Inventory: `TestCreateHoldSeats` (held, labels `"A-3"` format `row-number`); `TestCreateHoldSeatsWrongShow` → 422 INVALID_SEAT_SELECTION; `TestCreateHoldSeatsDedupe` (same id twice counts once); `TestCreateHoldSeatTaken` → 409 SEAT_UNAVAILABLE with `details.unavailableSeatIds`, and the whole tx (GA lines included) rolled back; `TestBestAvailableContiguous`; `TestSeatConvertRelease`.
- [ ] **Step 2:** `TestConcurrentOverlappingSeats`: 50 customers each request a random overlapping set of 4 out of 20 seats concurrently, repeated 20 rounds → each seat held by ≤ 1 hold, no deadlock error (`40P01`) ever returned, losers get SEAT_UNAVAILABLE, invariants empty.
- [ ] **Step 3:** FAIL → implement → PASS. Commit `GO-API-23 feat(seats): seat map JSON import/export, materialize, assign; seat holds with SKIP LOCKED and best available`.

### Task 5 (GO-API-24): Bucket-aware capacity change (07 §5.2)

**Files:** Create `backend/internal/catalogadmin/capacity.go`; modify `handler.go` (`patchTT` capacity path, `inventory_buckets` change creates/removes `ticket_type_bucket` rows only when `held+sold = 0`), `admin_int_test.go`.

- [ ] **Step 1:** Tests replacing the `CAPACITY_CHANGE_NEEDS_BUCKETS` test: `TestCapacityBucketsRedistribute` (4 buckets with committed 3,0,5,1, new capacity 20 → each `capacity_i ≥ committed_i`, sum 20, remainder to the lowest bucket_no); `TestCapacityBelowCommitted` → 409 `CAPACITY_BELOW_COMMITTED {committed: 9}`; `TestBucketsCountChangeNeedsEmpty` → 409 when held+sold > 0; `TestCapacityWhileHolding` (concurrent holds and repeated capacity changes for 2 s → invariants empty).
- [ ] **Step 2:** FAIL → implement 07 §5.2 → PASS. Commit `GO-API-24 feat(backoffice): capacity change with buckets, never below held plus sold`.

### Task 6 (GO-API-25): Idempotency middleware

**Files:** Create `backend/internal/idempotency/{idempotency.go,middleware.go}`, `idempotency_int_test.go`, `middleware_test.go`.

**Interfaces — Produces:**
```go
type Store struct{ /* pool */ }
func NewStore(pool *pgxpool.Pool) *Store
type Entry struct{ Scope, Key, Route, Hash string }
// Lookup is read-only: (status, body, true) when COMPLETED with same route+hash.
func (s *Store) Lookup(ctx context.Context, e Entry) (status int, body []byte, done bool, err error)
// Begin implements 07 §4.1 steps 1-2. Returns ErrInProgress (409 IDEMPOTENCY_IN_PROGRESS, Retry-After: 1),
// ErrKeyReused (422 IDEMPOTENCY_KEY_REUSED), or a *Replay{Status, Body}.
func (s *Store) Begin(ctx context.Context, e Entry) (*Replay, error)
func (s *Store) CompleteTx(ctx context.Context, tx pgx.Tx, e Entry, status int, body []byte) error // 2xx, in the business tx
func (s *Store) Complete(ctx context.Context, e Entry, status int, body []byte) error            // 4xx, own tx
func (s *Store) Release(ctx context.Context, e Entry) error                                       // 5xx / panic: DELETE
// Middleware: reads header, hashes canonical JSON body (sorted keys), stores Entry in ctx; replays a COMPLETED
// key before `next` (so the guard is not charged, 07 §3.1); the handler gets the Entry with FromContext.
func LookupMiddleware(s *Store, scope func(*http.Request) string) func(http.Handler) http.Handler
func BeginMiddleware(s *Store) func(http.Handler) http.Handler // Begin; on handler 4xx → Complete; 5xx/panic → Release
func FromContext(ctx context.Context) (Entry, bool)
```
Handler contract: on 2xx the handler itself calls `CompleteTx` inside its business tx and sets header `X-Idempotency-Completed: 1` (middleware strips it and does nothing else). Replays add `Idempotent-Replayed: true`. Daily job deletes `expires_at < now()` (registered in Task 9 runner wiring).

- [ ] **Step 1:** Tests: `TestBeginReplay`, `TestKeyReused` (other body hash → 422), `TestInProgress` then lease expiry takeover (set `locked_until` in the past), `TestReleaseOn5xx`, `TestComplete4xxOwnTx`, `TestParallelSameKey` (50 goroutines through the middleware with a handler that sleeps 50 ms and completes in tx → handler ran once; others got the replayed 201 or 409), `TestMissingKey400`, `TestKeyControlChars400`.
- [ ] **Step 2:** FAIL → implement → PASS. Commit `GO-API-25 feat(idempotency): Idempotency-Key middleware with in-tx completion`.

### Task 7 (GO-API-26): Orders — pricing, state machine, create/get/cancel, expiry, sweeper

**Files:** Create `backend/internal/orders/{ids.go,pricing.go,pricing_test.go,state.go,repo.go,expire.go,expire_int_test.go,orders_int_test.go}`; replace `handler.go`; update `handler_int_test.go`; modify `backend/internal/catalog/salelock.go` (drop the TODO), `backend/cmd/api/main.go`.

**Routes** (mount order 07 §3.1: BuyerAuth → idempotency Lookup → guard → Begin → handler, guard only on create):
- `POST /v1/me/orders {showId, items?: [{ticketTypeId, qty}], seats?: [showSeatId]}` → 201 `OrderView`; 200 when recovered by deterministic id (07 §4.2 row 3). Requires `phone_verified` (`403 PHONE_NOT_VERIFIED`; read `customer.phone_verified_at IS NOT NULL` — check the identity schema for the actual column).
- `GET /v1/me/orders/{id}` → `OrderView` (404 `ORDER_NOT_FOUND` for another customer's order).
- `POST /v1/me/orders/{id}/cancel` (Idempotency-Key) → 200 `OrderView` (07 §3.4; already CANCELLED → 200 same view; PAID/EXPIRED → 409 `ORDER_NOT_CANCELLABLE`).
- `OrderView = {orderId, status, showId, eventSlug, items:[{ticketTypeId, name, seatLabel?, unitPrice}], pricing:{subtotal, paymentFee, discount, total} (Money strings), expiresAt, payments:[{attemptId, method, status, payUrl?}]}`. Keep `orderId` and `status` keys (the web and e2e already read them).

**Interfaces — Produces:**
- `orders.PriceOrder(lines []PriceLine, method string, cfg FeeConfig) Pricing` — pure, 02 §2 (fee rules from 02 §1.5 `payment_method_config`; until a config row exists use `FeeConfig{}` = zero fee). Property test per 02 §11.2 using `testing/quick` (total = subtotal + fee − discount, never negative, integer).
- `orders.Transition(ctx, tx, orderID string, from []Status, to Status, reason string) (bool, error)` — `UPDATE … WHERE status = ANY($from)` + `order_status_history`; statuses from 02 §3.2.
- `orders.LockOrder(ctx, tx, orderID string) (Order, error)` (`FOR UPDATE`); `orders.OrderOfShow` helpers as needed by payments.
- `(*Service).OnHoldExpiring(ctx, holdID string) (string, error)` returning `"RELEASED"` or `"SKIP_RELEASE"`, 07 §6. Step (1) uses an interface `PaymentQuerier{ QueryPending(ctx, orderID string) error }` injected later by payments (nil = skip).
- Jobs: queue `hold.expire` (Enqueue in the create tx, dedupe `hold:<id>`, run at `expires_at + 2s`); `Every("inventory.sweeper", 30s, …)` 07 §6.
- Outbox types: `order.created`, `order.cancelled`, `order.expired` (payload `{orderId, customerId, showId}`).

- [ ] **Step 1:** `pricing_test.go` (table + quick property). `orders_int_test.go`: `TestCreateOrder201` (order PENDING_PAYMENT, hold ACTIVE, job row `hold:<id>`, outbox `order.created`, idempotency COMPLETED — all one commit); `TestCreateOrderReplaySameKey`; `TestCreateOrderOtherKeyActiveExists` → 409 `ACTIVE_ORDER_EXISTS {orderId}`; `TestCreateOrderLostIdempotencyRow` (delete the idempotency row, retry same key → 200 same orderId); `TestCreateOrderSalesClosed` (cancel the show first); `TestCreateOrderRollbackLeavesNothing` (seat taken → no hold, no order, no job); `TestCancelOrder` (hold released, counters back, CANCELLED, history row; repeated cancel 200); `TestGetOtherCustomer404`; `TestBlockedCustomer403`.
- [ ] **Step 2:** `expire_int_test.go`: `TestHoldExpireJob` (TTL 120 s faked by updating `expires_at` into the past; run the handler → EXPIRED, inventory released, outbox `order.expired`); `TestExpireSkipsPaid`; `TestSweeperReleasesWithoutJob` (delete the job row → sweeper releases).
- [ ] **Step 3:** Update `handler_int_test.go` and `backend/cmd/api/main_int_test.go` expectations from the stub (create now needs body + Idempotency-Key). Run `make test` and `make test-int` → PASS.
- [ ] **Step 4:** Commit `GO-API-26 feat(orders): real orders with holds, idempotency, cancel, expiry job and sweeper`.

### Task 8 (GO-API-27): Payments — providers, attempts, `Apply`, IPN/return, query & refund workers

**Files:** Create `backend/internal/payments/{provider.go,mock.go,vnpay.go,vnpay_test.go,momo.go,momo_test.go,apply.go,attempt.go,handler.go,query.go,refund.go,apply_int_test.go,handler_int_test.go}`; modify `backend/internal/api/config.go` (env), `.env.example`, `backend/cmd/api/main.go`, `infra/` edge config (route `/v1/payments/` on the buyer edge).

**Interfaces — Produces:**
```go
type Method string // "MOCK", "VNPAY", "MOMO"
type VerifiedResult struct{ Provider Method; ProviderRef, ProviderTxnID string; Outcome Outcome; Amount int64; Source string /*IPN|RETURN|QUERY|RECONCILIATION*/; Raw map[string]string }
type Provider interface {
    Method() Method
    CreatePayment(ctx context.Context, a Attempt) (payURL string, err error)          // 02 §8.1
    VerifyCallback(q url.Values) (VerifiedResult, error)                              // ErrBadSignature
    IPNResponse(res ApplyOutcome, err error) (status int, body []byte)                 // 02 §4.2 table
    Query(ctx context.Context, a Attempt) (VerifiedResult, error)
    Refund(ctx context.Context, r RefundReq) (RefundResult, error)
    QueryRefund(ctx context.Context, r RefundReq) (RefundResult, error)
}
func (s *Service) Apply(ctx context.Context, r VerifiedResult) (ApplyOutcome, error) // 07 §3.3 exactly; outcomes Applied|Duplicate|NotFound|Failed|Late|Refunded|AmountMismatch
func (s *Service) QueryPending(ctx context.Context, orderID string) error           // implements orders.PaymentQuerier
```
- Routes: `POST /v1/me/orders/{id}/payments {method}` (07 §3.2, Idempotency-Key) → 200 `{attemptId, payUrl, amount, expiresAt}`; `GET|POST /v1/payments/{provider}/ipn` (no auth; VNPay GET query, MoMo POST JSON); `GET /v1/payments/{provider}/return` → `302` to `/payment-result?orderId=…` after verifying and calling `Apply` (display only).
- VNPay: 02 §8.2 — HMAC-SHA512 over sorted, URL-encoded params, `vnp_TxnRef = provider_ref`, `vnp_ExpireDate = hold.expires_at` in `Asia/Ho_Chi_Minh` `yyyyMMddHHmmss`, amount × 100; query/refund via `querydr`/`refund` API. MoMo: 02 §8.3 — HMAC-SHA256 raw signature string, `orderId = provider_ref`, `requestId = attemptId`. Config env: `VNPAY_TMN_CODE`, `VNPAY_HASH_SECRET`, `VNPAY_PAY_URL`, `VNPAY_API_URL`, `MOMO_PARTNER_CODE`, `MOMO_ACCESS_KEY`, `MOMO_SECRET_KEY`, `MOMO_ENDPOINT`, `PAYMENT_PUBLIC_BASE_URL`, `PAYMENT_METHODS` (comma list; `MOCK` refused unless APP_ENV is development|test — same production switch as `platform`).
- Mock provider: `payUrl = {base}/v1/payments/mock/pay?ref=…` serving a tiny HTML page with "Pay" / "Fail" buttons that POST to the mock IPN signed with an HMAC of `MOCK_SECRET` (dev/test only). Query returns the stored mock outcome.
- Every callback is appended to `payment_callback_log` before verification (raw params, signature valid flag).
- Workers: `payment.query` (+2m, +5m, +15m, +60m chain; dedupe `<attemptId>:<n>`), `refund.execute` (02 §6.3; query refund status before re-calling after an error; `requestId = refund.id`). `≥ 5` consecutive FAILED attempts → CANCELLED (02 §3.2).

- [ ] **Step 1:** Unit: `TestVNPaySignRoundTrip` (sign a known param set; expected hash computed from the documented algorithm in the test with a fixed secret; tamper one param → ErrBadSignature), `TestVNPayIPNResponses` (00/02/04/97/99 per 02 §4.2), same pair for MoMo (204/400/500 semantics).
- [ ] **Step 2:** `apply_int_test.go` — one test per 07 §8 payment row: `TestApplySuccess` (PAID, sold, outbox `order.paid` with `customerId`); `TestApplyStorm` (5 IPN + 3 query + 1 return concurrently → 1 `order.paid`, sold count +qty once, invariants + M1–M3 empty); `TestApplyBadSignatureOrAmount` (no state change, incident row for amount); `TestApplyLateReacquire`; `TestApplyLateNoSeatsRefund` (refund LATE_PAYMENT APPROVED + `refund.execute` job); `TestApplyTwoAttemptsDuplicateRefund`; `TestCancelThenSuccessRefunds`; `TestApplySaleCancelled` (show cancelled after hold → CANCELLED + SALE_CANCELLED refund); `TestFiveFailuresCancel`; `TestBlockedCustomerIPNStillPaid`.
- [ ] **Step 3:** `handler_int_test.go`: `TestCreateAttemptReturnsSamePayURL` (same method twice → same attemptId), `TestAttemptHoldAboutToExpire` (expires_at − 30 s), `TestMockFlowEndToEnd` (create order → attempt → POST mock IPN → GET order = PAID), `TestQueryWorkerPaysWithoutIPN`, `TestRefundWorkerIdempotent` (provider fails once, then query says succeeded → refund SUCCEEDED, Refund called once).
- [ ] **Step 4:** Wire `orders.Service` with `payments.Service` as `PaymentQuerier`. FAIL → implement → PASS (`make test`, `make test-int`).
- [ ] **Step 5:** Commit `GO-API-27 feat(payments): VNPay, MoMo and mock providers, exactly-once Apply, IPN/return, query and refund workers`.

### Task 9 (GO-API-28): Reconciliation + admin cancel consumer

**Files:** Create `backend/internal/payments/reconcile.go`, `reconcile_int_test.go`, `backend/internal/orders/cancel_consumer.go`, `cancel_consumer_int_test.go`; modify `backend/cmd/api/main.go`.

- `Every("payments.reconcile", 1h, …)` that runs once per day after 03:00 Asia/Ho_Chi_Minh (store last run date in `job` dedupe `reconcile:<yyyy-mm-dd>`): QUERY_SWEEP of non-final attempts from D-1/D-2 → `Apply(RECONCILIATION)`; then `inventory.CheckInvariants` + M1–M3 (07 §7). Violations → log ERROR `level=P1` and metric `reconcile_violation_total{check}`. Settlement-file import is out of scope.
- `inventory.CheckInvariants` also runs hourly (`Every("inventory.invariants", 1h)`).
- Consumer of `catalog.show.cancelled` / `catalog.event.cancelled` (outbox written by `catalogadmin`; check the exact type names there) using the cursor pattern of `waiting_room_outbox_cursor` (new consumer name `orders.cancel`): every order of the show in PENDING_PAYMENT → release + CANCELLED; PAID → refund kind `SALE_CANCELLED` + job `refund.execute`; re-runnable.

- [ ] **Step 1:** Tests: `TestReconcileAppliesStuckAttempt`, `TestReconcileReportsM3` (insert an inconsistent row by hand → reported), `TestCancelConsumerRefundsPaidAndReleasesPending`, `TestCancelConsumerIdempotent`, `TestHoldVsAdminCancelRace` (07 §8 C1 row: concurrent hold tx and show cancel → hold either committed and then cancelled by consumer, or 409 SALES_CLOSED).
- [ ] **Step 2:** FAIL → implement → PASS. Commit `GO-API-28 feat(reconcile): daily payment sweep, invariants I1-I6 M1-M3, show/event cancel consumer refunds`.

### Task 10 (GO-API-29): Event admin — slug change with 301, cover/thumbnail upload

**Files:** Create `backend/migrations/00007_media_slug.sql`, `backend/internal/media/{store.go,media.go,process.go,media_int_test.go,process_test.go}`, `infra/cdn/nginx.conf`, `infra/minio/init.sh`; modify `docker-compose.yml` (services `minio`, `minio-init`, `cdn`), `.env.example`, `backend/internal/api/config.go`, `backend/internal/testkit/testkit.go` (`StartMinio`), `backend/internal/catalogadmin/handler.go` (slug rule, `coverMediaId`), `backend/internal/catalog/{repo.go,handler.go}` (coverUrl, 301), `backend/cmd/api/main.go`, `apps/admin/src/main.ts` + new `apps/admin/src/media.ts`, `apps/admin/e2e/backoffice.spec.ts`, `apps/web/src/events.ts`, `event.ts` (show cover, follow redirect).

**Decisions (storage = object store + CDN, user request 2026-11-25; follows 01 §1.6 with MinIO in dev):**
- Object store via S3 API, client `github.com/minio/minio-go/v7` (same code for MinIO in dev and AWS S3 in production). Config: `S3_ENDPOINT` (api → store, dev `minio:9000`), `S3_PUBLIC_ENDPOINT` (browser → store for presigned PUT, dev `http://localhost:9000`), `S3_REGION`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_USE_SSL`, `S3_BUCKET` (dev `dticket-media-dev`), `MEDIA_PUBLIC_BASE_URL` (CDN origin, dev `http://localhost:8090`).
- `docker-compose.yml`: `minio` (pinned `minio/minio` release tag, ports `127.0.0.1:9000:9000`, `127.0.0.1:9001:9001`, volume, `MINIO_API_CORS_ALLOW_ORIGIN=http://localhost:8081` for the backoffice origin — check the real backoffice dev origin); `minio-init` (pinned `minio/mc`, `infra/minio/init.sh`: create bucket, `mc anonymous set download` on prefix `media/` only, ILM rule expiring `uploads/` after 1 day); `cdn` (nginx 1.27-alpine, `127.0.0.1:8090:80`, `infra/cdn/nginx.conf`).
- Fake CDN (`infra/cdn/nginx.conf`): only `GET`/`HEAD` on `^/media/[0-9]{4}/[0-9]{2}/[0-9a-f-]{36}(_w(480|960|1600))?\.(jpg|png|webp)$` (anything else 404, so no bucket listing or `uploads/` access); `proxy_pass http://minio:9000/dticket-media-dev$uri`; `proxy_cache` zone `media` 1 GB, `proxy_cache_valid 200 365d`, `proxy_cache_lock on`, `proxy_cache_use_stale error timeout updating`; strip `x-amz-*`/`Server`; add `Cache-Control: public, max-age=31536000, immutable`, `X-Content-Type-Options: nosniff`, `Access-Control-Allow-Origin: *`, `X-Cache-Status: $upstream_cache_status`. Production replaces it with CloudFront + OAC (01 §1.6); nothing in the api knows which.
- `media_asset` exactly 01 §1.2/§1.6 (`s3_key`, `mime`, `bytes`, `width`, `height`, `variants jsonb`, `status` `PENDING|READY|FAILED`, `error`, `created_by`, `created_at`).
- Flow (01 §1.6): `POST /v1/admin/media/presign {mime, bytes}` (jpeg/png/webp only, `bytes ≤ 10 MB` → else 413/415) → row PENDING, presigned PUT to `uploads/{id}` valid 5 min with signed `Content-Type` and `Content-Length` → `{id, uploadUrl, headers}`; browser PUTs directly to the store; `POST /v1/admin/media/{id}/complete` → `jobs.Enqueue(tx, "media.process", "media:"+id, …)` → 202 `{id, status:"PENDING"}`; `GET /v1/admin/media/{id}` → `{id, status, url?, variants?, error?}` (UI polls every 1 s, ≤ 30 s).
- Job `media.process` (`process.go`, idempotent on status): stat object (size ≤ 10 MB, else FAILED), download, sniff magic bytes (`http.DetectContentType`, must match the presigned mime), decode (`image/jpeg`, `image/png`, `golang.org/x/image/webp`), reject < 320×180 or > 8000 px a side, **re-encode** (strips EXIF, neutralises polyglots): original as JPEG q85 (PNG stays PNG) at `media/{yyyy}/{mm}/{id}.{ext}` and widths 480/960/1600 (never upscale) as JPEG q82 at `media/{yyyy}/{mm}/{id}_w{N}.jpg` (`golang.org/x/image/draw` CatmullRom). Put with `Content-Type` and `Cache-Control: public, max-age=31536000, immutable`. Update `variants {"orig":…, "w480":…, …}`, `status=READY`; delete `uploads/{id}`. Failure → `FAILED` + `error` code `MEDIA_INVALID|MEDIA_TOO_LARGE|MEDIA_TYPE`. Keys never reused (new content = new id).
- URLs: `coverUrl = MEDIA_PUBLIC_BASE_URL + "/" + variants.w960` (fallback `orig`), plus `coverSrcset` (`w480 480w, w960 960w, w1600 1600w`) on public reads.
- `testkit.StartMinio(t) (endpoint, accessKey, secretKey string)` with `testcontainers-go/modules/minio`, bucket created by the helper.
- `event.cover_media_id uuid REFERENCES media_asset(id)`; PATCH `coverMediaId` (nullable). Publish requires a cover (01 §1.3).
- Slug: `event_slug_history(old_slug text PRIMARY KEY, event_id uuid NOT NULL REFERENCES event(id), changed_at)`. PATCH `slug` allowed in DRAFT (no history) and in PUBLISHED/ON_SALE/SOLD_OUT (old slug → history); still refused in CANCELLED/ENDED. Unique across `event.slug` ∪ `event_slug_history.old_slug` of **other** events → `409 SLUG_TAKEN`; renaming back to one's own old slug removes that history row. Remove `SLUG_FROZEN`. Audit log before/after as existing patch does.
- Public `GET /v1/events/{slug}`: not found but in history → `301`, `Location: /v1/events/{current}`, body `{code:"EVENT_MOVED", slug}`. Web `event.ts` on a 301-followed fetch uses the returned `slug` and `history.replaceState` to the new URL. `EventSummary`/`EventDetail` gain `coverUrl` (null when none).
- Admin UI: event form gets a slug field (always editable except CANCELLED/ENDED, with a warning "Đổi link sẽ chuyển hướng link cũ" when published) and a cover picker (file input → upload → preview thumbnail → PATCH). Event list shows the thumbnail.

- [ ] **Step 1:** Backend tests: `TestSlugRenameRedirect` (publish, rename a→b→c: GET a and b → 301 to c; GET c 200; another event renaming to `a` → 409 SLUG_TAKEN; event 1 renaming back to `a` → 200 and history row for `a` gone); `TestSlugRefusedWhenCancelled`; `TestMediaPresignCompleteProcess` (presign → PUT a JPEG with EXIF to the returned URL → complete → run the job → READY, objects `…{id}.jpg` and `_w480/_w960/_w1600.jpg` exist with immutable Cache-Control, no EXIF in output, `uploads/{id}` deleted, re-running the job is a no-op); `TestMediaUploadRejects` (presign `image/svg+xml` → 415; bytes 11 MB → 413; PUT a text file as image/jpeg → job FAILED `MEDIA_TYPE`; 100×100 PNG → FAILED `MEDIA_INVALID`; PUT with a different Content-Length than signed → store refuses); `TestNoUpscale` (600 px wide → only w480 variant + orig); `TestCoverOnEvent` (PATCH coverMediaId, public detail `coverUrl`, unknown id → 422); `TestPublishNeedsCover`.
- [ ] **Step 2:** CDN check `e2e/media-cdn.spec.ts` against `pnpm full:up`: an uploaded cover's `coverUrl` on `:8090` answers 200 `X-Cache-Status: MISS` then `HIT`, `Cache-Control … immutable`; `/media/../uploads/x`, `/` and `/dticket-media-dev/` → 404; direct anonymous GET of `uploads/{id}` on MinIO → 403. Admin unit tests (`apps/admin/test`): upload helper does presign → PUT with the signed headers → complete → poll, slug validation `^[a-z0-9]+(-[a-z0-9]+)*$`. Playwright `backoffice.spec.ts`: rename slug of a published event, upload a cover, see the thumbnail in the list, open `/su-kien/{old}` on the web and land on the new slug.
- [ ] **Step 3:** FAIL → implement → PASS (`make test-int`, `pnpm --filter admin test`, `pnpm --filter web test`, the e2e spec). Commit `GO-API-29 feat(backoffice): change event link with 301 from old slugs, cover thumbnail upload to MinIO/S3 behind an nginx CDN`.

### Task 11 (GO-API-30): Anti-bot at checkout (user request 2026-11-25: auto-buy console script)

Threat model (from the shared TicketBox script): a script pasted into the DevTools console of a **real, logged-in browser** replays the booking API directly — reads event info, posts every available ticket type with a fixed quantity, reuses the page's reCAPTCHA token and session cookies, auto-fills contact fields, skips the UI; sequential, re-run by hand. dticket already blocks most of this before checkout: login + verified phone (one phone ↔ one account), waiting room with Turnstile at join and admission JWT bound to `cid`, `holdBudget`/`holdRate` (valve 2), `customer_show_quota`, one ACTIVE hold per show, WAF Bot Control (spec 05 §6.5, 06 §8). What is missing is at the checkout step itself: a script that gets an admission legitimately still holds seats faster than a human and nothing scores that. This task closes that gap. It does **not** try to make scripting impossible (the browser is the attacker's); it removes the speed advantage and caps what one person can take.

**Files:** Create `backend/migrations/00008_risk.sql`, `backend/internal/risk/{risk.go,rules.go,rules_test.go,risk_int_test.go}`, `backend/internal/ratelimit/{ratelimit.go,ratelimit_int_test.go}` (only if no reusable limiter exists — check `internal/wr` and `internal/identity` first and reuse theirs); modify `backend/internal/orders/handler.go` (+ create.go), `backend/internal/payments/handler.go`, `backend/internal/catalogadmin` (flags view), `apps/admin/src/main.ts`, `backend/internal/api/config.go`, `.env.example`, `docs/superpowers/specs/dticket/07-checkout-go.md` (new §8.x "Chống bot ở checkout").

**Decisions:**
- **Turnstile on create-order** (05 §6.5 already lists "giữ chỗ"): `POST /v1/me/orders` body gets `turnstileToken`; verify with the existing `wr/adapters.TurnstileVerifier` (new action `checkout`, single-use, remote IP), placed **after** idempotency Lookup (replays need no new token) and **before** the guard (a failed check costs no hold budget). Fail → `403 BOT_CHECK_FAILED`. Mode env `CHECKOUT_TURNSTILE` = `enforce` (default in production) | `log` (verify, record failures as flags, let through — the 05 §2 kill switch `checkout.turnstile.enforce`) | `off` (dev/test only, same production switch rule as the waiting room). Low score / failed verification also records `TURNSTILE_LOWSCORE`.
- **Checkout risk rules** (flag only, never auto-cancel a paid order; same philosophy as 06 §8.2), evaluated in the create handler after commit (async, best effort, never on the hot tx), written to `risk_flag(id, customer_id, show_id, order_id, rule, score, details jsonb, status OPEN|DISMISSED|ACTIONED, created_at)`:
  | Rule | Condition | Score |
  |---|---|---|
  | `SUPERHUMAN_CHECKOUT` | order created < 1 500 ms after the admission was issued (admission JWT `iat`) — humans need to load the page and pick | 40 |
  | `TYPE_SWEEP` | order takes every on-sale ticket type of the show with identical qty (≥ 2 types) | 20 |
  | `IP_FANOUT_ORDER` | > 5 distinct customers created orders for the same show from one IP in 10 min | 30 |
  | `DEVICE_FANOUT_ORDER` | > 2 distinct customers with one `X-Device-Hash` ordered the same show in 24 h | 50 |
  | `PAYMENT_FANOUT` | (filled by payments) > 3 customers paid with the same gateway payer fingerprint (bank code + masked card / wallet id when the gateway returns it) per show | 50 |
  | `TURNSTILE_LOWSCORE` | checkout Turnstile failed or low | 20 |
- **Enforcement**: per (customer, show) score = sum of OPEN flags in the last 24 h. Score ≥ `RISK_BLOCK_SCORE` (default 80) → new holds for that show refused with `403 BOT_CHECK_FAILED` until staff dismiss; paid orders untouched (staff review, 05 §6.5). Score lookup is one indexed read before the guard.
- **Rate limits** (per customer, Redis token bucket, fail-open on Redis outage with a log, like the guard's fallback): `POST /v1/me/orders` 10/min, `POST …/payments` 10/min, `GET /v1/me/orders/{id}` 2/s (a 2 s poll is fine; the script's unbounded poll is not) → `429 RATE_LIMITED` + `Retry-After`.
- **Backoffice**: `GET /v1/admin/risk-flags?showId=&status=` and `POST /v1/admin/risk-flags/{id}/dismiss|action` (action = block customer via the existing block flow); admin UI list with score per customer and the two buttons.
- Not done (documented in the spec section): device attestation, behavioural biometrics, client-side obfuscation — easy to bypass from a real browser and costly.

- [ ] **Step 1:** Unit tests `rules_test.go`: each rule fires exactly at its threshold and not one below (table tests with fake clocks/counts); score sum and block threshold.
- [ ] **Step 2:** Integration: `TestCheckoutTurnstileRequired` (enforce: missing/invalid token → 403 BOT_CHECK_FAILED and the guard's hold budget unchanged; valid → 201; replay of a completed key needs no token); `TestCheckoutTurnstileLogMode` (invalid token passes, TURNSTILE_LOWSCORE flag written); `TestSuperhumanCheckoutFlag` (admission iat = now − 200 ms → flag; now − 5 s → none); `TestRiskBlocksNewHolds` (score ≥ 80 → 403; after dismiss → 201; existing PAID order unaffected); `TestOrderPollRateLimited` (3rd GET within 1 s → 429 with Retry-After); `TestRateLimitFailOpen` (Redis stopped → requests pass, warning logged); admin flags list/dismiss/action.
- [ ] **Step 3:** FAIL → implement → PASS (`make test`, `make test-int`, admin vitest/build). Commit `GO-API-30 feat(risk): Turnstile on checkout, checkout bot rules and flags, per-customer rate limits`.

### Task 12 (GO-API-31): Web checkout, seat picker, payment result; e2e, chaos, load

**Files:** Modify `apps/web/src/checkout.ts`, `checkout.html`, `apps/web/src/checkout-codes.ts`, `event.ts`; create `apps/web/src/seatmap.ts`, `apps/web/src/payment-result.ts`, `apps/web/payment-result.html`, `apps/web/test/*.test.ts`, `e2e/checkout.spec.ts`, `e2e/chaos/ch16-18.spec.ts`, `ops/k6/checkout.js` (check `ops/` and `docs/benchmarks` for the existing k6 layout and follow it).

**Behaviour:**
- Checkout page: pick quantities per GA ticket type or seats on the seat map (`GET /v1/shows/{id}/seats`; SVG in `viewBox` with section `geometry`/`color` and seats at `x`,`y`, grid by section/row when coordinates are absent; click toggles, max = per-order limit) → `POST /v1/me/orders` with an `Idempotency-Key` generated once per "Đặt vé" intent and kept in `sessionStorage` until a non-retryable answer; on `ACTIVE_ORDER_EXISTS` resume that order; on `SEAT_UNAVAILABLE` mark those seats and reload the map; countdown to `expiresAt`; choose method → `POST …/payments` → `location.assign(payUrl)`; "Huỷ đơn" → cancel.
- `/payment-result?orderId=` polls `GET /v1/me/orders/{id}` every 2 s up to 2 min: PAID → success, EXPIRED/CANCELLED → message (and "đã hoàn tiền" when a refund exists — add `refunds:[{kind,status}]` to `OrderView` in this task if not already there).
- Every new error code gets a Vietnamese message in `checkout-codes.ts`.
- Turnstile (Task 11): render the managed widget on the checkout page (action `checkout`), send `turnstileToken` in the create-order body, fetch a fresh token for every new attempt (tokens are single-use); `BOT_CHECK_FAILED` → reset the widget and let the buyer retry. Send the `X-Device-Hash` header the waiting page already computes (reuse its helper).

- [ ] **Step 1:** Unit tests (vitest + jsdom): idempotency key reuse across a retry; SEAT_UNAVAILABLE marks seats; countdown formatting; result page state per status.
- [ ] **Step 2:** `e2e/checkout.spec.ts` against `pnpm full:up` with the MOCK provider: GA buy → mock pay → PAID page; seated buy of two seats while a second context tries the same seats → one gets SEAT_UNAVAILABLE; cancel order → counters back on the event page; let a hold expire (event with `hold_ttl_seconds=120`, mark test slow) → EXPIRED.
- [ ] **Step 3:** Chaos (opt-in project, existing helpers): CH-16 kill api between create and response, retry same key → same orderId; CH-17 IPN storm (200 concurrent mock IPNs for one attempt) → one PAID, one `order.paid`; CH-18 restart Postgres during a 50-buyer burst → invariants empty after recovery.
- [ ] **Step 4:** k6 script: 100 VUs buy from a 1 000-ticket GA type with 8 buckets through the guard; report p95 hold latency and assert sold = 1 000 and invariants empty afterwards; record numbers in `docs/benchmarks/`.
- [ ] **Step 5:** Mark spec 07 status "đã triển khai (GO-API-20…31)" and note the deviations (no tickets/promotions, 2 000-request concurrency test, seat map via JSON import, nginx CDN in dev). Commit `GO-API-31 feat(web): checkout with seat picker, payment redirect and result page; e2e, chaos CH-16..18, k6`.
