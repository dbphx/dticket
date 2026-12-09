# Architecture v2 — core/app services, Kafka backbone, Ory Kratos, go-kratos, sagas, database per service

Date: 2026-12-09 · Ticket: GO-API-148 · Related: `docs/superpowers/specs/2026-12-09-db-per-service-design.md`
(GO-API-147, plan `docs/superpowers/plans/2026-12-09-db-per-service.md`), `docs/system/*` (the code today).

Two products share a name. Here **Ory Kratos** is the identity server (ory.sh) and **go-kratos** is the Go
microservice framework (github.com/go-kratos/kratos). They are unrelated.

## 1. Intent

Rebuild the backend for a real production launch, on six decisions of the owner:

1. **Two tiers of services.** *Core services* are domain-neutral and reusable by future verticals (merchandise,
   e-commerce); they know nothing about events, shows or seats. *App services* hold one vertical's business;
   ticketing is the first app (§5).
2. **Kafka is the data backbone.** Data crosses a service boundary as events (outbox → relay → topic → inbox /
   projection); gRPC only for the synchronous queries and commands that cannot be eventual (§6).
3. **Ory Kratos** owns credentials, login, recovery, verification and sessions, for customers and staff. Today
   customer auth is hand-written (`backend/internal/identity/{otp,password,session,token,ratelimit}.go`),
   `OTP_MODE=real` is refused at startup ("no SMS/email provider yet", `internal/api/config.go`), and staff login
   does not exist (`adapters.RealStaffAuth` answers 401; `apps/admin` sends `X-Dev-Staff`) (§7).
4. **go-kratos** is the service framework and layout; it absorbs the never-started `core` / `app` source split (§8).
5. **Sagas** for transactions that cross services, orchestrated by the commerce core for the order lifecycle (§10).
6. **Database per service on three Cloud SQL instances** — GO-API-147; this spec only amends it (§11).

## 2. Goals, non-goals, anti-goals

Goals
- Customers: password login, code login by SMS / e-mail, registration, recovery, verification, with a real
  delivery provider behind a named interface. Staff: login with mandatory second factor (TOTP / WebAuthn), roles.
- A second vertical can be added by writing app services only: no code change in a core service.
- Every service ends on go-kratos (API-first protos, `biz` / `data` / `service` / `server`, wire), one platform.
- No hot-path regression: `POST /v1/me/orders`, payments, IPN and the waiting room get **no** new synchronous
  dependency and no new network hop. Inventory invariants stay inside one database transaction.
- Public HTTP contract byte-compatible except the auth endpoints of §9.
- Every cross-service business transaction has an owner, a durable state, a deadline and a staff view.

Non-goals
- Multi-tenancy (several operators on one installation): not modelled. Only `vertical` is (§5.5).
- Social login / OIDC, SAML, SCIM (the last two are Ory Enterprise only); Ory Hydra, Oathkeeper, Keto.
- A schema registry, a service registry, a service mesh, a workflow engine (each argued where it comes up).
- Changing the Redis contract (`contracts/wrredis`), the inventory SQL semantics, or the waiting-room Lua.

Anti-goals (must not happen)
- A big-bang rewrite that halts go-live or leaves `main` unshippable for more than one phase.
- Losing a guarantee of `docs/system/idempotency.md`: no oversell, no double charge / refund / ticket.
- Splitting hold, order and stock counters across databases for the sake of the tier diagram (§5.3).
- A per-request call to an identity server on checkout or `/wr/v1/*`; a second source of truth for "blocked".

## 3. Verified external facts (2026-12-09)

| Fact | Value | Source |
|---|---|---|
| Ory Kratos latest stable | **v26.2.0** (2026-03-20); before it v25.4.0, v1.3.1 | https://github.com/ory/kratos/releases |
| Official image | `oryd/kratos:v26.2.0` (also `-distroless`), multi-arch | https://hub.docker.com/r/oryd/kratos/tags |
| Licence | Apache-2.0. Enterprise-only: SCIM, SAML, organizations, **CAPTCHA** | https://github.com/ory/kratos |
| Databases, scaling | PostgreSQL / MySQL / CockroachDB; stateless ("add capacity by starting more containers"); admin API must not be public | https://www.ory.com/docs/kratos/guides/production |
| Code method | `selfservice.methods.code.{passwordless_enabled,mfa_enabled,passwordless_via,mfa_via}` (`any\|email\|sms`); schema identifier `credentials.code.identifier: true, via: "sms"\|"email"`; SMS login + registration + recovery since v25.4.0 | https://www.ory.com/docs/kratos/passwordless/one-time-code |
| SMS delivery | courier HTTP channel `courier.channels[{id: sms, type: http, request_config{url, method, body (jsonnet: ctx.recipient, ctx.body, ctx.template_type), headers, auth}}]` | https://www.ory.com/docs/kratos/emails-sms/sending-sms |
| Session → JWT | `session.whoami.tokenizer.templates.<k>{jwks_url, claims_mapper_url, ttl, subject_source: id\|external_id}`; `GET /sessions/whoami?tokenize_as=<k>` | https://www.ory.com/docs/identities/session-to-jwt-cors |
| AAL | `session.whoami.required_aal`, `selfservice.flows.settings.required_aal` = `aal1\|highest_available`; step-up `…/login/browser?aal=aal2[&refresh=true]` | https://www.ory.com/docs/kratos/mfa/step-up-authentication |
| Import | `PATCH /admin/identities` (batch, per-item result); `hashed_password` accepts argon2id PHC (m ≤ 1 GiB, t ≤ 10, p ≤ 16), re-hashed to the configured hasher; `verifiable_addresses` importable | https://www.ory.com/docs/kratos/manage-identities/import-user-accounts-identities |
| Webhooks | `hook: web_hook` before / after login, registration, recovery, verification, settings; `response.parse` / `can_interrupt` can block; `ctx.flow.transient_payload` | https://www.ory.com/docs/guides/integrate-with-ory-cloud-through-webhooks |
| go-kratos latest | **v3.0.0** (26 Jun 2026), module `github.com/go-kratos/kratos/v3`, `go 1.25.0`. Last v2: **v2.9.2** (v2.9.0 retracted) | https://github.com/go-kratos/kratos/releases, https://raw.githubusercontent.com/go-kratos/kratos/main/go.mod |
| go-kratos layout | `api/`, `cmd/`, `configs/`, `internal/{biz,data,service,server}`, `third_party/`, wire, `make api\|config\|all` | https://github.com/go-kratos/kratos-layout |

Not verified; confirm in the spike of the phase that first needs it: Ory Kratos behind a transaction-mode pooler;
`external_id` on identity create in the open-source build (implied by `subject_source: external_id`); the batch
limit of `PATCH /admin/identities`; the whoami error for insufficient AAL; whether `kratos-layout` targets v3; a
v2 → v3 migration guide (release notes say only "update kratos modules to v3").

**Oathkeeper / Keto:** optional, not adopted. nginx is the gateway and services verify a locally minted JWT
(§7.4); staff authorization is five static roles (§7.6). Each would be a new image and a new hop.

## 4. Approaches (route to the target)

| | (a) Big-bang rewrite | (b) Strangler, service by service | (c) Keep framework; Ory Kratos + conventions only |
|---|---|---|---|
| What | new tree, every service rewritten, one cutover | Ory Kratos, sagas and the tier rules land on today's code; then go-kratos per service behind the same HTTP / gRPC / Kafka contracts; proven packages move as libraries | no go-kratos; folders reorganised |
| Cost | ~62 packages, 49 int-test files, e2e, chaos, k6 re-proven at once | same code moved, spread over phases; two layouts coexist for months | smallest |
| Risk | go-live stops for the whole rewrite; every guarantee re-proven in one release; rollback = "the old system" | per-service risk, image-level rollback; needs discipline so the old tree shrinks | none technical; does not deliver go-kratos |
| Go-live | blocked until done | unblocked after P0–P3 | unblocked after P0–P3 |

**Recommendation: (b).** All services end on go-kratos, as decided; the route is incremental. Said plainly:
go-kratos adds **no user-visible capability** — it buys a uniform layout, compile-time boundaries and generated
transports. The go-live blockers are closed by Ory Kratos (P1, P2) and sagas (P3), which do not need it. The
hot-path code (`inventory`, `guard` + Lua, `wr/core`, `wr/store`, `outbox`, `kafkax`, `outboxrelay`, `jobs`,
`idempotency`) is **moved, not rewritten**; its tests move with it and pass unchanged.

## 5. Service tiers

### 5.1 Core services (domain-neutral)

