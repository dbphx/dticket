# Services Split (gRPC + Kafka) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Split the Go backend (today: `cmd/api` = identity + catalog + catalogadmin + media + orders + inventory + payments + guard + risk + tickets + mail, plus `cmd/queue`) into separately deployable services: **gateway** (nginx), **identity**, **catalog**, **commerce**, **waiting-room**, **ticketing**, **notification**. Synchronous calls use gRPC, asynchronous ones use Kafka fed by a per-service transactional outbox. The public HTTP contract (paths, bodies, error envelope `{"error":{code,message,details}}`, status codes, headers) does not change, and the buy path gets no synchronous hop that it does not already have.

**Architecture:** One Postgres server with one schema per service, each service connecting as its own role that can only use its own schema. So the database itself rejects cross-schema SQL, and the integration and e2e tests catch any stray join. Each service writes its events to its own `outbox` table in the same transaction as the business change. A relay inside the service (one leader per service, via a `periodic_lease` row) publishes them to Kafka, keyed by aggregate id. Consumers stay idempotent: an `inbox` row or a version guard is written in the same transaction as the effect, and offsets are committed only after that transaction commits. Commerce keeps the hot path local. Catalog sale state, customer state and waiting-room queue state reach commerce as **versioned state snapshots** applied to local projection tables. `LockForSale` locks the projection rows in the existing global lock order. Admin writes that must take effect at once also push the same snapshot to commerce synchronously over gRPC, and Kafka is the backstop. Every in-process path stays behind an interface and a startup flag until its service has passed the full gate, and Task 17 deletes them.

**Tech Stack:** Go 1.26 (one module `github.com/dticket/backend`), gRPC + protobuf with buf, franz-go (Kafka, pure Go), apache/kafka (KRaft) in compose, pgx/goose (per-schema migrations), OpenTelemetry (trace propagation), Prometheus client (`/metrics`), nginx gateway, Playwright e2e, k6.

**Spec / docs:** `docs/system/{architecture,modules,flows,data-model,operations,decisions}.md`, spec `07-checkout-go.md` §5 (lock order), §8 (failure table), spec `06-waiting-room.md` §6–§7 (order consumer, guard). Amended in Task 16.

---

## Service map (binding + decisions)

| Service | Go packages | Binary | PG schema / role | HTTP (via gateway) | gRPC server | Produces (topic) | Consumes (group) |
|---|---|---|---|---|---|---|---|
| gateway | – (nginx) | `web` image | – | `:80` buyer, `:8081` backoffice, `:3000` queue admin, `:4020` api facade (dev/compose only) | – | – | – |
| identity | `identity`, `blocklist` (writer side) | `cmd/identity` | `identity` / `svc_identity` | `/v1/auth/*`, `/v1/me`, `/v1/me/account`, `/v1/me/password`, `/dev/*` | `dticket.identity.v1` | customer-state | – |
| catalog | `catalog`, `catalogadmin` (minus emails/risk), `media`, `htmlsafe` | `cmd/catalog` | `catalog` / `svc_catalog` | `/v1/events*`, `/v1/admin/*` (except emails, risk-flags) | `dticket.catalog.v1` | event-state, catalog.event | commerce.availability (group `catalog.availability`) |
| commerce | `orders`, `inventory`, `payments`, `guard`, `risk`, `idempotency`, `ratelimit`, `wr/apihealth` (publisher) | `cmd/commerce` (was `cmd/api`) | `commerce` / `svc_commerce` | `/v1/me/orders*`, `/v1/payments/*`, `/v1/shows/{id}/seats`, `/v1/admin/risk-flags*` | `dticket.commerce.v1` | commerce.order, commerce.payment, commerce.availability | catalog event-state (`commerce.catalog-projection`), customer-state (`commerce.customer-projection`), waitingroom session-state + revocation (`commerce.wr-projection`) |
| waiting-room | `wr/*` (unchanged split into queue-http / queue-controller) | `cmd/queue` (`WR_ROLE=http|controller`) | `waitingroom` / `svc_waitingroom` | `/wr/v1/*`, `/admin/v1/waiting-room/*`, `/internal/*` | – (none in phase 1) | session-state, revocation | commerce.order (`waitingroom.orders`), commerce.availability + catalog event-state (`waitingroom.availability`) |
| ticketing | `tickets` | `cmd/ticketing` | `ticketing` / `svc_ticketing` | – (health/metrics only) | – (port reserved) | ticketing.ticket | commerce.order (`ticketing`) |
| notification | `mail`, `catalogadmin/emails.go` → `notification/admin` | `cmd/notification` | `notification` / `svc_notification` | `/v1/admin/emails*` | – (port reserved) | notification.email | ticketing.ticket (`notification`) |

**Where risk, reporting, admin aggregation and audit live (decisions):**
- **Risk → commerce, in-process.** The risk gate (score ≥ `RISK_BLOCK_SCORE`) is step 6 of `POST /v1/me/orders`, and `EvaluatePaid` runs inside payments. Its rules read only commerce data (`orders`, `payment_attempt`, `ticket_type`, `risk_checkout_event`). A separate service would put a gRPC hop on the buy path. Admin routes `/v1/admin/risk-flags*` move from `catalogadmin/risk.go` to commerce (gateway route on :8081). The customer display join (`risk/risk.go:450,468`) reads `commerce.customer_proj`. "Chặn khách" calls `identity.v1.CustomerAdminService/BlockCustomer`.
- **Reporting → commerce `ReportService`.** Sales numbers (capacity, held, sold, revenue per ticket type and event) are computed where the counters live. Phase 1 has no reporting store.
- **Admin aggregation → catalog (backoffice BFF for `/v1/admin/*`).** The event workspace pages already talk to catalogadmin. Catalog composes the counters from `commerce.v1.ReportService/GetEventSales` (one batched call per page, 2 s deadline). If commerce cannot answer, catalog sends `held/sold/capacity: null` plus `details.degraded=true` in a 200 (admin only, documented in Task 16). Single-owner pages are not composed: emails go to notification and risk flags go to commerce, routed directly by the gateway.
- **Audit → per service, same transaction.** Each schema has its own `audit_log` (same columns as today), written in the transaction it describes. When an admin action crosses services, the gRPC metadata `x-dticket-actor` carries the staff actor, and the callee writes its own audit row (e.g. `INVENTORY_CAPACITY_SET` in commerce). Phase 1 has no central audit service. A future sink can consume `audit.recorded` events (topic reserved, not built).

---

## Global Constraints

