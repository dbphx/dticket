# Event log service (ClickHouse, async over Kafka) — design

Date: 2026-12-04. **Status (2026-12-06): phases 1–2 built (compose only); phase 3 (inventory transitions, checks endpoint, k8s manifests) open.** Current behaviour: `docs/system/` (architecture, operations, data-model). Requested by the user: "one log service that writes to ClickHouse, async through Kafka", to trace
failed transactions, double charges, a seat issued twice, and bot signals.

## Intent

Postgres stays the only place that decides money, inventory and tickets. The event log is an append-only copy of
everything that happened, kept long enough to investigate, cheap to query by order / customer / device / IP / time.
It never sits on the buy path: every producer is fire-and-forget or an existing outbox event.

Goals
- From one identifier (order id or code, gateway transaction id, customer id, admission jti, request id, device
  hash, IP) staff get one time-ordered trace across services.
- Detection queries for: an order with two succeeded payments; one seat with two live tickets; one device or IP
  behind many accounts; abnormal join / redeem / order timing.
- No effect on correctness or latency of selling when the log pipeline, Kafka or ClickHouse is down.

Non-goals
- Not a source of truth, not used for reconciliation of money (that page reads Postgres), not a metrics or alerting
  system, not full application log shipping (stdout logs stay where they are).

Anti-goals
- A producer that blocks, retries inside a request, or fails a request because the log is unavailable.
- Secrets, card data, raw tokens, OTPs or password hashes in the log.

## Approaches considered

A. **Own consumer service `eventlog` (chosen).** A Go service reads Kafka and batch-inserts into ClickHouse.
   Decoding of our protobuf events, TLS + SASL to Kafka, PII masking and offset handling are in our code, tested
   like the other consumers. Costs one more deployment.
B. ClickHouse Kafka table engine + materialized views. No service, but protobuf decoding, SASL/TLS and masking move
   into ClickHouse config, failures are opaque, and prod (managed ClickHouse / Managed Kafka) may not allow it.
C. A log shipper (Vector / Fluent Bit) from container stdout. Good for raw logs, but unstructured, another image,
   and it misses the domain events that already exist on Kafka.

## Design

### Sources (all through Kafka)

1. **Domain events that already exist** (outbox → Kafka, transactional, never lost): every topic in
   `backend/internal/platform/kafkax/topics.go` except compacted state topics' tombstones — order, payment, ticket,
   e-mail, waiting-room session state and revocation, catalog event, customer state, availability. The service
   stores each record as it is (decoded to JSON) plus extracted keys.
2. **New topic `dticket.log.audit.v1`** (delete, 7 d dev / 7 d prod, 6 / 12 partitions, key = trace key): structured
   audit records produced directly by services with an async producer:
   - `http` — one record per request on routes that matter (orders, payments incl. IPN / return, holds, auth
     login / refresh, waiting-room join / redeem / release / me, admin writes): service, instance, method, route
     pattern, status, error code, duration, request id, customer id, order id, admission jti, queue id, client IP,
     device hash, user agent, idempotency key hash.
   - `gateway` — every outbound call to a payment gateway (create, query, refund) and every inbound callback:
     provider, operation, provider ref / txn id, result code, signature valid, duration, attempt id, order id.
     Request / response bodies with secrets and signatures removed.
   - `limit` — every refusal that signals abuse: edge / account rate limit, guard refusal, flag raised, Turnstile
     outcome, with the same identity fields.
3. **Phase 2: inventory transitions** — hold created / released / expired / converted and seat status changes,
   as outbox events on a new topic `dticket.commerce.inventory.v1` written in the same transaction as the change
   (they must not be lossy: they are the evidence for "one seat, two tickets").

### Producer library (`backend/internal/platform/auditlog`)

- `Emit(ctx, Record)` never blocks and never returns an error to the caller: bounded in-memory queue (default
  10 000), one background flusher per process on the service's existing franz-go client settings (TLS / SASL),
  `acks=1`, linger 200 ms, lz4. Queue full or Kafka down → the record is dropped and counted
  (`dticket_auditlog_dropped_total{reason}`), one warning per minute.
- HTTP middleware fills the `http` record from the request context (request id, authenticated customer, route
  pattern); handlers add ids with `auditlog.With(ctx, "order_id", id)`.
- Masking at the producer: e-mail → `a***@domain` + SHA-256 (salted with `AUDITLOG_HASH_SALT`), phone → last 3
  digits + hash, tokens / signatures / secrets / card fields dropped by a deny-list of keys, IP kept (needed for
  bot work), bodies capped at 4 KiB.