| Core service (deployable) | Generic responsibility | Ticketing-specific today → where it goes | Extension points |
|---|---|---|---|
| **identity** (+ Ory Kratos) | customer profile and state, staff and roles, token exchange, block / unblock | nothing | identity schemas; `customer-state` topic |
| **commerce** — modules `ordering`, `inventory`, `payment`, `risk`, `guard` (one deployable, one database; §5.3) | order lifecycle + saga orchestrator; stock, holds, oversell guarantees; gateways, IPN, refunds, reconciliation; anti-abuse at checkout | table and field names (`ticket_type`, `show_seat`, `sale_event`, `sale_show`); "show started" rule; seat picking (`inventory/best.go`); display labels in `OrderSnapshot`; it **consumes an app topic** (`catalog.event-state`) | generic keys (§5.2); `provider.PaymentGateway`; core-owned inbound topics `scope-state`, `fulfilment`; per-vertical config |
| **notification** | templates, e-mail / SMS providers, Ory courier target, delivery log, resend | the ticket e-mail is hard-wired: group `notification` **consumes an app topic** (`ticketing.ticket`) and `mail/templates` holds the ticket layout | inbound topic `notification.request`; template registry keyed `(vertical, template)`; `provider.{SMSSender,MailSender}` |
| **queue** (today `waitingroom`, `cmd/queue`) | virtual queue protecting an opaque `resource_id`; admission tokens; Lua hot path | the resource is an event id by convention only; it **consumes an app topic** (`catalog.event-state`) for open / cancel | resource state from `commerce.scope-state`; availability from `commerce.availability` (core ↔ core) |
| **eventlog** | every topic → ClickHouse; trace by order / customer / request; audit sink | none (payloads are opaque JSON) | `vertical` column; new topics by declaration |

**Embedded core modules** (reused as code, deployed inside the service that needs them, tables in that service's
database): `modules/media` (presign, process, variants, sweep — today inside catalog). A separate media service
would be one more deployable, database and hop for a feature only backoffice uploads use; extract when a second
vertical wants a shared asset library. `platform/*` (outbox, relay, jobs, saga, idempotency, rate limit, audit
log, PII) is infrastructure, not a tier.

### 5.2 Generic vocabulary of the commerce core

| Generic | Ticketing meaning | Merchandise meaning | Today |
|---|---|---|---|
| `vertical` | `ticketing` | `merch` | absent (implicit) |
| `scope` (two levels: `scope_group`, `scope`) — the unit of sale control: on sale / stopped / cancelled, `closes_at` | event, show | shop / collection, drop | `sale_event`, `sale_show` |
| `sku` — a countable stock item inside a scope, with buckets | ticket type (+ zone bucket) | product variant | `ticket_type`, `ticket_type_bucket` |
| `unit` — an individually addressable stock unit `(sku, group_key, row_key, ordinal, rank)` | seat | serial-numbered item (rare) | `show_seat` |
| `hold`, `order`, `order_line`, `payment_attempt`, `refund` | same | same | same |
| `fulfilment` — what the app does after payment | issue tickets (QR) | pick / ship | `tickets.issue` |
| `display` — opaque JSON the app attaches to scope / sku, copied into order lines | event, show, venue labels | product title, image | columns of `sale_event` / `sale_show` |

Rules: the core stores and returns app ids and `display` as opaque values. "Best available" becomes a generic
picker over `(group_key, row_key, ordinal, rank)` — contiguous units in one row, lowest rank first — which is what
`best.go` computes from seat rows today. "Show started → no late re-acquire" becomes `scope.closes_at`.
Public JSON keeps its v1 field names (`showId`, `ticketTypeId`, `seatIds`) as **aliases** of `scopeId`, `skuId`,
`unitIds` (proto `json_name`): the names leak, the semantics do not; a new vertical uses the generic names.
Physical table renames (`ALTER TABLE … RENAME`, metadata-only) happen in the commerce phase, with
`inventory/invariants.sql` updated in the same commit and the int + chaos suites as the proof.

### 5.3 The hard constraint: where the transaction boundary stays

Today hold + order + stock counters + payment attempt live in one database so that (1) creating an order is one
transaction under one lock order (`docs/system/flows.md` §0), and (2) the pivot `payments.Apply` — attempt
`SUCCEEDED` + `ConvertHoldToSold` + order `PAID` + outbox — is atomic and races hold expiry under row locks.

| Option | Sale-open peak | Failure modes added | Verdict |
|---|---|---|---|
| **X. One deployable `commerce`, one database, modules with enforced boundaries** | unchanged: 0 hops, 1 commit on hold (p95 target 50 ms) | none | **Now** |
| Y. `payment` extracted (own database); `ordering` + `inventory` together | hold path unchanged; capture becomes `payment.captured` → ordering confirms (two commits, Kafka between) | every capture can meet an expired hold: more `LATE_PAYMENT` refunds; "paid, not yet confirmed" window visible to the buyer; IPN acknowledged before stock is converted | **Later, first extraction candidate** — when a second vertical brings a separate merchant / PCI scope or a payments team |
| Z. `inventory`, `ordering`, `payment` each a service with a database (reserve → create order → pay → confirm / release) | +2 gRPC hops and +1 commit per hold at the moment load is highest; a slow ordering service turns into reserved-but-orderless stock exactly when stock is scarce | orphan reservations until TTL (stock hidden during the rush); hold expiry decided in two places; compensation traffic amplifies an incident; oversell still impossible but "sold out" appears early | **Rejected** for the foreseeable future |

In every option the inventory invariants (CHECK constraints, conditional updates, `FOR SHARE` / `FOR UPDATE`
order) stay in a single database transaction; under Z that database would be inventory's and *order creation*
would become the saga. **Recommendation: X.** Boundaries inside `commerce` are real but in-process:
- packages `services/core/commerce/internal/biz/{ordering,inventory,payment,risk,guard}`; a module calls another
  only through its exported Go API, which takes the caller's `pgx.Tx` (that is how one transaction spans modules);
- a table-ownership map (`ordering`: orders, order_item, idempotency, saga; `inventory`: scope, sku, bucket, unit,
  hold; `payment`: payment_attempt, refund, incident, method config, gateway health; `risk`: risk_flag, …) and
  `TestModuleTableOwnership`: a SQL literal in module M names only M's tables;
- one schema `commerce` stays (GO-API-147 §3.1 untouched). A schema per module is the first step of an
  extraction (`ALTER TABLE … SET SCHEMA`), not a prerequisite — it would rewrite qualified names, triggers and
  baselines today for no runtime benefit.
Separate deployables with their own database **now**: identity, commerce, notification, queue, eventlog (core);
catalog, ticketing (app) — the seven that exist.

### 5.4 App services