### Versions (pin exactly; at Task 1 verify that each tag exists and is ≥ 2 weeks old, then record any patch bump here)
- Go 1.26 (as `go.work`), single module `github.com/dticket/backend`, `CGO_ENABLED=0` everywhere.
- Kafka image: `apache/kafka:4.4.0@sha256:833b867a9585a141da455dc2b57431c65cbccb27f11c91f694444cca9f777e0f` (KRaft, single broker in dev; pinned at Task 2: newest stable ≥ 2 weeks old on 2026-11-29, released 2026-10-22; the plan's 4.1.0 is superseded. Same image in `docker-compose.yml` and `testkit.KafkaImage`).
- Kafka client: `github.com/twmb/franz-go v1.22.3` (`pkg/kgo`) + `github.com/twmb/franz-go/pkg/kadm v1.20.0` (topic bootstrap) (pinned at Task 2: both released 2026-11-09; the plan's v1.18.1 / v1.15.0 are superseded). **Why franz-go and not segmentio/kafka-go:** pure Go, actively maintained, an idempotent producer by default (acks=all, sequence numbers: no broker-side duplicates on retry), cooperative-sticky consumer groups, explicit per-record commits (`DisableAutoCommit` + `CommitRecords`), and an admin API (kadm) in the same project. kafka-go has no idempotent producer and only coarse commit control. We need both for "publish-at-least-once, never lose, commit after effect".
- gRPC (pinned at Task 1, newest stable ≥ 2 weeks old on 2026-11-29): `google.golang.org/grpc v1.85.0`, `google.golang.org/protobuf v1.36.12`, `google.golang.org/genproto/googleapis/rpc v0.0.0-20261110000943-09e21b237f2c` (status details: `ErrorInfo`, `RetryInfo`), `protoc-gen-go v1.36.12`, `protoc-gen-go-grpc v1.6.2`, buf CLI `v1.75.0` (`make -C backend tools`: `go install …@<version>` into `backend/bin/tools`, gitignored; buf needs go ≥ 1.26.7, fetched by `GOTOOLCHAIN=auto`; local plugins only, no BSR network at generate time).
- Observability (pinned at Task 1): `go.opentelemetry.io/otel v1.47.0` (+ `sdk`, `exporters/otlp/otlptrace/otlptracegrpc v1.47.0`), `go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc v0.72.0`, `.../net/http/otelhttp v0.72.0`, OTLP exporter off unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set; `github.com/prometheus/client_golang v1.25.0`.
- Existing pins are unchanged: postgres 16-alpine, redis 7-alpine, nginx 1.27-alpine, SeaweedFS 3.97 digest, k6 `grafana/k6:0.54.0`, testcontainers-go v0.45.0.

### Ports (container port = host port unless noted; host ports bind 127.0.0.1)
| Process | HTTP (health, metrics, routes) | gRPC |
|---|---|---|
| gateway `web` | 80 (host 8080), 8081, 3000, **4020 = api facade** (the monolith's old route table: `/dev/*`, `/v1/*`, `/v1/admin/*`; e2e helpers and k6 `API` keep working) | – |
| identity | 4021 | 9021 |
| catalog | 4022 | 9022 |
| commerce | 4023 | 9023 |
| ticketing | 4024 | 9024 (reserved) |
| notification | 4025 | 9025 (reserved) |
| queue-http | 3000 (unchanged) | – |
| queue-controller | metrics on `WR_CONTROLLER_METRICS_PORT` 3100 | – |
| kafka | `kafka:9092` (PLAINTEXT, in network), host `127.0.0.1:19092` (EXTERNAL listener for tools), controller 9093 (internal only) | – |

gRPC ports are never published to the host in compose. Until Task 8 the monolith `cmd/api` keeps port 4020. From Task 8 it listens on 4023 (it is commerce + catalog until Task 12), and the gateway owns 4020.

### Schemas, roles, migrations
- Schemas: `identity`, `catalog`, `commerce`, `waitingroom`, `ticketing`, `notification`. `public` holds the legacy tables until their owner is extracted, and it is empty after Task 14.
- Roles: `svc_<schema>`, each with `USAGE, CREATE` on its own schema and DML on its own tables only. Migrations run as the owner `dticket`. The dev seed sets `LOGIN PASSWORD '<role>'`; prod provisions passwords separately. DSN per service: `DATABASE_URL=postgres://svc_commerce:...@postgres:5432/dticket?search_path=commerce` (pgx runtime param, so SQL stays unqualified).
- The legacy goose chain stays at `backend/migrations/*.sql` (`public.goose_db_version`). Each extraction adds one legacy migration that `CREATE SCHEMA`s, `ALTER TABLE … SET SCHEMA`s, moves enum types, creates the schema's own `outbox`/`inbox`/`job`/`periodic_lease` (explicit DDL, **not** `LIKE … INCLUDING ALL`, so that each schema owns its `outbox_seq` sequence), moves pending `job` rows of the moved queues, drops the cross-schema FKs and grants. Later per-service migrations go in `backend/migrations/<schema>/` with goose table `<schema>.goose_db_version`. `cmd/migrate -service=all|<schema>` runs legacy first, then the schema dirs in the order identity, catalog, commerce, waitingroom, ticketing, notification.
- The dev role `dticket` (e2e `psql`, tools) gets `ALTER ROLE dticket SET search_path = public, commerce, catalog, identity, waitingroom, ticketing, notification` (Task 4 fix round 1: **public first** while it holds the live `outbox`/`job`/`audit_log`; every service schema has empty tables of the same names). Each task that moves a service's tables out of public moves that schema in front of `public` in the same migration. Tables whose names repeat across schemas (`outbox`, `inbox`, `job`, `periodic_lease`, `audit_log`) must be schema-qualified in e2e and tools.
- **Cross-schema SQL is forbidden** once a service's role is in use. Grants needed during the transition are listed in the "Transitional grants" table, each with the task that revokes it. `TestServiceRolesIsolated` (Task 4) asserts that every role can read only its own schema, minus that table.

### Lock order (unchanged, projection rows replace catalog rows from Task 10)
```
sale_event → sale_show → orders → payment_attempt → customer_show_quota → hold
          → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id) → refund
```
`commerce.sale_event` and `commerce.sale_show` are the projection rows of catalog `event` and `show`. Holds lock them `FOR SHARE`. `ApplyEventState` and the inventory admin RPCs lock them `FOR UPDATE` under `lock_timeout 5s` (`ADMIN_BUSY_RETRY` on 55P03/57014, as `catalogadmin.lockEvent` does today). An outbox insert always comes **after** the aggregate row lock in its transaction (needed for per-key ordering, see the relay below).

### Kafka topics (`auto.create.topics.enable=false`; created by `cmd/kafkatopics`, which is idempotent and runs as compose one-shot `kafka-init`)
| Topic | Key | Events (outbox `type`) | Partitions dev / prod | Retention / cleanup | Producer |
|---|---|---|---|---|---|
| `dticket.commerce.order.v1` | orderId | `order.created`, `order.paid`, `order.cancelled`, `order.expired`, `order.late_payment_refunded`, `order.refunded`, `order.partially_refunded` | 6 / 12 | 7 d, delete | commerce |
| `dticket.commerce.payment.v1` | orderId | `refund.approved`, `refund.completed`, `refund.failed`, `payment.attempt_failed`, `payment.incident_opened` | 3 / 6 | 7 d, delete | commerce |
| `dticket.commerce.availability.v1` | showId | `inventory.availability` (state snapshot, `asOf` ms) | 3 / 6 | compact | commerce (periodic publisher, not outbox) |
| `dticket.catalog.event-state.v1` | eventId | `catalog.event.state` (full snapshot, `version`) | 3 / 6 | compact, `min.compaction.lag.ms=3600000` | catalog |
| `dticket.catalog.event.v1` | eventId | `catalog.event.cancelled`, `catalog.show.cancelled`, `catalog.event.sale_stopped`, `catalog.event.sale_resumed` (facts, for audit/consumers that want transitions) | 3 / 6 | 7 d, delete | catalog |
| `dticket.identity.customer-state.v1` | customerId | `identity.customer.state` (snapshot, `version`) | 3 / 6 | compact | identity |
| `dticket.ticketing.ticket.v1` | orderId | `tickets.issued` | 3 / 6 | 7 d, delete | ticketing |
| `dticket.notification.email.v1` | orderId | `email.sent`, `email.failed` (no consumer in phase 1) | 3 / 6 | 7 d, delete | notification |
| `dticket.waitingroom.session-state.v1` | queueId | `waitingroom.session.state` (snapshot, `epoch`+`version`) | 3 / 6 | compact | waiting-room |
| `dticket.waitingroom.revocation.v1` | queueId | `waitingroom.admission.revoked`, `waitingroom.customer.revoked` | 3 / 6 | 7 d, delete | waiting-room |
| `dticket.dlq.<group>.v1` | original key | the original record + headers `dt-dlq-topic`, `dt-dlq-partition`, `dt-dlq-offset`, `dt-dlq-error` | 1 / 3 | 30 d, delete | kafkax consumer |

Outbox types without a route (`inventory.hold.*`, `inventory.sold.*`) are marked `published_at = now(), topic = NULL` by the relay and are never sent. Dev replication factor is 1; prod uses RF 3 with `min.insync.replicas=2`.

### Consumer groups
| Group | Topics | Effect (one PG tx, then commit offset) | On repeated failure |
|---|---|---|---|
| `ticketing` | commerce.order | `order.paid` → `ticketing.order_snapshot` upsert + `inbox` + `jobs.Enqueue('tickets.issue', 'tickets.issue:'+orderId)`; refund/cancel types → `ticketing.order_state` | DLQ after 5 tries + `alert=P1` (missing tickets) |
| `notification` | ticketing.ticket | `tickets.issued` → `email_message` insert `ON CONFLICT (order_id) DO NOTHING` + `email.send` job | DLQ after 5 tries + `alert=P1` |
| `commerce.catalog-projection` | catalog.event-state | `ApplyEventState` (version guard) + transition jobs (`orders.cancel_show`) | **No DLQ: block the partition**, `alert=P1` (skipping a cancel = selling a cancelled show) |
| `commerce.customer-projection` | identity.customer-state | upsert `customer_proj` where `version < $new` | **Block**, `alert=P1` (skipping a block) |
| `commerce.wr-projection` | waitingroom.session-state, waitingroom.revocation | upsert `wr_queue` (version guard), insert `wr_revocation` (inbox) | **Block**, `alert=P1` |
| `waitingroom.orders` | commerce.order | `order.paid` → release the admission jti (Redis `ZREM` + PG `released_at`); `order.created/paid/expired/cancelled` → `waitingroom.carried_order` | DLQ after 5 tries (degrades to admission expiry ≤ 900 s) |
| `waitingroom.availability` | commerce.availability, catalog.event-state | `waitingroom.event_availability` upsert (asOf / version guard) | DLQ after 5 tries |
| `catalog.availability` | commerce.availability | `catalog.availability_proj` upsert (asOf guard) | DLQ after 5 tries |

Retry before DLQ or blocking: in place, 5 tries with waits of 100 ms, 500 ms, 2 s, 5 s between them (jitter ±20 %), on the same partition, so later records of that key wait (per-key order is kept). After the 5th failure a blocking group keeps retrying the record every 10 s forever and exports `dticket_kafka_consumer_blocked{group}=1`. `kafkax.ErrPermanent` (undecodable payload, unknown schema) skips the retries and goes straight to the DLQ, or blocks for no-DLQ groups. Replay: `cmd/kafkatopics dlq-replay -group <g> [-offset N]` re-publishes to the original topic. Consumers dedupe, so replay is always safe.

### Event envelope (Kafka record)
- Key = outbox `key` (the aggregate id named in the topic table). Value = protojson of the event message (`dticket.events.v1.*`), which is the same JSON stored in `outbox.payload`, so `payload->>` debugging still works.
- Headers: `dt-event-id` (outbox id, UUIDv7, the dedupe key), `dt-event-type`, `dt-aggregate`, `dt-schema` (proto full name), `dt-occurred-at` (RFC 3339 ms, `clock_timestamp()` at insert), `traceparent`, `tracestate`.
- Schema evolution: additive only inside `v1`. `buf breaking` runs against `main` with `FILE`-level rules. A breaking change needs a new message and a `.v2` topic.

### Outbox and relay (algorithm, since it is not determined by existing code)
- `outbox` columns (legacy + Task 3): `id uuid PK (v7)`, `seq bigint NOT NULL DEFAULT nextval('<schema>.outbox_seq')`, `aggregate text`, `key text NOT NULL`, `type text`, `payload jsonb`, `traceparent text NULL`, `created_at timestamptz DEFAULT now()`, `published_at timestamptz NULL`, `topic text NULL`; partial index `outbox_unpublished (seq) WHERE published_at IS NULL`; a statement-level `AFTER INSERT` trigger runs `pg_notify('<schema>_outbox','')`.
- Signature: `outbox.Add(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any) error`. All ~20 current call sites pass the key explicitly (orderId for `order.*`/`refund.*`/`payment.*`, eventId for catalog, customerId, queueId). `catalogadmin/repo.go:outbox` and `wr/adapters.InsertOrderEvent` are rewritten to call it.
- Relay (`internal/platform/outboxrelay`): one leader per schema, chosen by the `periodic_lease` row `outbox.relay` (lease 10 s, renewed every 3 s; on a lost lease the relay stops before its next batch). Loop:
  1. `SELECT id, seq, key, type, payload, traceparent, created_at FROM outbox WHERE published_at IS NULL ORDER BY seq LIMIT 500`.
  2. Route by type (table above). Produce **all routed records synchronously** (`ProduceSync`, idempotent producer, acks=all, delivery timeout 30 s).
  3. `UPDATE outbox SET published_at = now(), topic = r.topic FROM unnest(...) r WHERE outbox.id = r.id`.
  4. If the batch was full, loop at once. Otherwise wait for `LISTEN` or 200 ms.
  A crash between 2 and 3 republishes the batch: duplicates, never loss. Per-key order holds because same-key transactions are serialized by the aggregate row lock taken **before** the outbox insert, so their `seq` order equals commit order. Rows of different keys may commit out of `seq` order. The relay only reads committed rows and re-reads `published_at IS NULL`, so a late-committing row is published late but never skipped. (This fixes the `created_at` = transaction-start hazard that `PgOutboxSource` works around with a 30 s overlap window.)
- `outbox.cleanup` (hourly, existing `runner.Every`): delete rows `published_at < now() - 7 days`.
- `inbox(consumer text, event_id uuid, received_at timestamptz DEFAULT now(), PRIMARY KEY (consumer, event_id))` with cleanup after 14 days (longer than topic retention).

### Proto packages (repo root `proto/`, generated code committed under `backend/gen/`)
- Layout: `proto/buf.yaml` (lint `STANDARD`, breaking `FILE`), `proto/buf.gen.yaml` (local `protoc-gen-go`, `protoc-gen-go-grpc`, `out: ../backend/gen`, `paths=source_relative`), files `proto/dticket/<pkg>/v1/*.proto`, Go package `github.com/dticket/backend/gen/dticket/<pkg>/v1;<pkg>v1`.
- Packages and RPCs:
  - `dticket.common.v1`: `Money {int64 vnd}`, `Actor {string staff_id}`, `ErrorDetail` (documented reasons).
  - `dticket.identity.v1`:
    - `ProfileService.GetBuyerProfile(GetBuyerProfileRequest{customer_id}) → BuyerProfile{customer_id, status, phone_verified, full_name, email, phone, version}`
    - `ProfileService.BatchGetCustomers(BatchGetCustomersRequest{customer_ids ≤ 200}) → {repeated CustomerSummary{customer_id, status, full_name, email_masked, phone_masked}}`
    - `CustomerAdminService.BlockCustomer(BlockCustomerRequest{customer_id, reason, actor}) → {previous_status}`, `UnblockCustomer(UnblockCustomerRequest{customer_id, restore_status, actor}) → {}`, `ListLockedCustomers(ListLockedCustomersRequest{page_token, page_size ≤ 5000}) → {customer_ids, next_page_token}`
  - `dticket.catalog.v1`: `CatalogQueryService.GetEventState(GetEventStateRequest{event_id}) → dticket.events.v1.EventState`, `ListEventStates(ListEventStatesRequest{page_token, page_size ≤ 200, updated_since}) → {states, next_page_token}` (projection rebuild).
  - `dticket.commerce.v1`:
    - `SaleControlService.ApplyEventState(dticket.events.v1.EventState) → {applied_version, already_applied}`
    - `InventoryAdminService.SetCapacity(SetCapacityRequest{ticket_type_id, capacity, inventory_buckets?, actor}) → TicketTypeInventory`, `MaterializeSeats(MaterializeSeatsRequest{show_id, seats[], sections[], view_box, actor}) → {count}`, `AssignSeats(AssignSeatsRequest{show_id, seat_ids, ticket_type_id?, block, actor}) → {updated}`, `DeleteTicketType(DeleteTicketTypeRequest{ticket_type_id, actor}) → {}`, `CountCommittedSeatsByVenue(…{venue_id}) → {held, sold}`, `GetInventory(GetInventoryRequest{show_ids}) → {repeated TicketTypeInventory}`
    - `ReportService.GetEventSales(GetEventSalesRequest{event_ids ≤ 200}) → {repeated EventSales}`
    - `OrderQueryService.GetOrderStatus(GetOrderStatusRequest{order_id}) → {status, event_id}`
  - `dticket.events.v1`: `OrderCreated`, `OrderPaid` (with `OrderSnapshot`), `OrderCancelled`, `OrderExpired`, `OrderRefunded`, `RefundEvent`, `PaymentEvent`, `EventState`, `CatalogFact`, `CustomerState`, `TicketsIssued`, `EmailEvent`, `SessionState`, `Revocation`, `Availability`.
- `make -C backend proto` = `buf lint && buf generate`. `make -C backend proto-check` = `buf lint && buf breaking --against '../.git#branch=main,subdir=proto' && buf generate && git diff --exit-code gen/`.

### gRPC rules
- Deadlines (client side, always set; the server rejects a missing deadline in non-dev with `INVALID_ARGUMENT`): profile and status reads 300 ms; `ListLockedCustomers` 1 s; `GetEventState`/`ListEventStates` 2 s; `GetEventSales`/`GetInventory` 2 s; `ApplyEventState` and every `InventoryAdminService` write 6 s (server `lock_timeout 5s` + margin).
- Retries: only on idempotent reads (`Get*`, `List*`, `BatchGet*`, `CountCommittedSeatsByVenue`, `GetOrderStatus`), via service config `retryPolicy {maxAttempts 3, initialBackoff 50ms, maxBackoff 200ms, backoffMultiplier 2, retryableStatusCodes [UNAVAILABLE]}`. Writes are never retried automatically: `ApplyEventState` has the Kafka backstop, and the admin retries a failed admin write by hand.
- Interceptors (`platform/grpcx`, order): recovery → otel → deadline check → caller identity → authz allowlist → logging (method, code, duration, caller) → error mapping.
- Auth between services: dev/compose run plaintext on the internal network (gRPC ports unpublished). The caller sends `x-dticket-caller: <service>` and `x-dticket-actor` (admin calls). Prod runs mTLS (`GRPC_TLS_CERT/KEY/CA`, SAN = service name). The allowlist interceptor checks the **cert SAN** in prod and the header in dev (dev only logs mismatches; prod rejects with `PERMISSION_DENIED`). Allowlist file `backend/internal/platform/grpcx/authz.go` (`map[fullMethod][]caller`), e.g. `SaleControlService/*` ← catalog; `InventoryAdminService/*` ← catalog; `ReportService/*` ← catalog; `OrderQueryService/*` ← notification; `ProfileService/*` ← commerce, catalog, notification, waiting-room; `CustomerAdminService/*` ← commerce (risk), waiting-room (admin block).
- Buyer JWT: identity signs (Ed25519, unchanged claims plus `cv` = customer state version). Every service verifies through `platform/jwks` (cache max-age 5 min, refetch on unknown `kid` at most once per 30 s, stale-if-error 1 h). No per-request gRPC to identity. Staff auth stays `STAFF_AUTH_MODE` (mock `X-Dev-Staff` in dev), mounted in catalog, commerce (risk routes) and notification (email routes).

### Error mapping (gRPC status ↔ HTTP code used today)
The server returns `status.WithDetails(&errdetails.ErrorInfo{Reason: <HTTP code string>, Domain: "dticket", Metadata: {"details": <json>}}, &errdetails.RetryInfo{RetryDelay})`. The client's `grpcx.HTTPError(err) (status int, code, msg string, details map[string]any, retryAfter time.Duration)` uses **Reason first** (the table below gives its HTTP status), then the gRPC code.

| gRPC code | Reasons (HTTP status) |
|---|---|
| `INVALID_ARGUMENT` | `VALIDATION_FAILED` (400/422 per today's route), `BAD_REQUEST` 400, `IDEMPOTENCY_KEY_REQUIRED` 400 |
| `NOT_FOUND` | `NOT_FOUND`, `EVENT_NOT_FOUND`, `SHOW_NOT_FOUND`, `ORDER_NOT_FOUND` 404 |
| `ALREADY_EXISTS` | `SLUG_TAKEN`, `ACTIVE_ORDER_EXISTS` 409 |
| `FAILED_PRECONDITION` | 409: `SALES_CLOSED`, `CAPACITY_BELOW_COMMITTED`, `BUCKETS_CHANGE_NEEDS_EMPTY`, `SEATMAP_IN_USE`, `EVENT_NOT_DRAFT`, `EVENT_NOT_EDITABLE`, `INVALID_STATE_TRANSITION`, `ORDER_NOT_PENDING`, `ORDER_NOT_PAID`, `EMAIL_QUEUED`, `COVER_REQUIRED`, `HOLD_ABOUT_TO_EXPIRE`, `PAYMENT_ATTEMPT_FAILED` |
| `ABORTED` | `IDEMPOTENCY_IN_PROGRESS` 409 |
| `UNAUTHENTICATED` | `UNAUTHENTICATED` 401 |
| `PERMISSION_DENIED` | `ACCOUNT_BLOCKED`, `PHONE_NOT_VERIFIED`, `BOT_CHECK_FAILED`, `ADMISSION_INVALID` 403 |
| `RESOURCE_EXHAUSTED` | `RATE_LIMITED` 429 (+`Retry-After`) |
| `UNAVAILABLE` | `SERVICE_UNAVAILABLE`, `INVENTORY_BUSY` (Retry-After 1), `ADMIN_BUSY_RETRY` (Retry-After 2), `MEDIA_UNAVAILABLE`, `PAYMENT_PROVIDER_UNAVAILABLE` (502) 503 |
| `DEADLINE_EXCEEDED` | → 503 `SERVICE_UNAVAILABLE`, `Retry-After: 1` |
| `INTERNAL`, `UNKNOWN`, `DATA_LOSS`, `UNIMPLEMENTED` | → 500 `INTERNAL` |

Rows added at Task 1 (codes the handlers render that the table above did not list; found by `TestErrorReasonsMapped`): `INVALID_ARGUMENT`: `IDEMPOTENCY_KEY_REUSED` 422, `INVALID_SIGNATURE` 400, `PAYLOAD_TOO_LARGE` 413, `UNSUPPORTED_MEDIA_TYPE` 415; `PERMISSION_DENIED`: `CROSS_SITE_REQUEST` 403; `UNAVAILABLE`: `BOT_CHECK_UNAVAILABLE` 503; `UNIMPLEMENTED`: `METHOD_NOT_ALLOWED` 405. `IDEMPOTENCY_IN_PROGRESS` defaults to Retry-After 1 (as today). The exact HTTP status travels in `ErrorInfo.metadata["http_status"]` (`grpcx.ErrorStatus`), so a route's 422 `VALIDATION_FAILED` stays 422.

`api.RenderGRPCError(w http.ResponseWriter, err error)` writes the envelope. A reason missing from the table is a test failure (`TestErrorReasonsMapped` scans `RenderError` literals in `internal/**`).

### Latency budget (the hot path gains no synchronous hop)
- `POST /v1/me/orders`: gateway → commerce only. Synchronous dependencies after the split are the same as today: Redis (rate limit, guard van 2), commerce PG (idempotency, risk score, customer projection, hold tx), Turnstile (external, unchanged). **No gRPC.** BuyerAuth verifies the JWT with the cached JWKS (same Ed25519 cost as today's in-process key). The customer check reads `commerce.customer_proj` (same cost as today's `customer` read). The guard's show→event lookup and PG fallbacks read commerce projections.
- The only conditional synchronous hop: `customer_proj` missing, or older than the token's `cv` claim → `ProfileService.GetBuyerProfile` (300 ms deadline), and the result is upserted into the projection. This happens only for a buyer whose identity change happened within relay lag (≈ < 1 s) of the order. `dticket_customer_proj_fallback_total` must be < 0.1 % of orders on k6.
- `POST /v1/me/orders/{id}/payments`, IPN, return: commerce only.
- Gates: k6 `wr-checkout` hold p95 ≤ 50 ms locally (baseline 44.7 ms, `docs/benchmarks/2026-11-27-checkout-local.md`) and no more than 10 % above the previous task's run. Relay lag p99 < 500 ms (`dticket_outbox_oldest_pending_seconds`), projection apply p99 < 1 s.

### Startup flags (env, validated in each `LoadConfig`; flipping = restart; old value removed in Task 17)
| Flag | Values (default after its task) | Task |
|---|---|---|
| `TICKETING_MODE` | `inprocess` \| `kafka` (kafka) | 5 |
| `NOTIFICATION_MODE` | `inprocess` \| `kafka` (kafka) | 5, 6 |
| `CUSTOMER_SOURCE` | `table` \| `projection` (projection) | 7 |
| `IDENTITY_MODE` | `inprocess` \| `remote` (remote) | 8 |
| `SALE_STATE_SOURCE` | `catalog` \| `projection` (projection) | 10 |
| `INVENTORY_ADMIN` (catalog) | `inprocess` \| `grpc` (grpc) | 11 |
| `AVAILABILITY_SOURCE` (catalog, waiting-room) | `tables` \| `projection` (projection) | 11, 13 |
| `WR_ORDER_EVENTS` | `outbox` \| `kafka` (kafka) | 13 |
| `GUARD_QUEUE_SOURCE` | `wrpg` \| `projection` (projection) | 14 |

### Ship gate (every task; a task is not done until all of it is green)
```
cd backend && make lint && make test && make test-int && make proto-check      # proto-check from Task 1
pnpm test:invariants
pnpm dev            # dev stack (host processes; every extracted service added to the dev script in its task)
pnpm e2e            # Playwright projects waiting, web, admin
# stop pnpm dev
pnpm full:down -v && pnpm full:up && pnpm dev:seed-seated
pnpm e2e:checkout
pnpm e2e:security
pnpm full:down
pnpm load:stack && CAPACITY=200 pnpm load wr-checkout; pnpm load:stop    # k6 smoke: sold = capacity, invariants empty, hold p95 ≤ 50 ms
```
Every new binary is added in the same task to `package.json` `dev` (concurrently), the `full` compose profile, and `tools/loadtest/wr/run-stack.sh` + `docker-compose.bench.yml` (Kafka included from Task 2), so all three stacks stay runnable.

---

## Cross-module SQL today and how each read or write is replaced

| # | Where (file:line) | Reads / writes | Owner after split | Replacement | Task |
|---|---|---|---|---|---|
| 1 | `catalog/salelock.go` `LockForSale` | `show`, `event` FOR SHARE | catalog | `commerce.sale_event`/`sale_show` projection, same lock order | 10 |
| 2 | `orders/create.go:99,107` `readShow` | `show JOIN event`, `ticket_type` names | catalog | projection (`hold_ttl_seconds`, limits, slug, ticket type names) | 10 |
| 3 | `orders/repo.go:127` `LoadView` | `orders JOIN event` (slug) | catalog | `sale_event.slug` projection | 10 |
| 4 | `orders/repo.go:143` | `order_item JOIN ticket_type` | commerce (ticket_type inventory row) | stays local (commerce owns `ticket_type`) | – |
| 5 | `orders/handler.go:147` `phoneVerified` | `customer` (status, phone_verified, name, email, phone) **hot path** | identity | `commerce.customer_proj` + gRPC `GetBuyerProfile` on miss/stale | 7 |
| 6 | `orders/cancel_consumer.go:69–124,167` | `outbox` (catalog events), `waiting_room_outbox_cursor`, `show` by event | catalog / waiting-room | projection transitions enqueue `orders.cancel_show` jobs; cursor table not used by commerce | 10 |
| 7 | `payments/apply.go:351` | `show.starts_at` | catalog | `sale_show.starts_at` | 10 |
| 8 | `tickets/issue.go:82,101,165` | `order_item JOIN ticket_type`, `orders.buyer_email`, `orders JOIN show JOIN event JOIN venue` | commerce / catalog | `order.paid` carries `OrderSnapshot` (items, labels, buyer email, event/show/venue display); ticketing reads its own `order_snapshot` | 5 |
| 9 | `tickets` → `orders.LockOrder` + PAID check | `orders` FOR UPDATE | commerce | `ticketing.order_state` from order events (same partition: refund after paid is seen in order) | 5 |
| 10 | `catalogadmin/emails.go:44,87,116,133,148` | `email_message JOIN orders`, `ticket` codes | notification / commerce / ticketing | notification owns routes; `email_message` gains `event_id`, `ticket_codes text[]` from `tickets.issued`; resend checks `OrderQueryService.GetOrderStatus` | 6 |
| 11 | `risk/risk.go:293,345,356,365` | `ticket_type`, `orders`, `payment_attempt` | commerce | local (risk in commerce) | – |
| 12 | `risk/risk.go:450,468` | `risk_flag JOIN customer` | identity | `JOIN customer_proj` | 7 |
| 13 | `blocklist/blocklist.go:87,151` | `customer` locked set / status | identity | `LockedSource` interface: commerce → `customer_proj`; waiting-room → `ListLockedCustomers` (every 2 s, keep last set on error) | 8 |
| 14 | `wr/pg/admin.go:283–319` | `UPDATE customer`, `UPDATE session` (block / unblock) | identity | `CustomerAdminService.BlockCustomer/UnblockCustomer` (identity sets the Redis marker too) | 8 |
| 15 | `catalog/repo.go:90,175` | `ticket_type` price/counters, `ticket_type_bucket` | commerce (counters) | prices from `catalog.ticket_type` (definition); `available` from `catalog.availability_proj` | 11 |
| 16 | `catalog/repo.go:260` `GET /v1/shows/{id}/seats` | `show_seat`, `show_section`, `show.seatmap_view_box` | commerce | route moves to commerce; `show_section` and the view box move to commerce (written by `MaterializeSeats`) | 11 |
| 17 | `catalogadmin/capacity.go:31–108` | `ticket_type`, `ticket_type_bucket` FOR UPDATE, delete/insert buckets | commerce | `InventoryAdminService.SetCapacity` | 11 |
| 18 | `catalogadmin/handler.go:899–1043` | `ticket_type` insert/patch/delete with counters | catalog def + commerce inventory | definition in `catalog.ticket_type`; inventory row created by projection on first sight (`initial_capacity`, `inventory_buckets`); delete → `DeleteTicketType` first | 11 |
| 19 | `catalogadmin/seats.go:56,82,86,256–464` | `show_seat` materialize/assign/block, counts, seat delete guarded by `show_seat` | commerce | `MaterializeSeats`, `AssignSeats`, `CountCommittedSeatsByVenue`; FK `show_seat.seat_id → seat` dropped (show_seat is a copy), so seat delete no longer needs the `NOT EXISTS` | 11 |
| 20 | `catalogadmin/repo.go:169–284`, `handler.go:478` | held/sold/capacity sums for admin pages | commerce | `ReportService.GetEventSales` / `GetInventory` (admin BFF) | 11 |
| 21 | `catalogadmin/repo.go:413` | `INSERT INTO outbox` (shared table) | catalog | `catalog.outbox` via `outbox.Add` | 9 |
| 22 | `catalogadmin/risk.go` routes | `risk_flag` | commerce | routes move to commerce | 11 |
| 23 | `guard/queues.go:132` | `show JOIN event` (event id, slug) | catalog | `sale_show`/`sale_event` projection | 10 |
| 24 | `guard/queues.go` (`wrpg.NewRepo` Resolve), `guard/state.go:87`, `guard/revocation.go:244,248` | `waiting_room_session`, `_revocation`, `_admission` (Redis-down fallbacks, Resolve) | waiting-room | `commerce.wr_queue`, `commerce.wr_revocation` from waiting-room events | 14 |
| 25 | `wr/adapters/order_events.go` `PgOutboxSource` | `outbox` (order.paid) `JOIN waiting_room_admission/session` | commerce | Kafka `waitingroom.orders` consumer; jti release by `admissionJti` | 13 |
| 26 | `wr/pg/repo.go:549` `CarriedOrders` | `hold JOIN orders` | commerce | `waitingroom.carried_order` from `order.created` (needs `eventId`, `admissionJti`, `holdExpiresAt` in payload) and removal on paid/expired/cancelled | 13 |
| 27 | `wr/adapters/event_availability_pg.go:51–62` | `event`, `show`, `ticket_type`, buckets, `show_seat` | catalog + commerce | `waitingroom.event_availability` from availability + event-state topics | 13 |
| 28 | `wr/pg` audit + `catalogadmin` audit | shared `audit_log` | each | per-schema `audit_log` | 9, 14 |
| 29 | `jobs`, `periodic_lease`, `idempotency_key` | shared | each | per-schema copies; pending rows moved by queue name | 4–14 |
| 30 | e2e / tools: `security.spec.ts:358,366` (`UPDATE customer`), `sec.ts:313`, `ch16-18.spec.ts:87,109,143`, `analyze.mjs:178`, `tools/dev/order-paid.ts:24` | direct SQL on moved tables | – | qualified names; `UPDATE customer` → dev route `POST /dev/customers/{id}/status` (identity, DevEnv only, emits state); `order-paid.ts` inserts into `commerce.outbox` with `key` | 4, 8, 12, 13 |

**Shared Redis (sanctioned exception, documented, not removed in phase 1):** the guard (commerce) runs waiting-room Lua and reads per-queue keys (`guard/lua`, `wr/core/keys.go`). Commerce publishes route health for the controller's brake (`wr/apihealth`). Moving van 2 behind gRPC would add a hop on the buy path. Task 14 moves the key builders and shared scripts into `internal/contracts/wrredis` (owned by waiting-room, golden-tested on both sides) so that the contract is explicit.

### Transitional grants (each revoked in the named task; `TestServiceRolesIsolated` has an explicit allow-list that shrinks)
| Role | Grant | Why | Revoked in |
|---|---|---|---|
| `svc_waitingroom` (still `dticket` role until Task 14) | SELECT `commerce.outbox`, `commerce.hold`, `commerce.orders` | order.paid poll (#25), carried (#26) | 13 |
| `svc_waitingroom` | SELECT `catalog.event/show/ticket_type`, `commerce.ticket_type/ticket_type_bucket/show_seat` | status.events availability (#27) | 13 |
| `svc_commerce` | SELECT `waitingroom.waiting_room_session/_revocation/_admission` | guard fallbacks (#24) | 14 |
| `svc_waitingroom` | UPDATE `identity.customer`, `identity.session` | none after Task 8 (#14); listed so the test proves it is gone | 8 |

---

## Stop-sale / cancel consistency rule

**Today:** an admin cancel, pause or stop-sale takes `event` (then `show`) `FOR UPDATE`. Holds take them `FOR SHARE`. So the admin write waits for every hold transaction in flight, and every hold that starts after the admin commit sees the new state. Nothing slips through.

**After Task 10:**
1. The catalog admin transaction commits the change, bumps `event.state_version`, and writes `catalog.event.state` (full snapshot) to `catalog.outbox`.
2. Before answering, the same handler calls `commerce.SaleControlService/ApplyEventState(snapshot)` (6 s deadline). Commerce runs the same apply as the Kafka consumer: `sale_event` `FOR UPDATE` (lock_timeout 5 s) → `sale_show` `FOR UPDATE` → ticket types ↑ id, `UPDATE … WHERE version < $v`. In the same transaction it enqueues `orders.cancel_show` jobs for each show that turned CANCELLED (dedupe `cancel:<showId>`). The apply waits for holds in flight, and every hold after it sees the new state.
3. Kafka (`commerce.catalog-projection`) delivers the same snapshot later. Its apply is a no-op (`already_applied`).

**What is preserved:** the guarantee holds **relative to the commerce apply**. When the staff member sees 200, the state is applied in commerce, so "every later hold sees it" is true from the admin's point of view. Inventory itself never moved (all counters and locks are local to commerce), so overselling stays impossible.

**What weakens (honest):**
- Between the catalog commit and the commerce apply (normally a few ms; up to 6 s; unbounded if commerce is unreachable from catalog but still reachable from buyers, a partial partition), holds and payments can still pass against the old state.
  - Cancel: the `orders.cancel_show` job runs after the apply under the projection lock, so it also catches orders created in that window. They are cancelled (pending) or refunded `SALE_CANCELLED` (paid). No order is lost, but a buyer can briefly hold or pay for a cancelled show and then get it reversed. Today that cannot happen.
  - Stop-sale: holds in the window succeed, as if they had arrived just before the stop.
- If the push fails, catalog has already committed and still answers 200 (catalog is the source of truth) with `details.propagation = "pending"` and a WARN log. The Kafka backstop applies within relay lag once commerce is reachable. `dticket_projection_drift` (Task 9's comparator) alerts if a version stays unapplied for > 30 s.
- Price and ticket-type pause changes follow the same rule (today they are atomic with the event lock).

---

## Review Focus

1. **Lost or duplicate events:** a crash between produce and `published_at`, relay leader handover, out-of-`seq` commits, consumer crash between effect and offset commit, DLQ replay. Every consumer dedupes (inbox or version), and nothing skips an unpublished row (Tasks 3, 5, 13 tests).
2. **Ordering per order:** every `order.*` record is keyed `orderId` on one topic, and the outbox insert follows the `orders` row lock. Ticketing must see `order.refunded` after `order.paid`, and the waiting room must never release on a stale `order.paid`. Per-partition sequential handling, with retries in place (no reordering through the DLQ for blocking groups).
3. **Partial failures during a split:** dual-path windows (flag flips, in-flight `job` rows moved between schemas, `tickets.issue` enqueued by both paths), and catalog commit + failed commerce push. Every side effect is idempotent on its natural key (`ticket.order_item_id`, `email_message.order_id`, `refund_auto_uq`, projection version).
4. **Auth between services:** the gRPC allowlist (cert SAN in prod, header in dev), `x-dticket-actor` on admin calls only, no buyer JWT forwarded over gRPC, JWKS cache behaviour on key rotation and on identity being down (stale-if-error).
5. **Hot path latency:** `POST /v1/me/orders` and payment routes make no gRPC call except the documented `customer_proj` miss/stale fallback (measured, < 0.1 %). Guard, LockForSale and the customer check read local projections. k6 hold p95 ≤ 50 ms at every task.

---

## Risks and rollback per step

| Step | Main risk | Rollback |
|---|---|---|
| 1 Infra (Tasks 1–4) | outbox schema change on the hot path (extra columns, trigger); role/grant mistakes block a process at startup | the relay can be disabled (`OUTBOX_RELAY=off`, rows accumulate, nothing reads them yet); grants: `backend/migrations/ops/grant-all-dev.sql` restores the monolith role |
| 2 Ticketing + notification (5–6) | tickets or mail not issued if Kafka or the relay stalls (today it is a same-tx job) | `TICKETING_MODE=inprocess` / `NOTIFICATION_MODE=inprocess`: payments enqueues `tickets.issue` again, and idempotency makes double issue a no-op; gateway route for `/v1/admin/emails` back to the monolith |
| 3 Identity (7–8) | stale `customer_proj` lets a just-blocked buyer hold (until projection apply; the Redis marker still blocks at BuyerAuth); JWKS outage | `CUSTOMER_SOURCE=table` + transitional grant `svc_commerce SELECT identity.customer`; `IDENTITY_MODE=inprocess` remounts identity routes in the monolith; gateway route flip |
| 4 Catalog (9–12) | stop-sale/cancel weakening (above); projection drift; ticket_type split migration; availability staleness in public pages | `SALE_STATE_SOURCE=catalog` (needs grant `svc_commerce SELECT catalog.event, catalog.show`, script `ops/grant-catalog-to-commerce.sql`); `INVENTORY_ADMIN=inprocess` only **before** Task 12 moves tables; after Task 12 rollback = redeploy the previous images + `ops/` grants (the schema move itself stays; it is metadata only) |
| 5 Waiting room (13–14) | slot release depends on Kafka: a stalled consumer keeps buyers out of the checkout until admission expiry (≤ 900 s) | `WR_ORDER_EVENTS=outbox` (PgOutboxSource kept, grant restored); `GUARD_QUEUE_SOURCE=wrpg` |
| 6 Gateway / packaging (15) | route table mistakes (`/v1/me` vs `/v1/me/orders`) | nginx config is versioned per task; the facade on :4020 keeps the old table for tools |
| 7 Docs (16), cleanup (17) | deleting a fallback still needed | Task 17 only after 14 days green in staging, every flag at its new value |

---

## Tasks

Commit ids: this plan is `GO-API-77`. Tasks are `GO-API-78` … `GO-API-94`, one commit per task, each passing the full ship gate.

### Task 1: proto/buf skeleton and shared gRPC, health, metrics, tracing libraries
**Files:**
- Create: `proto/buf.yaml`, `proto/buf.gen.yaml`, `proto/dticket/common/v1/common.proto`, `proto/dticket/health/README.md` (we use `grpc.health.v1`), `backend/gen/dticket/common/v1/*.pb.go`
- Create: `backend/internal/platform/grpcx/{server.go,client.go,errors.go,authz.go,metadata.go}`, `backend/internal/platform/health/health.go`, `backend/internal/platform/metrics/metrics.go`, `backend/internal/platform/tracing/tracing.go`
- Modify: `backend/Makefile` (`proto`, `proto-check`, `tools` targets), `backend/go.mod`, `backend/internal/api/server.go` (`/readyz`, `/metrics`, otelhttp), `backend/cmd/api/main.go`, `backend/cmd/queue/main.go` (tracing init, metrics)

**Interfaces:**
- `grpcx.NewServer(o ServerOptions{Name string; Log *slog.Logger; Authz map[string][]string; TLS *tls.Config}) *grpc.Server` (registers `grpc.health.v1`, reflection in dev only)
- `grpcx.Dial(ctx, target string, o ClientOptions{Caller string; TLS *tls.Config; RetryReads []string}) (*grpc.ClientConn, error)`
- `grpcx.Error(reason string, httpDetails map[string]any, retryAfter time.Duration) error`; `grpcx.HTTPError(err error) (int, string, string, map[string]any, time.Duration)`; `api.RenderGRPCError(w, err)`
- `health.New(checks ...health.Check) *health.Registry`; `(*Registry).Liveness() http.Handler`, `.Readiness() http.Handler`, `.GRPC(*grpc.Server)`
- `metrics.Handler() http.Handler`. The existing in-memory counters are exported: `dticket_inventory_check_violations_total`, `dticket_reconcile_violations_total`, `dticket_ipn_signature_invalid_total`, `dticket_risk_eval_dropped_total`, `dticket_ratelimit_fail_open_total`
- `tracing.Init(ctx, service string) (shutdown func(context.Context) error, err error)`

**Tests:**
- `grpcx`: `TestErrorRoundTrip` (each reason in the mapping table → status → `HTTPError` gives the same HTTP status, code and details, and `Retry-After` from `RetryInfo`), `TestErrorReasonsMapped` (scans `RenderError(` literals under `internal/` and fails on an unmapped code), `TestDeadlineRequired` (non-dev server rejects a missing deadline), `TestRetryOnlyReads` (fake server returns UNAVAILABLE: a `Get*` call is attempted 3 times, a write once), `TestAuthzDenied` (unknown caller → PERMISSION_DENIED in prod mode, allowed + logged in dev mode)
- `health`: `TestReadinessFailsOnCheck`
- `api`: `TestMetricsEndpoint` (`/metrics` exposes the 5 counters), `TestTraceparentPropagated`

**Commit:** `GO-API-78 feat(platform): proto/buf, grpc server/client, health, metrics, tracing`

### Task 2: Kafka in compose and the kafkax producer/consumer library
**Files:**
- Modify: `docker-compose.yml` (service `kafka` `apache/kafka:4.1.0@sha256:…`, env `KAFKA_NODE_ID=1`, `KAFKA_PROCESS_ROLES=broker,controller`, listeners `PLAINTEXT://:9092,CONTROLLER://:9093,EXTERNAL://:19092`, advertised `PLAINTEXT://kafka:9092,EXTERNAL://localhost:19092`, `KAFKA_AUTO_CREATE_TOPICS_ENABLE=false`, `KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR=1`, healthcheck `kafka-broker-api-versions.sh`; service `kafka-init` (BIN `kafkatopics`, one-shot, `depends_on: kafka: service_healthy`); always on, like postgres/redis), `tools/loadtest/wr/docker-compose.bench.yml`
- Create: `backend/cmd/kafkatopics/main.go` (`ensure` from `backend/internal/platform/kafkax/topics.go`, `dlq-replay`), `backend/internal/platform/kafkax/{producer.go,consumer.go,headers.go,topics.go,inbox.go}`, `backend/internal/testkit/kafka.go` (`StartKafka(t) (brokers string)`, generic container `apache/kafka:4.1.0`, KRaft env)
- Modify: `.env.example` (`KAFKA_BROKERS=localhost:19092`), `backend/internal/api/config.go` (`KafkaBrokers`)

**Interfaces:**
- `kafkax.NewProducer(c ProducerConfig{Brokers []string; ClientID string; Log *slog.Logger}) (*Producer, error)`; `(*Producer).PublishSync(ctx, msgs []Message) error`; `Message{Topic, Key string; Value []byte; Headers map[string]string}`
- `kafkax.NewConsumer(c ConsumerConfig{Brokers []string; Group string; Topics []string; DLQ bool; Blocking bool; Handle func(ctx context.Context, r Record) error; Log *slog.Logger}) (*Consumer, error)`; `(*Consumer).Run(ctx) error`; `kafkax.ErrPermanent`
- `kafkax.Inbox(ctx, tx pgx.Tx, consumer, eventID string) (fresh bool, err error)`
- `kafkax.Topics` (the topic table above as data: name, partitions dev/prod, config); `kafkax.EnsureTopics(ctx, adm *kadm.Client, env string) error`

**Tests (int, `StartKafka`):**
- `TestPublishSyncOrderedPerKey` (1 000 records over 50 keys arrive in per-key order)
- `TestConsumerCommitsAfterHandler` (handler fails once, then the consumer restarts: the record is redelivered, none lost)
- `TestConsumerRetryThenDLQ` (5 failures → record on `dticket.dlq.<g>.v1` with the 4 `dt-dlq-*` headers, offset committed)
- `TestBlockingConsumerNeverSkips` (Blocking=true: the failing record is retried, later records of the same partition are not handled, and `dticket_kafka_consumer_blocked`=1)
- `TestInboxDedupes`, `TestEnsureTopicsIdempotent` (second run makes no change and does not fail), `TestTraceHeadersInjected`

**Commit:** `GO-API-79 feat(infra): kafka (KRaft) in compose, kafkax producer/consumer, topic bootstrap`

### Task 3: Outbox v2 and the in-process relay (monolith first)
**Files:**
- Create: `backend/migrations/00017_outbox_relay.sql` (`outbox_seq` sequence, columns `seq`, `key`, `traceparent`, `published_at`, `topic`; backfill `key` from `payload->>'orderId'` / `'eventId'` / `aggregate`; existing rows get `published_at = now()` so they are not replayed; partial index; notify trigger; `inbox` table), `backend/internal/platform/outboxrelay/relay.go`, `proto/dticket/events/v1/{order,payment,catalog,identity,ticketing,notification,waitingroom,availability}.proto` (+ gen)
- Modify: `backend/internal/outbox/outbox.go` (`Add(ctx, tx, aggregate, key, typ, payload)`, stores `traceparent` from ctx, `clock_timestamp()` for `dt-occurred-at`), every call site listed under "Outbox and relay", `catalogadmin/repo.go:outbox` (delegate), `wr/adapters/order_events.go:InsertOrderEvent`, `cmd/api/main.go` (run the relay with `Routes` for the commerce + catalog types; `outbox.cleanup` periodic)

**Interfaces:**
- `outboxrelay.New(o Options{Pool *pgxpool.Pool; Producer *kafkax.Producer; Routes map[string]string /* type → topic, "" = drop */; Schema string; Holder string; Log *slog.Logger}) *Relay`; `(*Relay).Run(ctx) error`
- Metrics `dticket_outbox_pending{schema}`, `dticket_outbox_oldest_pending_seconds{schema}`, `dticket_relay_published_total{topic}`

**Tests (int):**
- `TestRelayPublishesInSeqOrderPerKey` (two concurrent tx on the same `orders` row: Kafka order = commit order)
- `TestRelayLateCommitNotSkipped` (tx A gets seq 10 and commits after tx B with seq 11 has been published: A is still published)
- `TestRelayCrashBeforeMarkRepublishes` (kill after produce: the record is published twice with the same `dt-event-id`, and `published_at` is set once)
- `TestRelaySingleLeader` (two relays, one lease: one publishes; lease expiry → the other takes over within 13 s)
- `TestUnroutedTypesDropped` (`inventory.hold.created` → `published_at` set, `topic` NULL)
- `TestOutboxAddAfterLock` (static check: each `outbox.Add` call site is preceded by `LockOrder`/`lockEvent`/row `UPDATE` in the same function; a golden list of call sites)
- `PgOutboxSource` tests still green (the waiting room still polls, unchanged)

**Commit:** `GO-API-80 feat(outbox): keyed outbox with seq, relay to kafka, event protos`

### Task 4: Schemas, service roles, per-schema migrations
**Files:**
- Create: `backend/migrations/00018_schemas_roles.sql` (`CREATE SCHEMA` ×6, `CREATE ROLE svc_* NOLOGIN` if absent, `ALTER ROLE dticket SET search_path …`; no table moves yet), `backend/migrations/{identity,catalog,commerce,waitingroom,ticketing,notification}/embed.go` + `00001_init.sql` (schema-local `outbox` with its own sequence, `inbox`, `job`, `periodic_lease`, `audit_log`; empty until each extraction moves data), `backend/migrations/ops/{grant-all-dev.sql,grant-catalog-to-commerce.sql}`, `backend/migrations/seed/roles-dev.sql` (`LOGIN PASSWORD`)
- Modify: `backend/migrations/embed.go` (`UpAll(ctx, url, services ...string)`), `backend/cmd/migrate/main.go` (`-service`), `backend/internal/testkit/pg.go` (`ServiceURL(t, baseURL, schema string) string`), `backend/internal/platform/pg.go` (search_path from DSN, logged at start)

**Tests:**
- `migrations`: `TestUpAllFreshAndRepeat` (fresh DB, then a second run makes no change), `TestServiceRolesIsolated` (for each role: `SELECT` on every other schema's tables fails with 42501 except the transitional allow-list; the list is a Go table edited by each later task), `TestSchemaLocalSequences` (no default `nextval` referring to another schema)
- e2e/tools: `tools/invariants/invariants.test.mjs` passes with the new search_path

**Commit:** `GO-API-81 feat(db): one schema and role per service, per-schema migrations`

**Note for every task that moves tables (5, 6, 8, 12, 14):** in the same legacy migration, re-run `ALTER ROLE dticket SET search_path` with the extracted schema moved in front of `public` (Task 4 leaves `public` first), and update `TestUpAllFreshAndRepeat`'s expected path. Rolling the legacy chain back below 00018 needs `cmd/migrate -down-service=<schema>` first for any schema past `00001_init`; 00018's Down refuses while a service-schema table has a row.

### Task 5: Ticketing out (consumes order.paid) and the in-process notification consumer
**Files:**
- Create: `backend/cmd/ticketing/main.go`, `backend/internal/tickets/{consumer.go,snapshot.go}`, `backend/migrations/00019_ticketing_schema.sql` (`ALTER TABLE ticket SET SCHEMA ticketing`; drop FKs `ticket_order_id_fkey`, `ticket_order_item_id_fkey`, `ticket_event_id_fkey`, `ticket_show_id_fkey`; create `ticketing.order_snapshot(order_id PK, payload jsonb, received_at)`, `ticketing.order_state(order_id PK, status, version_seq bigint)`; move pending `job` rows `queue='tickets.issue'`; grants), `backend/migrations/ticketing/00002_*.sql`
- Modify: `backend/internal/payments/apply.go` (`markPaid`: `order.paid` payload = `OrderPaid{orderId, customerId, admissionJti, showId, eventId, total, paidAttemptId, late, snapshot: OrderSnapshot{buyerEmail, buyerName, eventTitle, showStartsAt, venueName, venueAddress, items[{orderItemId, ticketTypeId, ticketTypeName, zoneCode, seatLabel, unitPrice}]}}`, read in the same tx (catalog tables are still local); `tickets.issue` enqueued only when `TICKETING_MODE=inprocess`), `backend/internal/tickets/issue.go` (`HandleIssue` reads `order_snapshot` + `order_state`, no joins; inserts `ticket` `ON CONFLICT (order_item_id) DO NOTHING`; writes outbox `tickets.issued` key orderId with `TicketsIssued{orderId, eventId, buyerEmail, render data, tickets[{code, ticketTypeName, seatLabel, zoneCode}]}`; no longer touches `email_message`), `backend/internal/mail/consumer.go` (new: group `notification`, `tickets.issued` → `email_message` + `email.send`, runs inside `cmd/api` while `NOTIFICATION_MODE=kafka` until Task 6), `cmd/api/main.go`, `docker-compose.yml` (`ticketing` service, full profile), `package.json` `dev`, `tools/loadtest/wr/run-stack.sh`

**Order of the order-state rule:** `HandleIssue` issues only if `order_state.status ∈ {PAID, FULFILLED}` (set by `order.paid`) and no later `order.refunded`/`order.cancelled` has been applied. Same partition, so ordering is guaranteed.

**Tests:**
- `tickets` (int, PG + Kafka): `TestOrderPaidIssuesTicketsOnce` (event delivered 3 times → one ticket per item, one `tickets.issued` per order), `TestRefundBeforeIssueSkips` (paid then refunded both consumed before the job runs → no tickets), `TestDualModeNoDuplicate` (job enqueued in-process AND via consumer → one set), `TestSnapshotHasNoCrossSchemaRead` (runs as `svc_ticketing`)
- `payments`: `TestOrderPaidCarriesSnapshot` (payload fields equal the order's rows; buyer email from `orders.buyer_email`)
- `mail`: `TestTicketsIssuedCreatesOneEmail`
- e2e: `apps/admin/e2e/emails.spec.ts` and `e2e/checkout.spec.ts` unchanged and green (mail visible in backoffice after payment, `expect.poll` ≤ 10 s)

**Rollback:** `TICKETING_MODE=inprocess` (the monolith re-registers `tickets.issue`; the job's table is the moved one, granted to `dticket`).

**Commit:** `GO-API-82 feat(ticketing): ticketing service consumes order.paid, publishes tickets.issued`

### Task 6: Notification out (consumes tickets.issued, owns the email admin routes)
**Files:**
- Create: `backend/cmd/notification/main.go`, `backend/internal/notification/admin/{routes.go,emails.go}` (moved from `catalogadmin/emails.go`), `backend/migrations/00020_notification_schema.sql` (`email_message SET SCHEMA notification`, drop FK `email_message_order_id_fkey`, add `event_id uuid`, `ticket_codes text[]` (backfilled from `ticketing.ticket` in this migration, run as owner), move pending `email.send` jobs)
- Modify: `backend/internal/mail/*` (templates, render, consumer from Task 5), `backend/internal/catalogadmin/handler.go` (drop email routes), `infra/compose/nginx.conf` + `infra/local/nginx.conf` (`:8081 location /v1/admin/emails` → `notification:4025`), `cmd/api/main.go` (no mail), compose/dev/bench
- Resend: `POST /v1/admin/emails/{id}/resend` checks `commerce.OrderQueryService/GetOrderStatus` (300 ms, retried read). Commerce unavailable → `503 SERVICE_UNAVAILABLE`.

**Tests:**
- `notification/admin` (int): the existing `emails_int_test.go` cases moved and green (list filters `orderId`, `eventId`, `status`; `ORDER_NOT_PAID`; `EMAIL_QUEUED`), `TestResendCommerceDown503`
- `commerce` gRPC: `TestGetOrderStatusAuthz` (caller notification allowed, catalog denied)
- e2e: `apps/admin/e2e/emails.spec.ts` green through the gateway route

**Commit:** `GO-API-83 feat(notification): notification service owns ticket e-mail and its admin routes`

### Task 7: Identity customer state events and the commerce customer projection
**Files:**
- Create: `proto/dticket/identity/v1/identity.proto` (+ gen), `backend/internal/identity/{grpc.go,state.go}`, `backend/internal/orders/customerproj.go`, migration `backend/migrations/00021_customer_state.sql` (`customer.state_version bigint NOT NULL DEFAULT 1`; `commerce`-side `customer_proj(customer_id PK, status, phone_verified bool, full_name, email, phone, version, applied_at)` created in schema `commerce` (empty schema until Task 12; the monolith role writes it))
- Modify: every `customer` write in `identity` (OTP upsert, `/dev/token`, `PATCH /v1/me`, `PUT /v1/me/account`, password set, block/unblock) bumps `state_version` under the row lock and calls `outbox.Add(…, "customer", customerId, "identity.customer.state", CustomerState{…})`; token issue adds claim `cv`; `orders/handler.go:phoneVerified` reads via `CustomerSource` interface (`tableSource` today / `projectionSource`: miss or `version < cv` → `GetBuyerProfile` + upsert); `risk/risk.go:450,468` join `customer_proj`; `cmd/api/main.go` (gRPC server on 9023 for `ProfileService` while identity is in-process, consumer `commerce.customer-projection`), `cmd/identity -backfill-customer-state` (writes one state row per customer to the outbox, batched 1 000)

**Interfaces:** `type CustomerSource interface { Get(ctx context.Context, customerID string, tokenVersion int64) (Buyer, CustomerStatus, error) }`

**Tests:**
- `identity` (int): `TestEveryCustomerWriteEmitsState` (table of the 6 write paths → one state row each, version +1), `TestStateOrderPerCustomer`
- `orders` (int): `TestProjectionMissFallsBackToGRPC` (counter `dticket_customer_proj_fallback_total` +1, projection upserted), `TestStaleProjectionUsesTokenVersion` (projection v3, token cv 4 → fallback), `TestBlockedInProjectionRefuses` (`ACCOUNT_BLOCKED`), `TestPhoneNotVerifiedFromProjection`; existing `handler_int_test` green with `CUSTOMER_SOURCE=projection`
- k6 smoke: fallback < 0.1 % of holds (reported by `analyze.mjs` from `/metrics`)

**Commit:** `GO-API-84 feat(identity): customer state events, commerce customer projection with gRPC fallback`

### Task 8: Identity out
**Files:**
- Create: `backend/cmd/identity/main.go` (HTTP 4021, gRPC 9021, relay for `identity.outbox`), `backend/migrations/00022_identity_schema.sql` (`customer`, `session`, `otp_challenge` + enums → `identity`; drop FKs `orders_customer_id_fkey`, `risk_flag_customer_id_fkey`; grants), `backend/internal/blocklist/source.go` (`LockedSource` interface; `ProjectionSource` for commerce, `GRPCSource` for waiting-room), identity dev route `POST /dev/customers/{id}/status` (DevEnv only)
- Modify: `cmd/api/main.go` (`IDENTITY_MODE=remote`: no identity routes, `api.NewBuyerAuth` with `platform/jwks` on `IDENTITY_JWKS_URL`; port 4023), `backend/internal/wr/pg/admin.go` (block/unblock via `CustomerAdminService`; queue revocations stay local), `backend/internal/risk/risk.go` (`Action` → `BlockCustomer`), `cmd/queue/main.go` (`blocklist` with `GRPCSource`), `infra/compose/nginx.conf` + `infra/local/nginx.conf` (`/v1/auth/`, `= /v1/me`, `/v1/me/account`, `/v1/me/password`, `/dev/` → identity; `^~ /v1/me/orders` → api; new `listen 4020` facade server with the same table), `docker-compose.yml` (`identity` service; `api` loses host port 4020; `web` publishes 4020), `.env.example` (`IDENTITY_JWKS_URL=http://localhost:4021/v1/auth/.well-known/jwks.json`, `IDENTITY_GRPC=localhost:9021`), `e2e/security/security.spec.ts:358,366` (dev route instead of `UPDATE customer`), `:771` (`http://identity:4021/...`), dev/bench scripts

**Tests:**
- `identity` (int): `TestBlockCustomerSetsMarkerRevokesSessionsEmitsState`, `TestListLockedCustomersPaged`
- `api`: `TestBuyerAuthJWKSRotation` (new kid → one refetch), `TestBuyerAuthJWKSStaleIfError` (identity down → cached keys still verify for 1 h)
- `blocklist`: `TestGRPCSourceKeepsLastSetOnError`
- `migrations`: `TestServiceRolesIsolated` (allow-list entry 4 removed)
- e2e: `apps/web/e2e/account.spec.ts`, `buy-flow.spec.ts`, SEC block tests green; waiting `global-setup.ts` reaches `:4020/dev/login` through the facade

**Rollback:** `IDENTITY_MODE=inprocess` + `CUSTOMER_SOURCE=table` + `ops/grant-identity-to-commerce.sql`; nginx routes back to api.

**Commit:** `GO-API-85 feat(identity): identity service; others verify JWT via JWKS`

### Task 9: Catalog event-state snapshots (shadow projection in commerce)
**Files:**
- Create: `proto/dticket/catalog/v1/catalog.proto`, `proto/dticket/commerce/v1/{sale.proto}` (+ gen), `backend/internal/catalog/state.go` (`BuildEventState(ctx, tx, eventID) (*eventsv1.EventState, error)`), `backend/internal/orders/saleproj/{apply.go,consumer.go,drift.go}`, migration `00023_event_state.sql` (`event.state_version bigint NOT NULL DEFAULT 1`; commerce projection tables `sale_event(id PK, status, sale_stopped bool, cancelled bool, title, slug, hold_ttl_seconds, max_per_customer_per_show, version)`, `sale_show(id PK, event_id, status, starts_at, venue_name, venue_address, max_per_customer, seatmap_view_box jsonb)`; definition columns on `ticket_type` stay as they are until Task 11)
- Modify: every catalogadmin write that changes event/show/ticket-type state (create/patch/publish/start-sale/stop-sale/resume-sale/cancel, show create/patch/cancel, ticket-type create/patch/delete, slug change) bumps `state_version` under `lockEvent` and writes `catalog.event.state` (+ the fact event for cancel/stop/resume); `cmd/api/main.go` (consumer `commerce.catalog-projection`, blocking; `catalog.projection.drift` periodic every 60 s compares `sale_*` with the catalog tables while both are local and exports `dticket_projection_drift{kind}`); `cmd/migrate -backfill-event-state`

**`ApplyEventState` (shared by gRPC and the consumer):** begin (lock_timeout 5 s) → `INSERT … ON CONFLICT (id) DO UPDATE … WHERE sale_event.version < EXCLUDED.version RETURNING` (row lock = FOR UPDATE) → if not applied, commit with `already_applied` → shows ↑ id → ticket types ↑ id (Task 11 adds the definition columns) → for each show whose status became CANCELLED (or whose event did), `jobs.Enqueue('orders.cancel_show', 'cancel:'+showId)` → commit.

**Tests:**
- `catalogadmin` (int): `TestEveryAdminWriteEmitsState` (table of the 14 write routes → version +1, snapshot equals `BuildEventState`)
- `saleproj` (int): `TestApplyIdempotentAndVersionGuarded` (v5 then v4 → stays v5; v5 twice → `already_applied`), `TestApplyWaitsForHoldsInFlight` (a hold tx holds `sale_event` FOR SHARE → apply blocks until it commits), `TestApplyEnqueuesCancelJobOnce`, `TestDriftZeroAfterBackfill`
- k6 smoke + e2e green with the projection in shadow (`SALE_STATE_SOURCE=catalog`)

**Commit:** `GO-API-86 feat(catalog): versioned event-state snapshots, commerce sale projection (shadow)`

### Task 10: LockForSale and order reads on the projection; synchronous push from admin
**Files:**
- Modify: `backend/internal/catalog/salelock.go` → interface `SaleLocker{ LockForSale(ctx, tx, showID) (SaleState, error) }` with `catalogTablesLocker` (today's SQL) and `projectionLocker` (`sale_show` → `sale_event` FOR SHARE in order event → show: read `event_id` without a lock, lock `sale_event` FOR SHARE, then `sale_show` FOR SHARE, same checks; `Stopped` from `sale_stopped`); `orders/create.go:readShow`, `orders/repo.go:LoadView`, `payments/apply.go:351`, `guard/queues.go:132` read `sale_*` when `SALE_STATE_SOURCE=projection`; `orders/cancel_consumer.go` replaced by the `orders.cancel_show` job handler (same per-order logic: PENDING → release + CANCELLED; PAID/PARTIALLY_REFUNDED → `SALE_CANCELLED` refund; one order failing blocks the job with `alert=P1`); catalogadmin handlers call `SaleControlService/ApplyEventState` after commit (in-process implementation while in one binary, gRPC client from Task 12), adding `details.propagation:"pending"` on failure
- Delete (after the flag defaults to projection): `waiting_room_outbox_cursor` row `orders.cancel` (cursor no longer read by commerce)

**Tests:**
- `orders` (int): `HoldVsAdminCancelRace` re-run on the projection (cancel concurrent with 200 holds: no hold commits after the apply; every hold committed before it is cancelled by the job), `TestStopSaleRefusesAfterApply`, `TestStopSaleWindowBeforeApplyAccepted` (documents the weakening: hold between catalog commit and apply succeeds), `TestCancelConsumer*` cases ported to the job
- `payments`: `TestApplyOnCancelledProjectionRefunds`
- `catalogadmin`: `TestPushFailureStill200Pending` (commerce stub UNAVAILABLE → 200 with `propagation:"pending"`, Kafka apply later)
- `guard`: `TestShowToEventFromProjection`
- e2e: `apps/admin/e2e/stop-sale.spec.ts`, `e2e/checkout.spec.ts`, SEC cancel cases green with `SALE_STATE_SOURCE=projection`

**Rollback:** `SALE_STATE_SOURCE=catalog`.

**Commit:** `GO-API-87 feat(commerce): LockForSale on the sale projection, admin pushes state synchronously`

### Task 11: Inventory admin over gRPC, availability projection, seats route to commerce, risk routes to commerce
**Files:**
- Create: `proto/dticket/commerce/v1/{inventory.proto,report.proto,order.proto}` (+ gen), `backend/internal/inventory/admin/{capacity.go,seats.go,report.go,grpc.go}` (moved from `catalogadmin/capacity.go`, `seats.go` materialize/assign/block parts, `repo.go` sums), `backend/internal/inventory/availability/publisher.go` (periodic every 500 ms: shows whose `ticket_type.updated_at` or `ticket_type_bucket.updated_at` or `show_seat.updated_at` > last mark → `Availability{showId, asOf, ticketTypes[{id, remaining}], seatsAvailable}` to `dticket.commerce.availability.v1`), `backend/internal/catalog/availability.go` (consumer `catalog.availability` → `availability_proj`), migration `00024_inventory_split.sql` (create `catalog_ticket_type_def` (id PK, show_id, seq_no, code, name, description, price, mode, zone_code, status, sale window, sort_order, per-type limit) backfilled from `ticket_type`; `ticket_type_bucket.updated_at` + index; `show_seat` keeps layout columns; `show_section` will move with commerce; `commerce.availability`-side nothing)
- Modify: `catalogadmin` through interface `InventoryAdmin` (`inprocessInventory`, `grpcInventory`): capacity PATCH calls `SetCapacity` **before** the catalog tx (validation needs the commerce lock; on a catalog-tx failure the capacity is already set and the admin's retry is idempotent); create TT → definition row + snapshot (`initialCapacity`, `inventoryBuckets`; the projection creates the inventory row on first sight); delete TT → `DeleteTicketType` then delete the definition; seatmap PUT → `CountCommittedSeatsByVenue` for `SEATMAP_IN_USE`; materialize → `MaterializeSeats` with layout + `show_section` rows + view box; admin event pages → `GetEventSales`/`GetInventory` (`degraded` on failure). `catalog/repo.go:90,175` prices from `catalog_ticket_type_def`, `available` from `availability_proj` when `AVAILABILITY_SOURCE=projection`. `GET /v1/shows/{id}/seats` and `/v1/admin/risk-flags*` registered on the commerce router. `saleproj.Apply` upserts the definition columns of `ticket_type`. nginx: `~ ^/v1/shows/[^/]+/seats$` → commerce; `:8081 /v1/admin/risk-flags` → commerce

**Tests:**
- `inventory/admin` (int): `TestCapacityWhileHolding` (ported from catalogadmin, now through gRPC), `TestSetCapacityBelowCommitted` (`FAILED_PRECONDITION`/`CAPACITY_BELOW_COMMITTED` → HTTP 409 with the same details), `TestAdminBusyRetryMapping` (lock held → 503 + `Retry-After: 2`), `TestMaterializeOnlyDraft`
- `availability` (int): `TestPublisherCoalescesAndOrders` (asOf monotonic per show), `TestCatalogAvailabilityWithin2s`
- `catalogadmin`: every existing int test green with `INVENTORY_ADMIN=grpc` against a real commerce gRPC server (testkit helper `StartCommerceGRPC`)
- e2e: `apps/web/e2e/zones.spec.ts`, `apps/admin/e2e/seatmap-choice.spec.ts`, `backoffice.spec.ts` green; counts assertions use `expect.poll` (≤ 3 s) where they read `available` right after a purchase

**Rollback:** `INVENTORY_ADMIN=inprocess`, `AVAILABILITY_SOURCE=tables`, nginx routes back (valid until Task 12).

**Commit:** `GO-API-88 feat(commerce): inventory admin and reports over gRPC, availability projection, seats route`

### Task 12: Catalog out; the monolith becomes commerce
**Files:**
- Create: `backend/cmd/catalog/main.go` (HTTP 4022, gRPC 9022, relay `catalog.outbox`, jobs `media.process`, `media.abandoned`), `backend/cmd/commerce/main.go` (moved from `cmd/api`; `cmd/api` stays as a thin alias for one release, printing a deprecation WARN), migration `00025_catalog_commerce_schemas.sql` (catalog: `category`, `venue`, `venue_section`, `seat`, `event`, `show`, `catalog_ticket_type_def` → `catalog.ticket_type`, `media_asset`, `event_slug_history`, enums, catalog `audit_log` rows of catalog actions; commerce: `ticket_type`, `ticket_type_bucket`, `show_seat`, `show_section`, `hold`, `hold_line`, `customer_show_quota`, `orders`, `order_item`, `order_status_history`, `payment_*`, `refund*`, `idempotency_key`, `risk_*`, `customer_proj`, `sale_*`, `outbox`, `job`, `periodic_lease`; drop FKs `ticket_type_show_id_fkey`, `hold_show_id_fkey`, `show_seat_show_id_fkey`, `show_seat_seat_id_fkey`, `orders_event_id_fkey`, `orders_show_id_fkey`, `refund_batch_show_id_fkey`, `risk_flag_show_id_fkey`, `show_section_show_id_fkey`; move pending `media.*` jobs; grants, transitional grants for waiting-room)
- Modify: `backend/Dockerfile` (BIN list comment), `docker-compose.yml` (`api` → `commerce` + `catalog`), nginx (`/v1/events` → catalog; `:8081 /v1/admin/` → catalog except the emails/risk routes; seats seatmap 3 MB rule → catalog), `e2e/security/sec.ts:313`, `e2e/chaos/ch16-18.spec.ts` (`commerce.ticket_type`), `tools/loadtest/wr/analyze.mjs` (`commerce.` qualified), `tools/dev/*.ts` (seed scripts go through the admin API already; `order-paid.ts` → `commerce.outbox` with `key`), `pnpm dev`, bench `run-stack.sh` (`backend/bin/{identity,catalog,commerce,ticketing,notification,queue}`)

**Tests:**
- `migrations`: `TestMoveKeepsData` (seeded DB before/after: row counts and the 10 invariant blocks equal), `TestNoCrossSchemaFK` (no FK whose two tables are in different schemas), `TestServiceRolesIsolated` (catalog and commerce isolated; waiting-room transitional entries present)
- `cmd/commerce`, `cmd/catalog`: `TestRunServesHealthAndGRPC` (ported `main_int_test.go`)
- Full ship gate, including `pnpm test:invariants` against the moved tables

**Binding (from Task 5 review):** order events carry `dt-seq` (outbox seq) and `dt-seq-src` (outbox schema). Ticketing compares seqs only within one source and orders events of different sources by their meaning (REFUNDED / CANCELLED never go back to PAID); a stale event is logged and counted (`dticket_ticketing_stale_order_event_total`). When `commerce.outbox` takes over from `public.outbox`, and only after no writer uses `public.outbox` any more, run `SELECT setval('commerce.outbox_seq', (SELECT coalesce(max(seq), 0) FROM public.outbox) + 1000000)` in the same migration (margin for rows of a late public writer), so every seq of the new source is above the old one. Test `TestCommerceOutboxSeqAbovePublic`: seeded public.outbox at seq N → after the migration the next commerce outbox row has seq > N + 1 000 000 − 1, and ticketing applies a commerce `order.refunded` after a public `order.paid` of the same order without counting it stale.

**Commit:** `GO-API-89 feat(catalog): catalog service; api becomes commerce`

### Task 13: Waiting room consumes Kafka instead of polling the outbox
**Files:**
- Create: `backend/internal/wr/adapters/order_events_kafka.go` (`KafkaOrderSource` implementing the new push-style interface `OrderEventSink`; group `waitingroom.orders`), `backend/internal/wr/pg/carried_proj.go`, `backend/internal/wr/adapters/event_availability_proj.go`, migration `waitingroom/00002_projections.sql` (`carried_order(order_id PK, event_id, expires_at, status)`, `event_availability(event_id PK, payload, version, as_of)`) **in `waitingroom` schema** (moves in Task 14 for the session tables; projections are new)
- Modify: `orders/create.go` (`order.created` payload adds `eventId`, `admissionJti`, `holdExpiresAt`), `backend/internal/wr/controller/order_consumer.go` (driven by `WR_ORDER_EVENTS`: `outbox` keeps `PgOutboxSource` + cursor; `kafka` releases per record: `order.paid` with `admissionJti` → release that jti in its session's queue (same Lua + `MarkReleasedAndAdvance` without cursor); without jti → customer match in `main` only, as today), `wr/pg/repo.go:CarriedOrders` reads `carried_order` (`order.created` without jti and hold not expired → insert; paid/expired/cancelled → delete; expiry also filtered by `expires_at > now()`), `cmd/queue/main.go`, `tools/dev/order-paid.ts`

**Note:** `backend/internal/wr/*` is being edited by another agent right now (carried-orders work, GO-API-71 follow-ups). Rebase Task 13 on that work and keep its tests (`carried_int_test.go` in controller/pg/store) as the spec for the projection.

**Tests:**
- `wr/adapters` (int, Kafka): `TestKafkaPaidReleasesExactJti` (buyer holds admissions in 2 queues → only the paying one is released), `TestKafkaPaidWithoutJtiMainOnly`, `TestDuplicatePaidIdempotent`, `TestLateCommittedOrderStillReleases` (the hazard the 30 s overlap covered: now covered by the relay)
- `wr/pg`: carried tests from the current work ported to the projection (`TestCarriedCountsAgainstMaxActive` unchanged expectations)
- `wr/adapters`: `TestAvailabilityFromProjection` (status.events labels AVAILABLE/LOW/SOLD_OUT equal the table version on the seeded DB)
- e2e: `apps/waiting-page/e2e/{waiting,per-event}.spec.ts` green (release after payment within 3 s), `pnpm dev:order-paid` works
- `migrations`: transitional waiting-room grants removed; `TestServiceRolesIsolated` updated

**Rollback:** `WR_ORDER_EVENTS=outbox` + `ops/grant-commerce-outbox-to-wr.sql`.

**Commit:** `GO-API-90 feat(wr): waiting room consumes order events from kafka`

### Task 14: Waiting-room state to commerce by events; waiting-room schema; shared Redis contract
**Files:**
- Create: `backend/internal/contracts/wrredis/{keys.go,scripts.go,lua/*.lua}` (moved from `wr/core/keys.go` and the scripts used by both `guard/lua` and `wr/store`; golden tests on both sides), `backend/internal/guard/queueproj.go` (`commerce.wr_queue(queue_id PK, event_id, state, prequeue_at, opens_at, epoch, hold_budget, hold_rate, version)`, `commerce.wr_revocation(queue_id, kind, subject, epoch, PRIMARY KEY …)`), waiting-room outbox writes (`waitingroom.session.state` on every session write under the session row lock, key queueId; `waitingroom.admission.revoked` / `customer.revoked`), migration `00026_waitingroom_schema.sql` (`waiting_room_*` tables, wr `audit_log` rows, `waiting_room_outbox_cursor` dropped once `WR_ORDER_EVENTS=kafka` is default; grants; transitional commerce grant removed)
- Modify: `guard/state.go:87`, `guard/revocation.go:244,248`, `guard/queues.go` (Resolve via `QueueDirectory` interface: `wrpgDirectory` (today) / `projectionDirectory` (`GUARD_QUEUE_SOURCE`)), `cmd/queue/main.go` (relay for `waitingroom.outbox`), `cmd/commerce/main.go` (consumer `commerce.wr-projection`, blocking)

**Note:** `guard/{guard.go,queues.go}` are also being edited by the other agent; same rebase rule as Task 13.

**Tests:**
- `guard` (int): `TestResolveFromProjection` (all Resolve cases of `queues_int_test.go`: event queue live, scheduled → `QUEUE_NOT_OPEN`, ENDED → OFF, Redis OFF window → 503), `TestRevocationFallbackFromProjection` (Redis down → revoked jti refused), `TestProjectionLagBound` (session end → guard sees OFF ≤ 1 s + the 1 s cache)
- `contracts/wrredis`: `TestKeysGolden`, `TestScriptsHashStable` (guard and wr/store load identical SHA)
- `migrations`: `TestServiceRolesIsolated` with an **empty** transitional allow-list
- e2e: SEC admission tests, `per-event.spec.ts`, `event-waiting-room.spec.ts` green

**Rollback:** `GUARD_QUEUE_SOURCE=wrpg` + `ops/grant-wr-to-commerce.sql`.

**Commit:** `GO-API-91 feat(wr): waiting-room state reaches the guard by events; waiting-room schema`

### Task 15: Gateway routes final, per-service images, compose and k8s-ready manifests
**Files:**
- Modify: `infra/compose/nginx.conf`, `infra/local/nginx.conf` (final table below; upstream blocks `identity`, `catalog`, `commerce`, `notification`, `queue_http`; same `proxy_next_upstream`, `max_fails` rules; 4020 facade kept), `docker-compose.yml` (one service per binary, `depends_on` health, `kafka-init`; commerce `deploy.replicas: 2` to prove the relay single-leader in e2e), `backend/Dockerfile` (unchanged pattern; BIN ∈ identity, catalog, commerce, ticketing, notification, queue, migrate, keys, kafkatopics), `e2e/chaos/*` (CH-16 kills `commerce`; add CH-19 "kafka stop 60 s during checkout: no lost tickets, waiting-room release resumes", CH-20 "kill relay leader mid-batch")
- Create: `deploy/k8s/base/<svc>/{deployment.yaml,service.yaml,pdb.yaml}` + `kustomization.yaml` (probes `/healthz` `/readyz`, `terminationGracePeriodSeconds: 30`, non-root, read-only root fs, env from ConfigMap/Secret, gRPC port named `grpc`), `deploy/k8s/README.md` (not a cluster setup; manifests validated by `kubectl kustomize deploy/k8s/base` in CI)

**Final gateway table:**
| Listener | Path | Upstream |
|---|---|---|
| :80 | `/wr/v1/*` (status cached) | queue_http |
| :80 | `/v1/auth/`, `= /v1/me`, `/v1/me/account`, `/v1/me/password` | identity |
| :80 | `^~ /v1/me/orders`, `/v1/payments/`, `~ ^/v1/shows/[^/]+/seats$` | commerce |
| :80 | `/v1/events` | catalog |
| :80 | `^~ /v1/admin/` | 404 (unchanged) |
| :8081 | `/v1/admin/emails` | notification |
| :8081 | `/v1/admin/risk-flags` | commerce |
| :8081 | `/v1/admin/` (rest, seatmap 3 MB) | catalog |
| :8081 | `/admin/v1/waiting-room/` | queue_http |
| :3000 | `/` | queue_http |
| :4020 (loopback, dev/compose only) | `/dev/`, then the :80 + :8081 tables merged | as above |

**Tests:** `tools/gateway/routes.test.mjs` (new, `node --test`): parses both nginx configs and asserts every route of the monolith's chi router (generated list `backend/cmd/routes -json`) maps to exactly one upstream; full ship gate + `pnpm e2e:chaos` (CH-12, CH-16–CH-20).

**Commit:** `GO-API-92 feat(gateway): final routes, per-service compose and k8s-ready manifests`

### Task 16: Docs
**Files:** `docs/system/{architecture,modules,flows,data-model,operations,decisions,testing}.md` (Vietnamese, as today): service map, topics, consumer groups, the stop-sale/cancel rule and its weakening, ports, env per service, alert rules (`dticket_outbox_oldest_pending_seconds > 5` P2, `dticket_kafka_consumer_blocked == 1` P1, `dticket_kafka_dlq_total` increase P2, `dticket_projection_drift > 0` for 5 min P1, `dticket_customer_proj_fallback_total` rate), runbooks `ops/runbooks/{relay-backlog,dlq-replay,projection-rebuild,kafka-outage}.md`, spec 07 §5 (projection rows in the lock order), spec 06 §6–§7 (Kafka consumer), ADR `docs/system/adr/2026-11-30-services-split.md`, the system artifact.

**Tests:** `pnpm test:invariants`; manual check that every relative link in `docs/system/*.md` resolves (no new tool added).

**Commit:** `GO-API-93 docs(system): services, kafka topics, consistency rules, runbooks`

### Task 17 (gated): Remove in-process fallbacks
**Start only after** 14 days green in staging with every flag at its new value, and no `dticket_projection_drift` or blocked-consumer alert in that period.

**Files:** delete `catalogTablesLocker`, `tableSource`, `inprocessInventory`, `PgOutboxSource`, `wrpgDirectory`, `TICKETING_MODE`/`NOTIFICATION_MODE`/… parsing, `cmd/api` alias, `backend/migrations/ops/grant-*.sql` (keep `grant-all-dev.sql`), the drift comparator (kept as a CLI `cmd/commerce -check-projection` for audits).

**Tests:** full ship gate; `TestConfigRejectsRemovedFlags` (old flag names → startup error naming the removal commit).

**Commit:** `GO-API-94 refactor: remove in-process fallbacks after the split proved out`

---

## Found in the code that contradicts or strains the binding decisions

1. **catalogadmin straddles catalog and commerce.** It writes inventory tables (`ticket_type` counters/capacity, `ticket_type_bucket`, `show_seat`) in the same transaction as the catalog event lock (`catalogadmin/capacity.go`, `seats.go`, `handler.go:899–1043`), and `ticket_type` is both a catalog definition and the inventory row with `ticket_type_no_oversell`. Resolution: split `ticket_type` into the catalog definition and the commerce inventory row, and expose inventory admin as `commerce.InventoryAdminService` (Task 11). The public seats route moves to commerce.
2. **The buy path reads `customer` directly** (`orders/handler.go:147`, the authority for block + buyer snapshot). "Profile lookups via gRPC" would add a synchronous hop. Resolution: a commerce `customer_proj` with gRPC used only on a miss or a stale version (`cv` claim) (Task 7).
3. **Guard ↔ waiting room are coupled through PG and Redis.** The guard reads `waiting_room_session/_revocation/_admission` and imports `wr/pg` (`guard/state.go:87`, `revocation.go:244`, `queues.go`). The waiting room reads `hold JOIN orders` (`wr/pg/repo.go:549`) and writes identity's `customer`/`session` (`wr/pg/admin.go:283–319`). The guard and the waiting room share Redis keys and Lua. Resolution: Tasks 8, 13, 14. Shared Redis remains a documented exception.
4. **Shared infrastructure tables:** one `outbox` (also read by `orders/cancel_consumer.go`), one `waiting_room_outbox_cursor` used by commerce's cancel consumer, one `audit_log`/`job`/`periodic_lease`. Each is split per schema.
5. **Admin routes in catalogadmin that belong to other services:** emails (notification + ticketing tables) and risk flags (commerce). They move in Tasks 6 and 11.
6. **`outbox.created_at` is the transaction start**, so the keyset readers need a 30 s overlap window (`order_events.go`, `cancel_consumer.go`). The relay orders by `seq` and reads unpublished rows instead. Ordering per key also requires every outbox insert to come after the aggregate row lock (checked in Task 3).

---

## Controller rulings (binding over the tasks above)

- **Sale state is owned by commerce, not projected into it (supersedes the "projection + synchronous push" design of Tasks 9–10 for stop/resume/cancel).** Stop-sale, resume-sale, and event/show cancel are commands that catalog forwards to commerce's `SaleStateService` *before* it changes its own rows; commerce applies them under the existing lock order (event → show → … FOR UPDATE on its sale-state rows), commits, then answers; catalog records the new status and emits its event afterwards. So the current guarantee holds unchanged: a cancel waits for holds in flight and every later hold sees it. If commerce is unreachable the admin command fails (503) and nothing changes. Catalog→commerce projection by events remains for descriptive data only (titles, venues, prices for display). Cost: catalog's stop/cancel depends on commerce being up.
- **Order of execution:** this plan starts only after plan 2026-11-29-event-gate-toggle is finished; Tasks 13–14 rebase on it.
- **Image/library versions:** Task 1/2 must confirm each pinned tag exists (apache/kafka, franz-go, grpc, buf) before use; pick the newest stable that is at least two weeks old.
- **Carried-buyers query cost (from the gate plan's final review):** in the waiting-room tasks, change `a.jti::text = o.admission_jti` (no PK index use) to a uuid comparison or add a partial index on live admissions, with a test at several thousand admissions.
- **search_path order during the transition (Task 8 review):** service schemas stay *after* `public` in the dev role's search_path until Task 14 empties `public`, because every schema carries same-named `outbox`/`inbox`/`job`/`periodic_lease`/`audit_log` and the live ones are still in `public`. Task 14's migration then puts all service schemas in front of `public` in one step. This replaces "moves that schema in front of `public` in the same migration" for Tasks 5–13.