- `AUDITLOG_ENABLED=false` turns `Emit` into a no-op (default true in dev, explicit in prod).
- Graceful shutdown flushes for at most 2 s.

### Service `eventlog` (`backend/cmd/eventlog`, `backend/internal/eventlog`)

- Consumer group `eventlog` on all source topics; scalable (×N replicas share partitions); starts from the
  earliest offset on first run.
- Batches ~~per partition: flush at 5 000 rows or 1 s~~ — as built: one batch per member across its partitions, flushed at 20 000 rows, 32 MiB or 1 s (`EVENTLOG_BATCH_ROWS`, `EVENTLOG_BATCH_BYTES`, `EVENTLOG_FLUSH_MS`; `cmd/eventlog/main.go`, `internal/eventlog/consumer.go`); **offsets are committed only after ClickHouse acknowledged the
  insert**. A failed insert is retried with back-off (the consumer pauses; Kafka retention is the buffer). A record
  that cannot be decoded goes to the table `eventlog.rejected` with the reason — the consumer never stalls on one
  bad record.
- At-least-once + idempotent storage: every row carries `(topic, partition, offset)`; tables are
  `ReplacingMergeTree` ordered so a replayed batch collapses; trace queries use `FINAL` (small result sets) and
  detection queries aggregate with `uniqExact` on the offset key.
- Health: `/healthz`, `/readyz` (Kafka and ClickHouse reachable), Prometheus metrics: consumer lag, rows inserted,
  insert errors, rejected, batch latency.

### ClickHouse schema (database `eventlog`)

- `events` — one row per Kafka record of either source: `ts DateTime64(3)`, `source` (domain / http / gateway /
  limit / inventory), `service`, `type`, `topic`, `partition`, `offset`, `request_id`, `order_id`, `order_code`,
  `customer_id`, `attempt_id`, `provider`, `provider_txn_id`, `provider_ref`, `admission_jti`, `queue_id`,
  `event_id`, `show_id`, `seat_id`, `ticket_id`, `ip`, `device_hash`, `status` (HTTP or result), `error_code`,
  `duration_ms`, `payload String` (JSON, ZSTD). `PARTITION BY toYYYYMM(ts)`, `ORDER BY (toDate(ts), source, type,
  ts, topic, partition, offset)`.
- Lookup by id uses data-skipping indexes (bloom filter) on `order_id`, `order_code`, `customer_id`,
  `provider_txn_id`, `provider_ref`, `request_id`, `admission_jti`, `device_hash`, `ip`, `seat_id`.
- TTL: `http` and `limit` rows 90 days; domain, gateway and inventory rows 400 days (configurable; the accounting
  retention requirement is the user's to confirm before prod).
- Schema managed by versioned SQL files applied by the service at start (`eventlog.schema_version`), idempotent.

### Retention and personal data (decided in the phase 1 review, 2026-12-04)

The log is kept long (400 days) in a store with weaker access control than the service databases, so it holds
only what a trace needs. Before a payload is stored (`backend/internal/platform/pii`, also for rejected
records): e-mail → `a***@domain`; phone → last 3 digits; a person's name (`fullName`, `buyerName` and the
like) → initials, because the customer id is the key and the name adds nothing to a trace; any field whose
key has the word token / secret / signature / password / otp / card / cvv / cookie / authorization / api key →
dropped; free text has e-mail addresses and phone numbers masked in place. Credentials whose key says nothing
are masked by path: the ticket code (`tickets[].code` of `tickets.issued`, which the check-in app accepts
typed by hand) keeps its last 3 characters. The event messages were audited for other credentials (QR
payloads, tokens, device secrets, enroll codes, OTPs): none is carried by a domain event today; a new event
type must be checked the same way before it ships (the rule list is `maskRules` in
`backend/internal/eventlog/decode.go`). Ids, order codes and IPs are kept: they are the lookup keys. A change
of these rules is applied to what is already stored by emptying the log store and replaying the group
(runbook), since Kafka still holds the last 7 days. Every trace lookup is logged with the staff id and its
parameters until the audit topic of phase 2 carries it.

### Reading it (staff)

- `GET /v1/admin/trace?orderId|orderCode|txn|customerId|requestId|jti|deviceHash|ip&from&to&limit` on the eventlog
  service, staff auth like the other admin routes, backoffice listener only: a time-ordered list of events with
  source, service, type, status and the masked payload. At least one identifier is required; a time window is
  required for `ip` / `deviceHash`.