**Ticketing vertical:** `catalog` (events, shows, venues, seat maps, zones, media via `modules/media`, catalog
backoffice API; pushes scope / sku / unit definitions to commerce) and `ticketing` (ticket issuance and QR, "Vé
của tôi", check-in devices and scanning — the vertical's fulfilment). **No backoffice BFF service:** `apps/admin`
composes core and app admin APIs through the nginx `:8081` table, as today; a BFF would be a new deployable and
a hop that owns no data. Revisit if a page needs cross-service joins that projections cannot serve.

**A future `merch` vertical** adds `services/app/merch/{catalog,fulfilment}` and nothing else: its catalog
calls `InventoryAdminService` with `vertical=merch` and publishes `scope-state`; buyers use the same order and
payment endpoints with generic field names; `fulfilment` consumes `commerce.order` (filter `dt-vertical=merch`),
ships, and reports on `commerce.fulfilment`; e-mails go out through `notification.request` with its own
templates; identity, risk, queue and eventlog work unchanged. Per-vertical configuration is data, not code (§5.5).

### 5.5 Dependency rules and multi-vertical keys

- app → core: allowed (gRPC in the allow-list, core topics). core → app: **forbidden** — no import, no gRPC
  call, no consumption of an app-owned topic. core ↔ core: Kafka events or declared gRPC only. app ↔ app of
  different verticals: forbidden.
- Today's violations, all fixed by core-owned inbound topics (§6.2): `commerce.catalog-projection`,
  `waitingroom.event-state` / `waitingroom.availability` (catalog part), `notification` ← `ticketing.ticket`.
- One test, `platform/arch.TestTierRules`, checks three tables against the code: (1) the Go import graph
  (`services/core/**` never imports `services/app/**`; no service imports another's `internal`), (2)
  `grpcx.Allowlist` annotated with tiers (no core caller of an app service), (3) the topic ownership table of
  `platform/kafkax/topics.go` (owner, tier, producers, consumer groups): no core group on an app topic, every
  producer declared.
- `vertical text NOT NULL` on core rows that belong to one vertical (`orders`, scope / sku tables, `refund`,
  `saga`, notification messages, queue sessions), default `'ticketing'` for existing rows; header `dt-vertical`
  on every event. Per-vertical configuration: `payment_method_config(vertical, method, …)` and merchant
  credentials `PAYMENT_<VERTICAL>_<PROVIDER>_*` (fallback to today's unprefixed names for `ticketing`);
  notification `(vertical, template)` and sender identity `MAIL_FROM_<VERTICAL>`; risk rule sets per vertical.

## 6. Kafka backbone

### 6.1 When gRPC is still allowed

Every entry of `grpcx.Allowlist` carries its reason; anything else is an event.

| Call | Why synchronous |
|---|---|
| catalog → commerce `SaleStateService` (stop / resume / cancel) | must be in force before the admin is answered; an eventual stop-sale sells cancelled stock |
| catalog → commerce `InventoryAdminService` writes | capacity edits are validated against sold / held counts and refused synchronously |
| catalog → commerce `ReportService`, `GetInventory`; notification → commerce `OrderQueryService` | backoffice reads; candidates for projections later |
| commerce → identity `GetBuyerProfile` | fallback only when `customer_proj` is behind the token's `cv` |
| commerce, queue → identity `CustomerAdminService.{Block,Unblock}` | a block must hold at once |
| queue → identity `ListLockedCustomers` (every 2 s) | **to be removed**: the queue consumes `customer-state` instead (P3) |

### 6.2 Topics

Naming: `dticket.<service>.<entity>[-state].v<N>`; `<service>` is the owner's deployable name. Core services
use their name; an app service of a new vertical uses `<vertical>-<service>` (`dticket.merch-catalog.…`). Existing
names are kept as they are (no rename: retained data, offsets and eventlog history depend on them).

| Kind | Rule | Retention | Consumer on poison |
|---|---|---|---|
| **state** (`…-state`) | full snapshot per key, monotonically versioned, compacted; consumers apply only a newer version | compact (+ `min.compaction.lag.ms` 1 h) | **block** (skipping a cancel or a lock is a business error), `alert=P1` |
| **fact** | something happened; immutable; ordered per key | 7 days | 5 tries → `dticket.dlq.<group>.v1` (30 days), `alert=P1` |
| **inbound** (core-owned, written by apps or other services) | request / report to a core service, idempotent by `dt-idempotency-key` | 7 days, or compact for inbound state | as fact, or block for inbound state |
| **log** (`dticket.log.audit.v1`) | best effort, `acks=1`, never on a business path | 7 days | drop to `eventlog.rejected` |

| Topic | Tier · owner | Kind | Key (ordering scope) | Producers → consumer groups |
|---|---|---|---|---|
| `dticket.identity.customer-state.v1` | core · identity | state | customerId | identity → `commerce.customer-projection`, `waitingroom.customer-state` (new) |
| `dticket.commerce.order.v1` | core · commerce | fact | orderId | commerce → `ticketing`, `waitingroom.orders`, future `merch-fulfilment` |
| `dticket.commerce.payment.v1` | core · commerce | fact | orderId | commerce → (eventlog only) |
| `dticket.commerce.availability.v1` | core · commerce | state | scopeId (showId) | commerce (publisher, 500 ms) → `waitingroom.availability`, `catalog.availability` |
| `dticket.commerce.scope-state.v1` **new** | core · commerce | inbound state | scopeGroupId (eventId) | catalog (and future app catalogs) → `commerce.scope-projection`, `waitingroom.scope-state` |
| `dticket.commerce.fulfilment.v1` **new** | core · commerce | inbound fact | orderId | ticketing (future `merch-fulfilment`) → `commerce.saga-replies` |
| `dticket.notification.request.v1` **new** | core · notification | inbound fact | idempotency key's entity (orderId) | ticketing, any service → `notification` |
| `dticket.notification.email.v1` | core · notification | fact | orderId | notification → `commerce.saga-replies` (finally written) |
| `dticket.waitingroom.session-state.v1`, `…revocation.v1` | core · queue | state, fact | queueId | queue → `commerce.wr-projection` |
| `dticket.catalog.event-state.v1`, `dticket.catalog.event.v1` | app · catalog | state, fact | eventId | catalog → `ticketing.show-schedule` (app only) |
| `dticket.ticketing.ticket.v1` | app · ticketing | fact | orderId | ticketing → (app consumers, eventlog) |

`scope-state` carries the generic projection commerce and the queue need (state, version, `closes_at`,
`display`); catalog writes it and `event-state` from the same outbox transaction. Group ids: `<consumer
service>.<purpose>`; the queue keeps the `waitingroom.*` prefix (renaming a group abandons its offsets).
Ordering guarantee: per key, per source (`dt-seq` + `dt-seq-src`), because `outbox.Add` is called after the
aggregate's row lock and one relay leader per schema publishes in `seq` order; nothing is ordered across keys.
Partitions dev / prod stay 6 / 12 for `order` and `audit`, 3 / 6 otherwise; RF 3, `min.insync.replicas=2`.

### 6.3 Envelope and schemas

The envelope stays **record headers + a protojson value** (the value equals `outbox.payload`, so `payload->>`
debugging and eventlog keep working). Headers: `dt-event-id` (UUIDv7, the dedupe key), `dt-event-type`,
`dt-schema` (proto full name incl. version), `dt-occurred-at`, `dt-aggregate`, `dt-seq`, `dt-seq-src`,
`traceparent` / `tracestate`, and new: `dt-vertical`, `dt-idempotency-key` (business key of an inbound request or
saga step, e.g. `<sagaId>:FULFIL:execute`). No tenant field (non-goal).

Schemas: protobuf under `api/dticket/events/v1` (package name unchanged: `dt-schema` values in retained records
depend on it), one file per owning service. Compatibility, enforced by `buf breaking` (category `WIRE_JSON`,
against `main`): add fields only; never rename, renumber or retype (JSON names are the wire); enum values
add-only; consumers decode with unknown fields discarded and must tolerate unknown enum values; a breaking
change is a new message on a `.v2` topic, dual-published for one retention period. **No schema registry:** every
producer and consumer is built from this repository by one CI, the header names the type, and `buf` is the gate;
a registry is new stateful infrastructure that pays off only when a producer or consumer lives outside this
repo — revisit then.

### 6.4 Replay, rebuild, analytics, production

- **DLQ replay:** `cmd/kafkatopics dlq-replay -group <g> [-offset N]` (`ops/runbooks/dlq-replay.md`); handlers
  are idempotent by `inbox` or version guard, so replay is safe by construction.
- **Projection rebuild** (`ops/runbooks/projection-rebuild.md`), required property — *every projection can be
  rebuilt from a compacted topic or a backfill command*: stop the group → truncate the projection → reset the
  group to earliest → start (version guards make it idempotent). Projections fed by 7-day fact topics are
  rebuilt by the owner's backfill, which re-emits snapshots without bumping versions (`identity
  -backfill-customer-state`, `migrate -backfill-event-state`, new `catalog -backfill-scope-state`).
  `TestEveryProjectionHasRebuild` walks the ownership table.
- **Sagas** ride on it: a step's command is a fact the participant already consumes (`order.paid`,
  `order.refunded`) carrying `dt-idempotency-key`; the reply comes back on a commerce-owned inbound topic (§10).
- **eventlog:** consumes every domain topic and the audit topic from the earliest offset, one ClickHouse batch
  per member, commit after insert; payloads stay opaque JSON, plus a `vertical` column from the header.
  Analytics and tracing read ClickHouse; it is never a source of truth and never on a business path. Its k8s
  deployment is still open ("đợt 3": `/v1/admin/trace` answers 502 on k8s) — scheduled in P5.
- **Production:** Google Managed Service for Apache Kafka, three zones, as in `ops/runbooks/gcp-setup.md` §6
  (start `--cpu=3 --memory=3GiB`; the audit topic is the volume driver — size on its throughput, and it may
  lose records by design). Auth: **TLS + SASL PLAIN** with a service-account key (`KAFKA_TLS=true`,
  `KAFKA_SASL_MECHANISM=PLAIN`), the same mechanism dev uses; OAUTHBEARER stays rejected (needs a local auth
  server for the Go client); the cost is key rotation, in the runbook. Producers: idempotent, `acks=all`
  (audit: `acks=1`). Kafka down: writes continue (outbox absorbs), projections go stale, relay backlog alert
  (`ops/runbooks/kafka-outage.md`); the buy path does not produce synchronously.

## 7. Identity and authentication (Ory Kratos)

### 7.1 Two Ory Kratos deployments of one image

| | `kratos-customer` | `kratos-staff` |
|---|---|---|
| Public API `:4433` reachable from | buyer edge `:80` at `/kratos/` | backoffice listener `:8081` at `/kratos/` only |
| Admin API `:4434` | cluster-internal, only `identity` (NetworkPolicy) | same |
| Database (instance C) | `kratos_customer` | `kratos_staff` |
| Methods | `password`, `code` (passwordless, `passwordless_via: any`) | `password`, `totp`, `webauthn`, `lookup_secret`; `code` off |
| Registration | enabled | **disabled** (staff are created by an admin through identity) |
| AAL | `required_aal: aal1` | `highest_available`; no second factor → no staff token (§7.4) |
| Session cookie | `dt_ks`, 720 h, `SameSite=Lax` | `dt_kss`, 12 h, `SameSite=Strict`, backoffice host only |

Why two: Ory Kratos has one `serve.public.base_url`, one set of `selfservice.flows.*.ui_url`, one global
methods block and one `required_aal`. One instance would expose staff login on the buyer origin and couple
every customer-flow change to staff auth. Cost: ~2 small pods and a tiny database; benefit: P1 ships before P2.

### 7.2 Identity model

`customer.schema.json` traits: `phone` (E.164; code identifier `via: sms`; verification and recovery by SMS),
`email` (optional; code identifier `via: email`), `username` (optional; password identifier; pattern of
`identity.usernameRe`). Profile data (`full_name`, `date_of_birth`, `gender`, `locale`, `contact_email`) stays
in `identity.customer`: its writes share a transaction with the outbox (`identity.EmitState`), and traits are
user-editable by design. `staff.schema.json` traits: `email`, `name`. **Roles are not traits:**
`metadata_public.roles` (admin API only, visible in the session).

Link: the customer id stays the key everywhere (`sub`, orders, projections, tickets). New column
`identity.customer.kratos_identity_id uuid UNIQUE`; the Ory identity carries `external_id = customer.id`. New
table `identity.staff (id, kratos_identity_id unique, email, name, roles text[], status, created_at, updated_at)`
— the record audit logs and `x-dticket-actor` refer to.

### 7.3 Flows and gateway

Browser apps use Ory Kratos **browser flows over AJAX** (cookies + the flow's `csrf_token`) with our own UI
(`apps/web/src/login.ts`, new `apps/admin/src/login.ts`). Native / API flows are not used: there is no native
app, and the check-in PWA authenticates as a **device** (`internal/checkin/deviceauth.go`), unchanged.

- nginx: `:80 /kratos/` → `kratos-customer:4433`; `:8081 /kratos/` → `kratos-staff:4433`; no route to any
  `:4434` (`infra/compose/nginx-check.sh` and `tools/k8s/manifests.test.mjs` assert it).
- **Abuse gate** (open-source Ory Kratos has no CAPTCHA and no rate limiter): `POST
  /kratos/self-service/(login|registration|recovery|verification)` passes an nginx `auth_request` to identity
  `GET /internal/authgate` (original URI, client IP, `X-Turnstile-Token`): Turnstile verification
  (`LOGIN_TURNSTILE=off|log|enforce`, existing verifier) + per-IP limit (existing `ratelimit`) → 204 / 403 / 429;
  plus `limit_req` on `/kratos/self-service/`.
- **SMS budget** at the sender (§7.7): per destination and global caps; a capped message is dropped silently, so
  the browser never learns whether a number exists or was throttled.

### 7.4 Session verification: a local JWT minted by identity, never whoami on the hot path

Options: (1) each service calls `GET /sessions/whoami` per request; (2) Ory tokenizer JWT verified locally;
(3) **identity exchanges the Ory session for today's access token.** Chosen: (3).

`POST /v1/auth/refresh` keeps its path and response (`{accessToken, expiresIn, customer}`); it reads `dt_ks`
instead of `dt_rt`, calls `kratos-customer` whoami in-cluster (300 ms deadline), maps `external_id` → customer,
syncs (§7.5) and mints the **same** EdDSA token (`identity.Signer`; claims `sub, sid, phone_verified, blocked,
account_created_at, cv`; 900 s; JWKS `/v1/auth/.well-known/jwks.json`).

Latency reasoning: checkout and the waiting room verify a signature in memory (`platform/jwks`: 5 min cache,
stale-if-error 1 h) — 0 network calls, and an Ory Kratos outage does not stop a buyer who holds a token or a
queue position. (1) adds a database read on instance C to every order and every `/wr/v1/*` poll (10^5 pollers =
thousands of rps). (2) cannot carry `cv` and `blocked` without writing dticket state into Ory Kratos on every
customer write, and changes issuer and keys for every verifier. With (3) whoami runs once per buyer per 15 min:
100 000 concurrent buyers ≈ 111 rps. Revocation latency is what it is today: ≤ 15 min by expiry, immediate for
a block (Redis marker `id:blocked:{cid}`).

The exchange refuses a session whose `authenticated_at` is older than 90 days and extends it (admin `PATCH
/admin/sessions/{id}/extend`) at most daily — spec 04's absolute 90 d / sliding 30 d.

Staff: `POST /v1/staff/auth/token` (`:8081` only) exchanges `dt_kss` for a token with `aud=backoffice`, claims
`sub = staff.id, roles, aal, auth_time`, 300 s; refused unless the session is `aal2` and the staff row active.
`adapters.RealStaffAuth` becomes `JWTStaffAuth` (the `StaffAuth.Verify(ctx, headers)` interface keeps its shape;
roles go into the context); catalog, commerce, ticketing, notification, queue and eventlog get it by
`STAFF_AUTH_MODE=real` + `IDENTITY_JWKS_URL`. `mock` (`X-Dev-Staff`) stays dev / test only.

Service-to-service (mTLS, SAN = caller, `grpcx.Allowlist`) and admission tokens (the queue's signer): unchanged.

### 7.5 Keeping `customer-state` flowing

Only `identity.EmitState`, inside an identity transaction, produces `customer-state`. Two feeders:
- **The exchange is authoritative.** On each refresh identity compares the whoami identity (traits,
  `verifiable_addresses`, state) with its `customer` row; on a difference, or no row yet, it upserts and calls
  `EmitState` in one transaction, then mints with the new `cv`. A token's `cv` is never ahead of the outbox, and
  a lost webhook heals at the next refresh.
- **Webhooks shorten the delay:** `after` hooks of registration, settings and verification → `POST
  http://identity:9121/internal/kratos/hooks/{event}` (`X-Hook-Key: $KRATOS_HOOK_API_KEY`). The registration hook
  is blocking (`response.parse: true`): no identity without its `customer` row and `external_id`.

Lock / ban (`identity.Admin.Block`): the existing transaction (status, audit, outbox) and Redis marker come
first and remain the enforcement; the transaction also enqueues job `identity.kratos_state` (dedupe
`kratos-state:<customerId>:<version>`) that sets the Ory identity inactive and deletes its sessions. Retried
until done; a failure blocks nothing (the marker already refuses the customer).

### 7.6 Staff authorization

Role claim + `platform/authz.RequireRole`; no Keto. A table test walks every `/v1/admin/*` and `/admin/v1/*`
route and fails on an unmapped one.

| Role | Routes |
|---|---|
| `admin` | everything; staff management `/v1/admin/staff*` |
| `event_manager` | catalog admin, media, queue admin, stop / resume sale |
| `finance` | `/v1/admin/sales*`, refunds, sagas (`/v1/admin/sagas*`), payment incidents |
| `support` | risk flags, block / unblock customer, `/v1/admin/emails*`, `/v1/admin/trace` |
| `gate_manager` | `/v1/admin/shows/{id}/checkin/*`, device enrolment and revocation |

Sensitive actions (cancel event / show, approve refund, resolve saga, block customer, staff management, revoke
device) require `auth_time` ≤ 15 min; else `403 REAUTH_REQUIRED` and the SPA runs `login?aal=aal2&refresh=true`.

### 7.7 Message delivery

Ory courier → notification → provider: `courier.channels` `sms` and e-mail both of type `http` → `POST
http://notification:9125/internal/courier/{sms,email}` (`X-Courier-Key: $COURIER_API_KEY`), so templates,
budgets, audit and provider credentials live in one core service. The seam:

```go
// platform/provider/sms.go
type SMSSender interface { Send(ctx context.Context, to, body, templateType string) (providerRef string, err error) }
```
`SMS_PROVIDER=log|http` (`log` only in development / test), `SMS_HTTP_URL`, `SMS_HTTP_AUTH`, `SMS_SENDER_ID`;
budgets `SMS_MAX_PER_DEST_HOUR` (5), `SMS_MAX_PER_MIN` (300, global circuit), `SMS_ALLOWED_PREFIXES=+84`. The
vendor is an owner decision (§17 Q4). The courier runs as a single-replica Deployment (`kratos courier watch`).

### 7.8 Migrating accounts and sessions

Hashes are compatible: `identity.hashPassword` writes `$argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>` — the PHC
form Ory Kratos imports; the `kratos-customer` hasher gets the same parameters (no re-hash storm).
`cmd/identity -export-kratos` (idempotent, resumable by id): each customer with status ≠ `deleted` and no
`kratos_identity_id` → batched `PATCH /admin/identities` with `external_id`, traits, `hashed_password`,
`verifiable_addresses` (from `*_verified_at`), `state` (`locked` → `inactive`); the id is written back.
Unverified e-mails stay `contact_email` (today's rule: an e-mail is a login only once verified).
`-verify-kratos`: counts by status, every non-deleted customer linked, N sampled logins on a staging copy.

Sessions cannot be imported. With `IDENTITY_LEGACY_SESSIONS=on` (14 days) `/v1/auth/refresh` still accepts
`dt_rt` when no `dt_ks` is present; afterwards at most one re-login per customer. Never cut over inside an
on-sale window. Then `migrations/identity/0000N` drops `session`, `otp_challenge`, `customer.password_hash`,
`password_set_at`, `google_sub`; `OTP_PEPPER` and `OTP_MODE` disappear.

## 8. go-kratos layout

### 8.1 Version, module, tree

Target **go-kratos v3.0.x**, pinned, confirmed by a two-day spike at the start of P4 (one generated service,
custom error encoder, raw handler mount, `Filter`); fallback **v2.9.2** with the same layout. A codebase started
in December 2026 on a line superseded in June 2026 buys a migration it could avoid; the repo is on Go 1.26.
One Go module stays (`github.com/dticket/backend`): several modules add version skew inside one repo without
giving more isolation than `internal/` already does.

```
backend/
  api/dticket/<service>/v1/*.proto     # moved from /proto; google.api.http options, ErrorReason enums
  api/dticket/{events,common}/v1       # Kafka payloads (§6.3), shared types
  gen/                                 # buf: *.pb.go, *_grpc.pb.go, *_http.pb.go, *_errors.pb.go
  services/core/{identity,commerce,notification,queue,eventlog}/
  services/app/ticketing/{catalog,ticketing}/        # later: services/app/merch/{catalog,fulfilment}
      cmd/<name>/{main.go,wire.go,wire_gen.go}  internal/{biz,data,service,server,conf}  configs/config.yaml
  modules/media/                       # embedded core module (§5.1)
  platform/                            # infrastructure + provider interfaces; no business, no tier
  migrations/<db>/                     # per GO-API-147
  cmd/{migrate,kafkatopics,keys,devtls,routes}       # tools
```
Layers: `service` (transport DTO ↔ biz) → `biz` (use cases, entities, repo interfaces; no pgx / redis / http) →
`data` (pgx, Redis, Kafka, gRPC clients). The Go `internal` rule makes "commerce does not read identity tables"
a compile error; `TestTierRules` (§5.5) adds the tier direction. Deployable, database, role, Service and topic
names do **not** change (`catalog` is not renamed `ticketing-catalog`): the tier is a directory and a table.

### 8.2 Cross-cutting decisions

- **API-first:** routes declared in proto with `google.api.http`; HTTP + gRPC generated from one service. Raw
  `net/http` handlers mounted on the go-kratos server (`HandlePrefix` / `Route`) where a shape cannot or must
  not be generated: payment IPN and return, check-in device routes (signature over the raw request-target and
  body), all `/wr/v1/*` (§8.4).
- **Errors:** go-kratos renders `{code, reason, message, metadata}`; a custom `http.ErrorEncoder`
  (`platform/transport/errenc`) renders today's `{"error":{code,message,details}}` with `code = Reason`, status
  = `Code`, `Retry-After` from metadata. Over gRPC `errors.Reason` replaces `grpcx.Error`'s `ErrorInfo.Reason`
  (already the HTTP code string). `TestErrorReasonsMapped` moves and checks the proto `ErrorReason` enums.
- **JSON:** generated handlers use protojson, which renders `int64` as strings and omits zero values. Custom
  codec with `EmitUnpopulated`; **no 64-bit integers in public messages** unless the codec option that emits
  numbers is proven by goldens; timestamps as our own RFC 3339 strings. Safety net: golden replay (§14).
- **Config:** go-kratos `config` (file with `${ENV:default}` placeholders + env), typed by `conf.proto`; the
  environment variable names do not change (ConfigMaps / Secrets untouched); the strict startup validation of
  `internal/api/config.go` and `wr/config` moves to `conf.Validate()` with the same error texts.
- **DI:** google/wire, `wire_gen.go` committed, `wire check` in CI.
- **Logs / metrics / traces:** go-kratos `log.Logger` over the existing `slog` JSON handler (`alert=P1` etc.
  unchanged); Prometheus registry and **metric names unchanged**; go-kratos `tracing` middleware replaces
  `otelhttp` / `otelgrpc`; `traceparent` in outbox rows unchanged.
- **Middleware** (recovery → tracing → logging → auth → rate limit → idempotency → validate → audit).
  HTTP-shaped ones stay `net/http` and are installed with `http.Filter`: idempotency (raw body hash, stored
  response replay), audit log (status, bytes), same-site check, `proxyaddr`. Transport-agnostic ones become
  go-kratos middleware: buyer auth, staff auth + `RequireRole`, deadline-required, caller allow-list,
  protovalidate. PII masking stays in the encoders (`platform/pii`).
- **Discovery: Kubernetes DNS, no registry** (etcd / consul / nacos = new infrastructure, no benefit in one
  cluster). The known gRPC balancing fix: a **headless** Service per gRPC server (`clusterIP: None`), clients
  dial `dns:///commerce-grpc.dticket.svc.cluster.local:9023` with `{"loadBalancingConfig":[{"round_robin":{}}]}`,
  servers set `keepalive.MaxConnectionAge=30s` (+ grace 10 s) so clients re-resolve after a scale-out. It is
  framework-independent and ships in P1 on `grpcx.Dial` / `grpcx.NewServer`; under go-kratos it is
  `grpc.WithEndpoint("dns:///…")`, `grpc.WithOptions(...)`, `grpc.Options(grpc.KeepaliveParams(...))`.

### 8.3 Package map (every `backend/internal/*` package)

| Today | New home | Note |
|---|---|---|
| `platform` (env, envfile, pg, redis, log, healthcheck, text, email) | `platform/{conf,pgx,redisx,logx,health,text}` | `VerifySearchPath` / `VerifyDatabase` in each `data.NewData` |
| `platform/grpcx` | `platform/transport/grpcx` (allow-list + tiers, mTLS, deadline, dial options); errors → `errenc` | constructors replaced by go-kratos `transport/grpc` |
| `platform/{jwks,health,metrics,tracing,auditlog,pii,proxyaddr,reqinfo}`, `pgerr`, `htmlsafe` | same names under `platform/` | internal listener kept as a third server |
| `platform/kafkax`, `platform/outboxrelay`, `outbox`, `jobs` | `platform/{kafkax,outboxrelay,outbox,jobs}` | kept as libraries, registered as go-kratos `transport.Server`s; `topics.go` gains owner / tier / kind |
| `idempotency`, `ratelimit` | `platform/{idempotency,ratelimit}` | |
| `api` (auth, origin, server, RenderError, config) | `platform/{auth,authz,transport/errenc}`; config → commerce `conf` | chi removed in P9 |
| new | `platform/{saga,provider,arch}` | `provider`: `SMSSender`, `MailSender`, `PaymentGateway`, `ObjectStore`, `Turnstile`, `StaffAuth` — the "core provider interfaces" of the dropped proposal |
| `identity`, `blocklist` (writer) | `services/core/identity/internal/{biz,data,service}`, `data/kratos` | otp, password, session, ratelimit deleted in P2; `blocklist` reader → `platform/blocklist` |
| `commerce/{app,commercehttp,instances}`, `commerce` | `services/core/commerce/internal/{server,service,data}` | |
| `orders`, `orders/saleproj` | `…/commerce/internal/biz/ordering` | `saleproj` becomes the `scope-state` projection |
| `inventory`, `inventory/{admin,availability}` | `…/commerce/internal/biz/inventory` (SQL included) | **moved verbatim**: the SQL and lock order are the oversell proof; no biz / data split here |
| `payments` | `…/commerce/internal/biz/payment`; adapters behind `provider.PaymentGateway` | |
| `risk`, `guard`, `guard/lua` | `…/commerce/internal/biz/{risk,guard}` | guard verbatim |
| `notification`, `notification/admin`, `mail` | `services/core/notification/internal/{biz,data,service}` | + courier endpoints, `notification.request` consumer |
| `mail/templates` (ticket e-mail) | `services/app/ticketing/ticketing/templates`, registered as `(ticketing, ticket-issued)` | core keeps only generic templates |
| `wr/{core,controller}`, `wr/{store,keys,pg}` | `services/core/queue/internal/biz/{core,controller}`, `data/{store,keys,pg}` | verbatim; Lua untouched |
| `wr/{httpapi,admin,adapters,config}`, `wr/apihealth` | `services/core/queue/internal/{server,service,conf}`; `apihealth` writer → commerce `data` | `httpapi` mounted raw |
| `contracts/wrredis` | `platform/contracts/wrredis` | |
| `eventlog`, `eventlog/schema` | `services/core/eventlog/internal/{biz,data,service}` | |
| `catalog`, `catalogadmin` | `services/app/ticketing/catalog/internal/{biz,data,service}` | sale-lock pool a separate `data` component |
| `media` | `modules/media` | embedded in catalog |
| `tickets`, `tickets/{http,qr}`, `checkin` | `services/app/ticketing/ticketing/internal/{biz,data,service}` | device auth as raw handlers |
| `testkit`, `testkit/k8senv` | `platform/testkit` | + `StartKratos` |

### 8.4 The queue on go-kratos

`cmd/queue` → `services/core/queue/cmd/queue` (`WR_ROLE=http|controller` kept). go-kratos provides lifecycle,
config, logging, the internal listener and the generated admin API. `/wr/v1/*` keeps its hand-written handlers,
mounted without the generic middleware chain. Gate: k6 `wr-*` p95 / p99 and allocations per request within 5 %
of the pre-migration baseline on the same host.

## 9. Contract stability

| Endpoint | After P2 |
|---|---|
| `POST /v1/auth/otp/request`, `/otp/verify`, `/password/login`, `/logout` | **removed** → `/kratos/self-service/{login,registration,recovery,verification,logout}` |
| `PUT /v1/me/password`; username + password part of `PUT /v1/me/account` | **removed** → Ory settings flow (`privileged_session_max_age: 15m` replaces the "OTP session ≤ 15 min" rule) |
| `POST /v1/auth/refresh` | same path and response; reads `dt_ks` (and `dt_rt` in the legacy window) |
| `GET /v1/auth/.well-known/jwks.json`, `GET` / `PATCH /v1/me`, profile part of `PUT /v1/me/account` | byte-compatible |
| `/dev/token`, `/dev/login`, `/dev/customer-status` (dev listener) | kept for e2e / k6; `/dev/otp/last` reads the `log` SMS sender |
| new, `:8081` only | `POST /v1/staff/auth/token`, `GET /v1/staff/me`, `/v1/admin/staff*`, `/v1/admin/sagas*`, `/kratos/*` (staff) |
| all other routes (`/v1/events*`, `/v1/me/orders*`, `/v1/payments/*`, `/v1/me/tickets*`, `/v1/checkin/*`, `/wr/v1/*`, `/v1/admin/*`, `/admin/v1/waiting-room/*`) | byte-compatible (legacy field names are aliases, §5.2), proven by goldens |

Access-token claims, issuer, audience, `kid` and JWKS URL do not change: no verifier changes in P2.

Frontends — `apps/web`: `login.ts`, signup and the password parts of `account-page.ts` / `setup.ts` render Ory
flows (init → nodes → submit with `csrf_token`; Kratos message ids → existing i18n keys; `X-Turnstile-Token`);
`api.ts` keeps refresh, logout uses the logout flow, and a 503 from refresh is "retry", never "logged out".
`apps/waiting-page/src/token-keeper.ts`: same 503 rule, otherwise unchanged. `apps/admin`: login page (password
→ TOTP / WebAuthn, enrolment at first login), token keeper on `/v1/staff/auth/token`, `Authorization: Bearer`
instead of `x-dev-staff` (`api.ts`, `topbar.ts`), role-aware navigation, `REAUTH_REQUIRED` step-up, pages
"Staff" and "Sagas". `apps/checkin`: unchanged.

## 10. Sagas

### 10.1 What exists today (all choreography, most of it sound)

| Flow | Today | Compensation today | Gap |
|---|---|---|---|
| Checkout: hold → order → pay → ticket → e-mail | hold + order one tx; gateway call outside tx; `payments.Apply` (IPN / return / `payment.query` / reconcile) with conditional transitions; `order.paid` → ticketing (inbox + job `tickets.issue`) → `tickets.issued` → notification (job `email.send`) | before PAID: release hold. Paid but unsellable: `Reacquire`, else refund `LATE_PAYMENT` / `DUPLICATE_PAYMENT` / `SALE_CANCELLED`; `AMOUNT_MISMATCH` → incident + refund `REQUESTED` (manual) | commerce never learns whether tickets were issued or mail sent (`notification.email` declared, never written); a parked ticketing record = a paid order without tickets, seen only as a DLQ alert; invariant I5 skipped (cross-database) |
| Hold expiry / "Huỷ giữ vé" | job `hold.expire` (asks the gateway first) or `POST …/cancel`; `order.expired` / `order.cancelled` → queue | late success → refund branch | none; the slot frees on `/wr/v1/release` or ≤ 900 s |
| Refund / void ticket | job `refund.execute` (fenced, `QueryRefund` before any re-call, `requestId = refund.id`) → `ReleaseSold` + `order.refunded` → ticketing voids | endless retry; `REFUND_STALLED` after 7 errors | `MANUAL_REQUIRED` leaves the order PAID with **no staff flow**; refunding a checked-in ticket only logs P1; "re-call after pod death refunds once" is unproven (dev mock keeps state per process, GO-API-117); no reply that the void happened |
| Stop sale / resume / cancel | catalog calls `SaleStateService` first (commerce commits + job `orders.cancel_show`), then its own tx | "admin presses again"; hourly drift job | a crash between the commits leaves the two sides apart until a human retries |
| Admission ended on `order.paid`; customer lock / ban; media abandoned; projections | consumers with inbox / version guards, jobs with leases, sweeper | DLQ, self-heal by expiry, inverse command, rebuild runbook | acceptable; lock / ban gains Ory Kratos as a participant (§7.5) |

### 10.2 Approaches

| | Choreography only | **Orchestrated saga in the commerce core** | External engine (Temporal, DTM) |
|---|---|---|---|
| New infrastructure | none | none (Postgres tables + existing outbox / inbox / jobs) | **a new server, its database, workers** — flagged, not approved |
| Atomic with inventory | yes | yes: the saga row changes in the **same transaction** as the order / hold / refund row | no: engine state lives elsewhere; an outbox bridge is needed anyway |
| Who knows an order is stuck | nobody in one place | commerce: one row, one deadline, one staff view | the engine's UI, outside the backoffice |

**Recommendation (the proposed lean, validated with one refinement):** orchestration in `commerce` (module
`ordering`) for the order lifecycle; choreography for projections, notification fan-out and admission release.
Refinement: the saga **supervises and records** — `payments.Apply`, `inventory.*` and `refund.execute` remain the
step bodies, called in the transaction that advances the saga; wrapping a second engine around state machines
that are already correct would be the riskiest change available. Temporal / DTM: two saga types do not justify
a new stateful system that cannot share a transaction with the stock counters. The orchestrator is a core
service, so it talks to verticals only through generic steps: it never names tickets.

### 10.3 Definitions

**PurchaseSaga** (key `orderId`)

| # | Step | Executes | Compensation | Deadline |
|---|---|---|---|---|
| P1 | `HOLD` | `ordering.Create`: hold + order `PENDING_PAYMENT`, one tx | `ReleaseHold` → `CANCELLED` / `EXPIRED` | `hold.expires_at` (job `hold.expire`) |
| P2 | `PAYMENT_ATTEMPT` | gateway `CreatePayment` outside tx; a retry is a new attempt | none (attempt `FAILED` / `EXPIRED`) | hold expiry − 30 s |
| P3 | `CAPTURE` — **pivot** | `payment.Apply`: attempt `SUCCEEDED` + `ConvertHoldToSold` + order `PAID` + outbox `order.paid`, one tx | not undoable locally: starts a **RefundSaga** in the same tx (late, duplicate, sale-cancelled, mismatch) | +24 h query schedule, then reconcile |
| P4 | `FULFIL` | the vertical's app consumes `order.paid` (ticketing: issue tickets); reply `fulfilment.completed` / `fulfilment.failed` on `commerce.fulfilment` | forward only: retried, never auto-compensated | per vertical (`ticketing` 5 min) → `STUCK` |
| P5 | `NOTIFY` | the app sends `notification.request`; reply `email.sent` / `email.failed` | forward only; failure sets `degraded`, staff resend | 30 min → flag only |

Before the pivot a failure compensates backwards; after it the saga only moves forward. `COMPLETED` when P4 is
done. Admission release (`waitingroom.orders`) is untracked on purpose: it self-heals in ≤ 900 s.

**RefundSaga** (key `refund.id`; parent = the order's PurchaseSaga)

| # | Step | Executes | Failure | Deadline |
|---|---|---|---|---|
| R1 | `APPROVE` | automatic for `LATE_PAYMENT`, `DUPLICATE_PAYMENT`, `SALE_CANCELLED`; staff (`finance`) for `AMOUNT_MISMATCH` and staff requests | rejected → `COMPENSATED` (nothing happened) | 4 h waiting → alert |
| R2 | `GATEWAY_REFUND` — **pivot** | `refund.execute`: `QueryRefund` before any re-call, `requestId = refund.id` | retried without limit; no adapter / definitive refusal → `WAITING_HUMAN` (was `MANUAL_REQUIRED`) | 63 min of errors → `STUCK` (= `REFUND_STALLED`) |
| R3 | `APPLY` | same tx as the R2 result: `ReleaseSold`, lines `REFUNDED`, order `REFUNDED` / `PARTIALLY_REFUNDED`, outbox `order.refunded` | — | — |
| R4 | `REVERT_FULFILMENT` | the app reverts (ticketing: void tickets); reply `fulfilment.reverted` / `fulfilment.revert_refused` (ticket already `CHECKED_IN`) | refused → `WAITING_HUMAN` (P1) | 5 min → `STUCK` |

New events (additive): `fulfilment.{completed,failed,reverted,revert_refused}` on `dticket.commerce.fulfilment.v1`
(ticketing keeps emitting `tickets.issued` on its own topic for app consumers); `email.{sent,failed}` on
`dticket.notification.email.v1`. New group `commerce.saga-replies` (DLQ after 5, `alert=P1`).

Durable drivers outside commerce: **SaleCommand** (catalog) — `catalog.sale_command (id, event_id, kind, state
REQUESTED|COMMERCE_DONE|DONE, …)` written before the gRPC call; a job re-drives unfinished rows (replaces "admin
presses again"). **BlockCustomer** (identity) — the job of §7.5. `orders.cancel_show` stays a job; each refund it
creates is a RefundSaga.

### 10.4 State, idempotency, fencing

```sql
-- migrations/commerce/0000N_saga.sql
CREATE TABLE commerce.saga (
  id uuid PRIMARY KEY, kind text NOT NULL CHECK (kind IN ('purchase','refund')),
  key text NOT NULL, vertical text NOT NULL, parent_id uuid REFERENCES commerce.saga(id),
  state text NOT NULL CHECK (state IN ('RUNNING','COMPENSATING','STUCK','WAITING_HUMAN','COMPLETED','COMPENSATED')),
  step text NOT NULL, past_pivot boolean NOT NULL DEFAULT false, degraded boolean NOT NULL DEFAULT false,
  deadline_at timestamptz, version bigint NOT NULL DEFAULT 0, last_error text,
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  UNIQUE (kind, key));
CREATE INDEX saga_open ON commerce.saga (deadline_at) WHERE finished_at IS NULL;
CREATE TABLE commerce.saga_step (
  saga_id uuid NOT NULL REFERENCES commerce.saga(id), step text NOT NULL,
  action text NOT NULL CHECK (action IN ('execute','compensate')),
  status text NOT NULL CHECK (status IN ('STARTED','DONE','FAILED')),
  step_key text NOT NULL UNIQUE,            -- '<sagaId>:<step>:<action>' = dt-idempotency-key
  reply_event_id uuid, actor text, note text, attempts int NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  PRIMARY KEY (saga_id, step, action));
```
- **One-transaction rule:** a domain transition and its saga transition commit together (`saga.Advance(ctx, tx,
  …)` inside `ordering.Create`, `payment.Apply`, the refund job, the reply consumer).
- **Oversell stays inside commerce:** every stock effect (`Hold`, `ConvertHoldToSold`, `ReleaseHold`,
  `Reacquire`, `ReleaseSold`) is one database transaction under the existing lock order and CHECK constraints.
  No saga step spans an inventory invariant; apps receive facts, never a share of the counters.
- **Idempotent steps:** `step_key` is the command identity, the job dedupe key and the event's
  `dt-idempotency-key`; it lines up with keys that exist (`tickets.issue:<orderId>`, `refund:<id>`).
- **Fencing:** saga writes are `UPDATE … WHERE id = $1 AND version = $2`; timers are jobs (`saga.deadline`,
  dedupe `saga:<id>:<step>`) finished under the job `claim_token` fence; replies are deduplicated by
  `commerce.inbox` in the transaction that advances.
- **Out of order / duplicates:** a reply writes its `saga_step` row `DONE` whether or not the saga has reached
  that step; `advance()` is a pure function of the step rows, so an early or repeated reply converges. A reply
  for an unknown saga goes to the DLQ (P1).
- **In flight at deploy:** `commerce -backfill-sagas` creates rows for non-terminal orders and refunds.

### 10.5 Operations

Backoffice "Sagas" (role `finance`): `GET /v1/admin/sagas?state=STUCK,WAITING_HUMAN&kind=&vertical=&cursor=`,
`GET /v1/admin/sagas/{id}` (step timeline, event ids, trace links), `POST …/{id}/retry`, `POST …/{id}/resolve
{note}` (closed outside the system, e.g. refunded in the gateway portal; fresh `auth_time`, audited), `POST
/v1/admin/refunds/{id}/approve|reject` — the missing staff flow for `MANUAL_REQUIRED`.
Metrics: `dticket_saga_open{kind,step,state,vertical}`, `dticket_saga_step_seconds{kind,step}`,
`dticket_saga_stuck{kind,step}`, `dticket_saga_waiting_human_oldest_seconds`,
`dticket_saga_compensations_total{kind,reason}`. Alerts: stuck past the pivot for 5 min → P1; a human awaited
> 4 h → P2. New commerce-local invariant replacing the skipped I5: "PAID for > 10 min and not past `FULFIL`".
Code: `platform/saga` (definition, `Advance`, store, deadline job, metrics; no business) and
`…/commerce/internal/biz/ordering/saga_{purchase,refund}.go` (in P3: `backend/internal/saga` + `orders`, `payments`).

## 11. Data: amendments to the database-per-service spec

GO-API-147 stands and runs first (P0). Topology after this spec (database, role and schema names unchanged):

| Instance | Databases | Tier |
|---|---|---|
| A `dticket-pg-commerce` | `commerce` (modules ordering, inventory, payment, risk in one schema, §5.3) | core |
| B `dticket-pg-wrcat` | `waitingroom` (core queue), `catalog` (app ticketing) | core, app |
| C `dticket-pg-core` | `identity`, `notification`, **`kratos_customer`**, **`kratos_staff`** (core); `ticketing` (app) | core, app |

1. **Ory Kratos databases** on C: roles `svc_kratos_customer`, `svc_kratos_staff`; `migrate -create-databases`
   creates database, role and ACL (GO-API-147 §3.5 rules). Their schema belongs to Ory's own migrations
   (`kratos migrate sql -e --yes`, a one-shot compose service / k8s Job), never goose; the role owns `public` of
   its database (the one exception to "public is locked"). `TestDatabasesIsolated` gains both. No dticket service
   holds a DSN to them.
2. **Connections on C:** Ory Kratos connects directly to `:5432` (pooler compatibility unverified):
   `kratos-customer` 10 × 6 pods, `kratos-staff` 5 × 2, couriers 2 × 2, migrate 5 = 79. `max_connections` 200 →
   **300** (pooler 115 + direct 10 + 79, ~95 headroom); dev `pg-core` 150 → 200.
3. **identity shrinks** after the P2 window: keeps `customer` (profile, status, mirrored `phone`, `email`,
   `*_verified_at`, `state_version`, `kratos_identity_id`), `staff`, outbox / inbox / job / lease / audit; drops
   `session`, `otp_challenge`, password columns — forward migrations `migrations/identity/00002+`.
   `-verify-copy` is unaffected (P0 completes before any drop).
4. **New tables / columns** as forward migrations in the owner's chain, all with primary keys:
   `commerce.saga`, `commerce.saga_step`, `catalog.sale_command`, `identity.staff`, `notification.template`,
   and `vertical` columns (§5.5; constant default, catalog-only change).
5. **A new vertical** gets its own databases (`merch_catalog`, `merch_fulfilment`) on C, or on a fourth
   instance when load says so — a DSN decision (GO-API-147 goal 2), no core change.
6. **Data layer:** each service's `internal/data` opens only `<SVC>_DATABASE_URL` and runs `VerifySearchPath` +
   `VerifyDatabase`; `TestNoForeignSchemaSQL` is re-pointed at `services/**`.

Nothing in this spec may add a cross-database read, not even temporarily.

## 12. Deployment

- **Compose:** `kratos-{customer,staff}`, `…-migrate`, `…-courier` on `oryd/kratos:v26.2.0@sha256:<pinned>` —
  the **only** new third-party image (approved). Config in `infra/kratos/{customer,staff}/{kratos.yml,
  *.schema.json,courier-*.jsonnet,hooks/*.jsonnet}`. No published ports except dev-only loopback admin APIs for
  e2e helpers. Dev SMS: `SMS_PROVIDER=log`.
- **k8s** (`deploy/k8s/base/kratos-{customer,staff}`, overlays `dev`, `dev-hpa`, `prod-gcp`): Deployment `serve`
  (2+ replicas, PDB, HPA for customer), Deployment courier (1), Job migrate, Service `:4433` (from `web` only),
  Service `:4434` (NetworkPolicy: from `identity` only), headless gRPC Services (§8.2), eventlog manifests (P5).
  `tools/k8s/manifests.test.mjs`: no route to `:4434`, image pinned by digest, no `--dev`, `SECRETS_*` from Secret.
- **Secrets** (`dticket-kratos-{customer,staff}`): `DSN`, `SECRETS_COOKIE`, `SECRETS_CIPHER` (32 bytes),
  `SECRETS_DEFAULT`, `KRATOS_HOOK_API_KEY`, `COURIER_API_KEY`; notification: `SMS_HTTP_AUTH`, `SMTP_*`; identity:
  `KRATOS_{CUSTOMER,STAFF}_{PUBLIC,ADMIN}_URL`, existing `IDENTITY_PRIVATE_JWK`. Rotation: prepend a new secret.
- **HA:** Ory Kratos pods are stateless; state is in instance C (regional HA). `kratos-customer` down: no new
  logins, no refresh; identity answers refresh with 503 + `Retry-After`; clients keep their token and retry.
  Runbook `ops/runbooks/kratos.md`: pre-scale before on-sale (argon2 CPU), courier backlog, secret rotation.

## 13. Security

- **Cookies / CSRF:** `HttpOnly`, `Secure`, host-only, `SameSite=Lax` (customer) / `Strict` (staff), distinct
  names; Ory browser flows carry an anti-CSRF cookie + `csrf_token`; the exchange endpoints keep
  `identity.sameSiteJSON`. CORS stays off (same origin through nginx).
- **Admin API** never public (no route, NetworkPolicy, manifest test). Hooks and courier are in-cluster, so
  `clients.http.disallow_private_ip_ranges` cannot be on: restrict egress by NetworkPolicy; no user-supplied URLs.
  Internal endpoints (hooks, courier, authgate) need the shared key (constant-time compare), on internal listeners.
- **Abuse** (§7.3, §7.7): limits sized for carrier NAT (login storms before a sale are legitimate). The gate fails
  **closed** for code-sending flows and **open** for password login only when the Turnstile breaker says
  Cloudflare is down (the GO-API-132 policy).
- **Enumeration:** identical answers for unknown identifiers in login and recovery; throttled SMS are silent;
  registration with an existing phone is the residual leak, bounded by Turnstile and limits.
- **Staff MFA** (§7.4, §7.6): `aal2` to get a token; lost factor reset only by an `admin` (audited, re-enrolment).
- **Audit:** staff login, exchange, role change, saga resolve, refund approval → the owner's `audit_log` +
  `dticket.log.audit.v1`, with `staff.id`; PII hashed as today.
- **Kafka:** one SASL principal today; per-service principals and ACLs from the topic ownership table are a
  follow-up, not a go-live blocker.

## 14. Testing strategy

- **Contract goldens:** before a service migrates, a recorder runs its int + e2e suites and stores `(request →
  status, headers subset, body)` per route in `services/**/testdata/golden/`; the go-kratos build replays them
  byte-equal. Same for gRPC error details and Kafka payloads.
- **Existing suites move unchanged:** unit, `-tags int` (49 files), `pnpm e2e`, `e2e:scale`, `e2e:chaos`, k6
  `wr-*` / `wr-checkout`. A phase is not done while one is red or newly skipped.
- **Architecture:** `TestTierRules`, `TestModuleTableOwnership`, `TestEveryProjectionHasRebuild`, layer imports,
  `wire check`, `buf breaking` (`WIRE_JSON`). A **vertical smoke test**: a fake vertical `demo` (test-only app
  in `platform/testkit`) defines a scope and sku, buys, pays with MOCK, reports fulfilment, gets an e-mail —
  with zero changes under `services/core/**`; it is the executable definition of "core is generic".
- **Ory Kratos** (real `oryd/kratos` testcontainer, `testkit.StartKratos`): exchange mints identical claims;
  block → sessions revoked; lost webhook healed at next exchange; `dt_rt` accepted only in the window; no `aal2`
  → no staff token; role matrix; import round-trip (a hash from `identity.hashPassword` logs in). e2e: buyer
  login / signup / recovery; staff login with TOTP computed in the test.
- **Sagas:** crash matrix (failpoint before and after every commit of every step, kill, restart; assert
  convergence, invariants I1–I6 and M1–M3, one ticket set, **exactly one gateway refund call**); the gateway mock
  becomes a separate process with durable state (closes GO-API-117), then the same test on the VNPay sandbox;
  duplicate / reordered replies, unknown saga, deadline racing a reply, stale job claim; property test of
  `advance()`; chaos: ticketing down 10 min after `order.paid` → `STUCK` alert → recovery → `COMPLETED`.

## 15. Observability

Ory Kratos: Prometheus scrape, OTLP traces, JSON logs without sensitive values. New series:
`dticket_identity_kratos_seconds{op}`, `dticket_identity_authgate_total{flow,outcome}`,
`dticket_notification_sms_total{outcome}`, courier queue depth / oldest. Alerts: exchange 5xx > 5 % for 2 min (P1
on sale days), courier oldest > 60 s, SMS global circuit open, staff login failure spike. Kafka: existing
`dticket_kafka_*` / `dticket_outbox_*` series plus a lag exporter (go-live condition 3), per-group lag alerts on
the new groups. go-kratos services keep the metric names, log fields and `/readyz` semantics of
`docs/system/operations.md`; `vertical` becomes a label only on low-cardinality business series. Sagas: §10.5.

## 16. Roadmap

Each phase ends shippable, updates `docs/system/*`, and rolls back by image.

| Phase | Scope | Exit criteria | Go-live blocker closed |
|---|---|---|---|
| **P0** | Database per service (GO-API-147) | its own exit tests; dev cutover done | prerequisite |
| **P1** | `kratos-staff`; `identity.staff`; staff token; `JWTStaffAuth` everywhere; role matrix; `apps/admin` login; gRPC headless + round_robin | no admin route reachable without an `aal2` staff token outside dev; role table test and admin e2e green | "`STAFF_AUTH_MODE` real, RBAC missing" (conditions 5, 8) |
| **P2** | `kratos-customer`; code + password flows; authgate; courier → notification; `SMSSender` + vendor; account import; legacy-session window; `apps/web` | identity starts in prod configuration; import verified on a staging copy; buyer e2e green; k6 login storm at target; hot-path k6 unchanged | "no OTP provider: identity cannot start in prod" |
| **P3** | Backbone + sagas on today's code: topic ownership table and `TestTierRules` (violations listed, failing ones fixed here); `commerce.scope-state`, `commerce.fulfilment`, `notification.request` + template registry; queue reads `customer-state`; `dt-vertical`, `vertical` columns; purchase + refund sagas, backoffice page, durable gateway mock; `catalog.sale_command` | no core group on an app topic; crash matrix green; refund re-call proven once-only (mock + sandbox); every paid order has a saga row; `MANUAL_REQUIRED` has a staff flow | "refund re-call after pod death unverified" (condition 10); manual-refund flow |
| — | **Go-live is possible here**, with the remaining non-architecture conditions of `docs/system/operations.md` (VNPay API enablement, alert rules, staging p95, cameras) | | |
| **P4** | go-kratos spike; `api/`, `platform/`, tree of §8.1, golden recorder; **identity** on go-kratos | goldens byte-equal; int + e2e green; image rollback rehearsed | — |
| **P5** | notification, eventlog (incl. its k8s deployment), ticketing | same; device-auth goldens; check-in e2e | — |
| **P6** | catalog (`modules/media`, sale-lock pool) | same; stop-sale / cancel chaos cases | — |
| **P7** | commerce: modules ordering / inventory / payment / risk / guard, generic vocabulary and table renames, `TestModuleTableOwnership`, vertical smoke test | same; `e2e:chaos` full; invariants clean; hold p95 ≤ baseline on staging | — |
| **P8** | queue | §8.4 gate; chaos CH-* green | — |
| **P9** | Cleanup: delete `backend/internal`, chi, `cmd/api` alias, legacy flags and tables; final docs | no `backend/internal/*` left; one layout | — |

P1 and P3 are independent after P0 and may run in parallel; P2 follows P1. P4–P9: one service per release,
never inside an on-sale freeze. A second vertical can start after P3 for everything but the generic field names
(P7); starting it before P7 is possible with the legacy aliases and is the best test of the core boundary.

## 17. Open questions for the owner (with recommended answers)

1. **go-kratos v3 or v2?** The request said v2; v3.0.0 is the latest since June 2026. *Recommend v3.0.x*,
   confirmed by the P4 spike, fallback v2.9.2.
2. **Is `commerce` one deployable with modules, or separate order / inventory / payment services now?**
   *Recommend one deployable, one database (option X, §5.3)*; payment is the first extraction, on a stated trigger.
3. **Go-live before the framework migration?** *Recommend yes*: launch after P0–P3; P4–P9 afterwards.
4. **SMS vendor?** *Recommend* a Vietnamese brand-name SMS aggregator with an HTTP API and delivery receipts,
   contracted by the owner; code depends only on `SMSSender`. E-mail keeps `SMTP_*`.
5. **One Ory Kratos deployment or two?** *Recommend two*, same image (§7.1).
6. **Existing customer sessions at cutover?** *Recommend* the 14-day dual-accept window, then one re-login.
7. **Rename deployables, databases and topics to show the tier** (`catalog` → `ticketing-catalog`)? *Recommend
   no*: tier is a directory and an ownership table; renames cost a data migration and buy nothing at runtime.
8. **SMS code as a customer first factor** (Ory documents SMS OTP as weak) and staff factors? *Recommend* SMS
   code for customers (market norm), never for staff; staff get TOTP by default, WebAuthn for `admin` / `finance`.

## 18. Risks

- go-kratos v3 is five months old; contrib modules and the layout template may lag → spike, fallback v2.9.2.
- protojson differences break a frontend silently → goldens, no 64-bit integers, raw handlers where needed.
- "Generic core" designed from one vertical tends to be ticketing with other names → the `demo` vertical test,
  and the honest admission that the vocabulary will be corrected by the first real second vertical.
- Table renames in the oversell-proof SQL (P7) → metadata-only renames, invariants file in the same commit,
  full int + chaos + k6 before merge; if in doubt keep physical names and rename only the API.
- Ory Kratos becomes a dependency of login and refresh → ≥ 2 replicas, pre-scale, 503-tolerant clients.
- Open-source Ory Kratos has no CAPTCHA or rate limiting → the gate and SMS budgets are mandatory.
- Two layouts for months → after P4 a CI check fails on new files in a migrated service's old package.
- Saga rows drifting from domain rows → one-transaction rule + hourly invariant "every non-terminal order /
  refund has an open saga and vice versa".
- Scope: six decisions in one programme; the phases are independent enough to stop after any of them.

## 19. Review Focus (five likeliest failure modes)

1. **The tier split leaks into the hot path** — an "inventory service" call or a new commit on hold creation, or
   whoami on a request path. Proof: k6 `wr-*` / `wr-checkout` unchanged; `TestModuleTableOwnership`; chaos
   "kratos-customer down 10 min during on-sale" keeps admitted buyers buying.
2. **A core service still depends on the ticketing app** through a topic or a field meaning (commerce reading
   `event-state`, notification knowing tickets). Proof: `TestTierRules` on imports, allow-list and topic
   ownership; the `demo` vertical smoke test with zero core changes.
3. **Saga double-executes or strands a step across a crash** (two gateway refunds; PAID with no fulfilment and
   no alert). Proof: crash matrix with the durable mock and the sandbox; version and `claim_token` fences; the
   `STUCK` chaos case.
4. **Customer state diverges from Ory Kratos, or the import mislinks accounts** (stale `customer_proj`, a
   locked customer imported active, an unverified e-mail becoming a login). Proof: sync-on-exchange tests,
   block → sessions revoked, `-verify-kratos`, sampled logins on a staging copy, legacy tables kept for the window.
5. **Byte-incompatible responses or events after a service moves** (protojson, renamed fields, a rebuilt
   projection missing rows). Proof: golden replay per route, `buf breaking` `WIRE_JSON`, e2e of all four
   frontends per migrated service, `TestEveryProjectionHasRebuild`.