- `GET /v1/admin/trace/checks` — the detection queries over a time window: orders with more than one succeeded
  payment; seats with more than one live ticket (phase 2 data); devices / IPs with more than N customers; customers
  whose join → redeem → order timing is below a human floor. Read-only; results are leads for staff, never
  automatic action.
- Admin page `#/trace` ("Truy vết"): one search box + window, the timeline, and the checks. Links from the sales
  reconciliation rows and the risk-flag rows.

### Failure behaviour

| Down | Selling | Log |
|---|---|---|
| ClickHouse | unaffected | eventlog retries; Kafka holds records for the topic retention (7 d) |
| eventlog service | unaffected | same; catches up on restart |
| Kafka | unaffected (outbox keeps domain events) | direct audit records produced meanwhile are dropped and counted; domain and inventory events arrive later through the outbox |

The gap in the last row is accepted and visible (`dticket_auditlog_dropped_total`); anything that must not be lost goes
through the outbox.

### Deployment

- Dev compose: `clickhouse` (official `clickhouse/clickhouse-server`, a pinned LTS tag, one node, named volume,
  password, not published outside localhost) and `eventlog` (1 replica; in `docker-compose.scale.yml` ×2).
  Approved by the user on 2026-12-04 ("ok tôi cần 1 service log như ghi clickhouse và async qua kafka").
- (Phase 3, not built as of 2026-12-06: only the gateway's `upstream eventlog` exists in `deploy/k8s/components/web-upstreams`.) k8s base + overlays: `eventlog` Deployment, HPA 1–4 on CPU in prod, NetworkPolicy (egress Kafka + ClickHouse,
  ingress from the web gateway only for `/v1/admin/trace`). ClickHouse itself in prod is managed (ClickHouse Cloud
  on GCP) or self-hosted on GKE — **open decision for the user before prod**; dev-hpa points at the compose
  ClickHouse.
- Topics added to `kafkax/topics.go`; DLQ not needed (rejected rows go to ClickHouse).

## Phases

1. ClickHouse in compose, the `eventlog` service consuming the existing domain topics, schema, trace API, `#/trace`
   page, docs and runbook, tests (integration against a ClickHouse test container, replay idempotency, bad record,
   ClickHouse down then back).
2. Producer library + `dticket.log.audit.v1`; `http`, `gateway`, `limit` records from commerce, queue, identity;
   masking tests; a load check that the buy path's p95 does not move with the log on, off, and with Kafka down.
3. Inventory transitions through the outbox; the checks endpoint and UI; k8s manifests.

## Phase 2 as built (2026-12-04)

- Record schema: one protobuf message, `dticket.events.v1.AuditRecord` (`proto/dticket/events/v1/audit.proto`),
  written as protojson like the domain events; `kind` = http | gateway | limit.
- `AUDITLOG_ENABLED` is on by default in development / test and **off in production until it is set**; turned
  on there it needs `AUDITLOG_HASH_SALT`. No k8s manifest sets either yet (phase 3).
- The route list, the emission points and the masking rules: `docs/system/modules.md`, `platform/auditlog`.
  There is no hold route: a hold is made by `POST /v1/me/orders`. Reads are not logged, `GET /v1/me/orders/{id}`
  included (the result page polls it). catalog, ticketing and notification do not carry the middleware.
- "edge rate limit" of the `limit` record: the edge's own 429s never reach a service and are not in the log.
- E-mail addresses and phone numbers of a sign-in are not masked-and-kept: only their salted hash leaves the
  process (`subject_hash`); nothing else of an `http` record carries one.
- After the phase 2 review: the request id is always made by the server (a client's `X-Request-Id` is kept only
  as `attrs.client_request_id`); hashes are HMAC-SHA256 keyed with the salt, 128 bits; the queue and the Kafka
  client are bounded by bytes as well (`AUDITLOG_MAX_BUFFER_BYTES`, 32 MiB each); limit records are capped at
  50 a second per rule; metrics are `dticket_auditlog_*`; rejected audit records follow the short TTL.
- The Kafka client holds a record it cannot deliver for 15 s, then drops it. A connected producer costs about
  30–35 MiB of memory per process (measured on commerce).
- Load check and its limits: `docs/system/operations.md`, eventlog section.

## Left to the builder

Exact ClickHouse tag (current LTS), Go client choice (`clickhouse-go` v2 native protocol expected), column codecs,
batch sizes, the exact route list for the `http` record, and the human-floor thresholds of the timing check
(configurable).
