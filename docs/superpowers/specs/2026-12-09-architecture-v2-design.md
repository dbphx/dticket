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
- Public HTTP contract compatible (same JSON after the normalisation of §14) except the auth endpoints of §9.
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

Not verified here because it needs a running Ory Kratos: listed with test and fallback in §7.9 (spike **S1**, the
first task of P1). Not verified for go-kratos: whether `kratos-layout` targets v3 and whether a v2 → v3
migration guide exists (release notes say only "update kratos modules to v3") — spike **S2**, first task of P4.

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
| **notification** | templates, e-mail / SMS providers, Ory courier target, delivery log, resend | the ticket e-mail is hard-wired: group `notification` **consumes an app topic** (`ticketing.ticket`) and `mail/templates` holds the ticket layout | inbound topic `notification.request` (messages and template upserts, §5.6); `provider.{SMSSender,MailSender}` |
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
| `unit` — an individually addressable stock unit `(sku NULL-able, group_key, row_key, ordinal, rank, block_reason)` | seat | serial-numbered item (rare) | `show_seat` |
| `hold`, `order`, `order_line`, `payment_attempt`, `refund` | same | same | same |
| `fulfilment` — what the app does after payment | issue tickets (QR) | pick / ship | `tickets.issue` |
| `display` — opaque JSON the app attaches to scope / sku, copied into order lines | event, show, venue labels | product title, image | columns of `sale_event` / `sale_show` |

Rules: the core stores and returns app ids and `display` as opaque values. "Best available" becomes a generic
picker over `(group_key, row_key, ordinal, rank)`: windows of `qty` contiguous ordinals in one row of one group,
score = Σ rank + a penalty per side that would leave exactly one orphan unit — exactly what
`internal/inventory/best.go` computes from seat rows today (the 2000-point orphan penalty becomes a per-scope
setting with that default). A unit may have no sku yet and may carry a `block_reason`, as `show_seat` does.
"Show started → no late re-acquire" becomes `scope.closes_at`.

**Field names on the wire** (a proto field has exactly one JSON name, so "aliases" do not exist):
- *HTTP:* every `/v1` route keeps `showId`, `ticketTypeId`, `seatIds`, for every vertical. The generic names
  (`scopeId`, `skuId`, `unitIds`) arrive only with `/v2` routes, added when the first non-ticketing vertical
  needs them; `/v1` stays served by the same handlers.
- *Events:* messages on `…v1` topics keep their field names (§6.3 forbids renames). New core-owned topics
  (`scope-state`, `fulfilment`, `notification.request`) are generic from their first version. `order.*` gets
  generic names only in a `.v2` message, dual-published for one retention period.
- *Inside the core:* Go identifiers and (from P7) table names are generic. Physical renames (`ALTER TABLE …
  RENAME`, metadata-only) happen in the commerce phase, with `inventory/invariants.sql` updated in the same
  commit and the int + chaos suites as the proof.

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

### 5.6 Notification templates and requests (how an app's template reaches the core)

The core never imports an app (`TestTierRules`), so templates travel as data on
`dticket.notification.request.v1`, two record types:
- `template.upsert` (key `<vertical>/<template>/<locale>`; payload `vertical, template, locale, version`
  (monotonic integer), `subject, html, text`, the list of data fields it expects). The owning app publishes its
  embedded templates through its outbox at start-up when the version is newer than the one it last published.
  Notification stores them in `notification.template (vertical, template, locale, version, subject, html, text,
  PRIMARY KEY (vertical, template, locale))` and applies only a higher version.
- `message.request` (key = the business entity, e.g. orderId; `dt-idempotency-key` e.g.
  `ticket-issued:<orderId>` → unique in `email_message`): `vertical, template, minVersion, locale, channel`
  (`email` | `sms`), recipient (address, display name), `data` (JSON, ≤ 64 KiB), attachments (content type +
  bytes, e.g. ticket QR images; whole record ≤ 512 KiB, under the relay's `MaxRecordBytes`).
The rendering engine (Go `html/template`), escaping and sanitising (`platform/htmlsafe`) and the sender stay in
the core; a template is data and cannot execute code. A request whose template (or `minVersion`) has not
arrived yet is stored and retried by the existing `email.send` schedule (1 min / 5 min / 15 min / 1 h), then
`FAILED` with reason `TEMPLATE_MISSING` (P1). The ticket e-mail moves from `internal/mail/templates` to
`services/app/ticketing/ticketing/templates` and is the first `(ticketing, ticket-issued, vi)` upsert. Ory
courier messages use core-owned templates `(core, login_code | registration_code | recovery_code | …)` (§7.7).

## 6. Kafka backbone

### 6.1 When gRPC is still allowed

Every entry of `grpcx.Allowlist` carries its reason; anything else is an event. Caller names are the
certificate SANs of today (`catalog`, `commerce`, `notification`, `waiting-room` — the queue's two Deployments).

| Call | Why synchronous |
|---|---|
| catalog → commerce `SaleStateService` (stop / resume / cancel) | must be in force before the admin is answered; an eventual stop-sale sells cancelled stock |
| catalog → commerce `SaleControlService.{ApplyEventState,GetAppliedVersions}` | read-your-writes: after an admin commit the route pushes the snapshot before it answers 200 (`catalogadmin/salestate.go`), so a newly published event is purchasable at once; `scope-state` on Kafka is the safety net and the drift job compares versions. Kept; its payload becomes the generic scope state (tier test name: `ScopeControl`) |
| catalog → commerce `InventoryAdminService` writes | capacity edits are validated against sold / held counts and refused synchronously |
| catalog → commerce `ReportService`, `GetInventory`; notification → commerce `OrderQueryService` | backoffice reads; candidates for projections later |
| commerce → identity `ProfileService.GetBuyerProfile` | fallback only when `customer_proj` is behind the token's `cv` |
| commerce, waiting-room → identity `CustomerAdminService.{Block,Unblock}Customer` | a block must hold at once |
| waiting-room → identity `ListLockedCustomers` (every 2 s) | kept until its replacement is proven: projection `waitingroom.locked_customer (customer_id pk, version)` fed by the new group `waitingroom.customer-state` (controller role); every pod refreshes its in-memory set from its own database every 2 s (so a Redis flush still never unblocks anyone, `internal/blocklist`); rebuild = `identity -backfill-customer-state`. The gRPC source is removed only after both sources were compared equal in production through one on-sale (`dticket_wr_locked_set_diff` = 0) |

### 6.2 Topics

Naming: `dticket.<service>.<entity>[-state].v<N>`; `<service>` is the owner's deployable name. Core services
use their name; an app service of a new vertical uses `<vertical>-<service>` (`dticket.merch-catalog.…`). Existing
names are kept as they are (no rename: retained data, offsets and eventlog history depend on them).

| Kind | Rule | Retention | Consumer on a record it cannot apply |
|---|---|---|---|
| **state** (`…-state`), produced by its owner | full snapshot per key, monotonically versioned, compacted; consumers apply only a newer version | compact | **block** where skipping is a business error (`commerce.*-projection`, `waitingroom.event-state`, `ticketing.show-schedule`), `alert=P1`; **DLQ** where the next snapshot supersedes within a second (`waitingroom.availability`, `catalog.availability` — today's `kafkax.DLQGroups`, unchanged) |
| **fact** | something happened; immutable; ordered per key | 7 days | 5 tries → `dticket.dlq.<group>.v1` (30 days), `alert=P1` |
| **inbound** (core-owned, written by apps or other services) | request / report to a core service, idempotent by `dt-idempotency-key`; **validated by the core** | 7 days, or compact for inbound state | never blocks the core: an invalid record is written to `<db>.inbound_parked (topic, key, event_id, reason)` with `alert=P1` and the partition moves on. For inbound state the key keeps its last good snapshot until a newer valid one arrives (snapshots are full state, so skipping loses nothing). One vertical's bad record cannot stop another's |
| **log** (`dticket.log.audit.v1`) | best effort, `acks=1`, never on a business path | 7 days | drop to `eventlog.rejected` |

`min.compaction.lag.ms` (1 h) exists only on `catalog.event-state` today (`kafkax/topics.go`) and is set on the
new `commerce.scope-state`; the other compacted topics keep their configuration (`EnsureTopics` alters nothing).

| Topic | Tier · owner | Kind | Key (ordering scope) | Producers → consumer groups |
|---|---|---|---|---|
| `dticket.identity.customer-state.v1` | core · identity | state | customerId | identity → `commerce.customer-projection`, `waitingroom.customer-state` (new, §6.1) |
| `dticket.commerce.order.v1` | core · commerce | fact (+ saga commands `fulfilment.requested`, `fulfilment.revert_requested`, §10.3) | orderId | commerce → `ticketing`, `waitingroom.orders`, future `merch-fulfilment` |
| `dticket.commerce.payment.v1` | core · commerce | fact | orderId | commerce → (eventlog only) |
| `dticket.commerce.availability.v1` | core · commerce | state | scopeId (showId) | commerce (publisher, 500 ms) → `waitingroom.availability`, `catalog.availability` |
| `dticket.commerce.scope-state.v1` **new** | core · commerce | inbound state | scopeGroupId (eventId) | catalog (and future app catalogs) → `commerce.scope-projection`, `waitingroom.scope-state` |
| `dticket.commerce.fulfilment.v1` **new** | core · commerce | inbound fact | orderId | ticketing (future `merch-fulfilment`) → `commerce.saga-replies` |
| `dticket.notification.request.v1` **new** | core · notification | inbound fact (§5.6) | entity id, or `<vertical>/<template>/<locale>` for upserts | ticketing, any service → `notification.request` (the group `notification` on `ticketing.ticket` is retired once the new path is verified) |
| `dticket.notification.email.v1` | core · notification | fact | orderId | notification → `commerce.saga-replies` (finally written) |
| `dticket.waitingroom.session-state.v1`, `…revocation.v1` | core · queue | state, fact | queueId | queue → `commerce.wr-projection` |
| `dticket.catalog.event-state.v1`, `dticket.catalog.event.v1` | app · catalog | state, fact | eventId | catalog → `ticketing.show-schedule` (app only) |
| `dticket.ticketing.ticket.v1` | app · ticketing | fact | orderId | ticketing → (app consumers, eventlog) |

`scope-state` carries the generic projection commerce and the queue need (state, version, `closes_at`,
`display`); catalog writes it and `event-state` from the same outbox transaction. Switch order in P3: catalog
emits `scope-state` → `catalog -backfill-scope-state` → `commerce.scope-projection` verified equal to the old
projection (`commerce -check-projection`) → `commerce.catalog-projection` and the queue's old group stopped. Group ids: `<consumer
service>.<purpose>`; the queue keeps the `waitingroom.*` prefix (renaming a group abandons its offsets).
Ordering guarantee: per key, per source (`dt-seq` + `dt-seq-src`), because `outbox.Add` is called after the
aggregate's row lock and one relay leader per schema publishes in `seq` order; nothing is ordered across keys.
Partitions dev / prod stay 6 / 12 for `order` and `audit`, 3 / 6 otherwise; RF 3, `min.insync.replicas=2`.

### 6.3 Envelope and schemas

The envelope stays **record headers + a protojson value** (the value equals `outbox.payload`, so `payload->>`
debugging and eventlog keep working). Headers: `dt-event-id` (UUIDv7, the dedupe key), `dt-event-type`,
`dt-schema` (proto full name incl. version), `dt-occurred-at`, `dt-aggregate`, `dt-seq`, `dt-seq-src`,
`traceparent` / `tracestate`, and new: `dt-vertical`, `dt-idempotency-key` (business key of an inbound request or
saga step, e.g. `<sagaId>:FULFIL:execute`). No tenant field (non-goal). The two new headers need a carrier:
`outbox.Add` has no header argument today and the relay builds a fixed set (`outboxrelay/relay.go`). New column
`outbox.headers jsonb NULL` in every service's outbox (one forward migration per chain, §11) and
`outbox.AddWith(ctx, tx, …, headers map[string]string)`; the relay copies those keys, refusing any name outside
the `dt-` allow-list.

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
- **Sagas** ride on it: the first execution of a remote step is triggered by the fact the participant already
  consumes (`order.paid`, `order.refunded`); a **retry** is an explicit command event that only the fulfilment
  group acts on (§10.3); replies come back on the commerce-owned inbound topic.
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
| Public API `:4433` reachable from | buyer edge `:80` at `/kratos/` (flow submits via identity, §7.3) | backoffice listener `:8081` at `/kratos/` only (submits via identity's staff route, §7.3) |
| Admin API `:4434` | cluster-internal, only `identity` (NetworkPolicy) | same |
| Database | `kratos_customer` | `kratos_staff` (both per the database-per-service spec, §11) |
| Login methods | `password`; `code` (`passwordless_enabled: true`, `passwordless_via: any`) | `password` + second factor `totp`, `webauthn`, `lookup_secret`; `code` enabled with `passwordless_enabled: false`, `mfa_enabled: false` — it serves **recovery and verification only** |
| Settings methods | `password` only; **`profile` disabled** (identifier traits are not user-editable, §7.2) | `password`, `totp`, `webauthn`, `lookup_secret`; `profile` disabled |
| Registration | enabled | **disabled** (§7.10) |
| Enumeration | `security.account_enumeration.mitigate: true` (§7.3, spike S1) | same |
| AAL | `required_aal: aal1` | `highest_available`; no second factor → no staff token (§7.4) |
| Session cookie | `dt_ks`, `Path=/`, `SameSite=Lax`, host-only | `dt_kss`, `Path=/`, `SameSite=Strict`, backoffice host only, 12 h |
| `serve.public.base_url` | `https://<site>/kratos/` | `https://<backoffice host>/kratos/`; WebAuthn `rp.id` = backoffice host, `rp.origins` = its origin (§7.10) |

Why two: Ory Kratos has one `serve.public.base_url`, one set of `selfservice.flows.*.ui_url`, one global
methods block and one `required_aal`. One instance would expose staff login on the buyer origin and couple
every customer-flow change to staff auth. Cost: ~2 small pods and a tiny database; benefit: P1 ships before P2.

Two cookie regressions against today, accepted knowingly: `dt_rt` is `Path=/v1/auth; SameSite=Strict`
(`identity/handler.go`), `dt_ks` must be `Path=/` and `Lax` because Ory flows live under `/kratos/` and return
from recovery links. So the session cookie now travels on every same-origin request, including `/wr/v1/*`
polls and order calls (≈ 200 bytes each; no service reads it there), and on top-level cross-site navigations.
Mitigations: `HttpOnly`, `Secure`, host-only; every state-changing endpoint that reads it keeps
`identity.sameSiteJSON`; the business APIs authenticate with the bearer token, never the cookie.

### 7.2 Identity model and field ownership

`customer.schema.json` traits — **all three optional, `anyOf: [required phone, required email]`** (e-mail-only
customers exist: OTP channel `email`, `identity/otp.go`): `phone` (E.164; code identifier `via: sms`;
verification and recovery by SMS), `email` (code identifier `via: email`, verification, recovery), `username`
(password identifier; pattern of `identity.usernameRe`). `staff.schema.json` traits: `email` (password
identifier, verification, recovery), `name`. **Roles are not traits:** `metadata_public.roles` (admin API only).

| Field | Owner (source of truth) | Direction | Written by |
|---|---|---|---|
| `phone`, `email`, their verified flags, password, second factors, sessions | **Ory Kratos** | Ory → `identity.customer` mirror columns (`phone`, `email`, `*_verified_at`) | registration / verification / recovery flows; mirrored by the exchange and hooks (§7.5) |
| `username` | Ory Kratos (credential identifier), **set once by identity** | identity → Ory, admin API | `PUT /v1/me/account` (rule `ACCOUNT_ALREADY_SET` kept, `identity/profile.go`) |
| `status` (`active`, `locked`, `deletion_pending`, `deleted`), `state_version` | **`identity.customer`** | row → Ory (`state` active / inactive + session revocation), by job | `identity.Admin.{Block,Unblock,SetStatus}`; **never read from Ory** |
| `full_name`, `date_of_birth`, `gender`, `locale`, `contact_email`, `profile_completed_at`, `created_at` | `identity.customer` | none | `PATCH /v1/me`, `PUT /v1/me/account` |

There is no phone or e-mail change flow today and none is added: with `profile` disabled nobody can change an
identifier trait through `/kratos/self-service/settings`, so `phone_verified` and `account_created_at` (risk
rule inputs) keep their meaning. A phone-change flow, if wanted later, is its own design with re-verification.

Link: the customer id stays the key everywhere (`sub`, orders, projections, tickets).
`identity.customer.kratos_identity_id uuid UNIQUE` is the **authoritative** link (lookup by the whoami
identity id); the Ory identity also carries `external_id = customer.id` when the build supports it (spike S1) as
a convenience for operators. New table `identity.staff (id, kratos_identity_id unique, email, name, roles
text[], status, created_at, updated_at)` — the record audit logs and `x-dticket-actor` refer to.

### 7.3 Flows, the flow proxy and the buyer journey

Browser apps use Ory Kratos **browser flows over AJAX** (cookies + the flow's `csrf_token`) with our own UI
(`apps/web/src/login.ts`, new `apps/admin/src/login.ts`). Native / API flows are not used: there is no native
app, and the check-in PWA authenticates as a **device** (`internal/checkin/deviceauth.go`), unchanged.

Open-source Ory Kratos has no CAPTCHA and no rate limiter, and today's protection is per identifier as well as
per IP (`identity/ratelimit.go`: `passwordAttempt(userHash, ip)`, OTP destination `hit` / `lockedFor` /
`failed`). An nginx `auth_request` cannot see the body, so it cannot keep that. Therefore:

- nginx: `GET` and flow initialisation under `/kratos/` → Ory public API directly (`:80` → `kratos-customer:4433`,
  `:8081` → `kratos-staff:4433`). The **submit POSTs** `^/kratos/self-service/(login|registration|recovery|
  verification)$` go to identity's **flow proxy**, and the **listener — never anything the client sends —
  selects the audience**: identity serves two distinct routes, `/internal/flowproxy/customer/self-service/…`
  (upstream `kratos-customer`, customer limiter namespace) and `/internal/flowproxy/staff/self-service/…`
  (upstream `kratos-staff`, staff limiter namespace, no Turnstile bypass). The `:80` server block rewrites the
  submit path to the first, the `:8081` block to the second; neither prefix is routable directly (no `location`
  for `/internal/` on any listener), and the route carries no host, header or query input into the choice.
  `tools/gateway/routes.test.mjs` asserts that no `:80` location reaches `/internal/flowproxy/staff/` or
  `kratos-staff`, and that `:8081` reaches no customer one; an identity int test asserts the staff route refuses
  a request that did not arrive from the backoffice listener (the listener sets `X-Dt-Listener`, which `:80`
  strips and overwrites). `limit_req` per IP stays in nginx. No route to any `:4434` (`nginx-check.sh`,
  `tools/k8s/manifests.test.mjs`).
- The flow proxy (identity, `internal/service/flowproxy`) reads the JSON body (≤ 16 KiB), takes `method`,
  `identifier` and whether the step sends a code or checks a secret, and applies, in this order: per-IP limit →
  per-identifier limit and lockout (today's limiter code and keys, hashed identifier) → Turnstile
  (`LOGIN_TURNSTILE=off|log|enforce`; **only** on a step that sends a code or checks a password — tokens are
  single-use and a code login is two POSTs: the first sends the code and carries the token, the second submits
  the code and is protected by the per-identifier wrong-code counter) → forwards the request (cookies, headers,
  body unchanged) to Ory → relays status, body and `Set-Cookie`. It records the outcome for the limiter from
  Ory's answer (credentials-invalid message ids → `failed`; success → `succeeded`), as `password.go` does today.
- It adds one in-cluster hop **to login submits only**; nothing on the buy path or `/wr/v1/*` passes through it.
- **SMS budget** at the sender (§7.7): per destination and global caps; a capped message is dropped silently.

Enumeration and the changed journey. Today one OTP flow signs in **or** creates the account
(`otp.go` `upsertCustomer`, `LoginResult.IsNewCustomer`). With Ory, login and registration are two flows:
- Code login for a known identifier: code sent, code submitted, session. For an **unknown** identifier with
  mitigation on, Ory answers as if a code was sent and sends nothing. The code screen therefore always shows
  "Chưa nhận được mã? Tạo tài khoản" → the registration flow (phone → SMS code → session), which is the only
  place a new customer row is created. `/signup` keeps its shape (phone → code → form).
- Required test (P2 exit): the proxy's response for a known and an unknown phone is byte-equal (status, body
  after removing the flow id and timestamps, timing within noise). An open report says the mitigation did not
  cover the code strategy in v1.3.1 (https://github.com/ory/kratos/issues/4521; setting documented at
  https://www.ory.com/docs/identities/sign-in/identifier-first-authentication). **Fallback** if S1 confirms the
  leak on v26.2.0: the flow proxy normalises — for a code-login first step it always returns the "code sent"
  flow state, whatever Ory answered, and lets the second step fail generically.
- `isNewCustomer` disappears from the API (it was returned by `/v1/auth/otp/verify` only); the web decides
  "show account setup" from `profileComplete` of `GET /v1/me`, as it already does after a password login.

### 7.4 Session verification: a local JWT minted by identity, never whoami on the hot path

Options: (1) each service calls `GET /sessions/whoami` per request; (2) Ory tokenizer JWT verified locally;
(3) **identity exchanges the Ory session for today's access token.** Chosen: (3).

`POST /v1/auth/refresh` keeps its path and response (`{accessToken, expiresIn, customer}`). Steps, in order:
1. forward `dt_ks` to `kratos-customer` `GET /sessions/whoami` (in-cluster, 300 ms deadline); no session → 401
   `REFRESH_INVALID`; Ory unreachable → 503 `SERVICE_UNAVAILABLE` + `Retry-After` (clients keep their token);
2. load the `customer` row by `kratos_identity_id` and apply today's `loadCustomer` rule **before anything
   else**: `locked` → 403 `ACCOUNT_LOCKED`, `deleted` → `REFRESH_INVALID` — the row decides, whatever Ory says;
3. mirror Ory-owned fields if they differ (§7.5), in one transaction with `EmitState`;
4. mint the **same** EdDSA token (`identity.Signer`; claims `sub, sid, phone_verified, blocked,
   account_created_at, cv`; `aud=web`; 900 s; JWKS `/v1/auth/.well-known/jwks.json`) with **`sid` = the Ory
   session id** (during the legacy window, for a `dt_rt` login: the `session` row id, as today);
5. relay any `Set-Cookie` for `dt_ks` that whoami returned (sliding expiry, below).

Latency reasoning: checkout and the waiting room verify a signature in memory (`platform/jwks`: 5 min cache,
stale-if-error 1 h) — 0 network calls, and an Ory Kratos outage does not stop a buyer who holds a token or a
queue position. (1) adds a database read on instance C to every order and every `/wr/v1/*` poll. (2) cannot
carry `cv` and `blocked` without writing dticket state into Ory Kratos on every customer write, and changes
issuer and keys for every verifier. Load of (3): the token lives in `sessionStorage` per tab
(`apps/web/src/api.ts`), so the exchange rate is **one per new tab plus one per tab per 15 min** — at an
on-sale it follows the arrival rate, not the steady state (100 000 steady tabs ≈ 111 rps; 100 000 buyers
arriving in 10 min ≈ 170 rps on top). `kratos-customer` and identity are sized and pre-scaled on the arrival
rate (targets in §16 P2). Revocation latency is what it is today: ≤ 15 min by expiry, immediate for a block
(Redis marker `id:blocked:{cid}`).

Session lifetime (spec 04: sliding 30 d, absolute 90 d). Design: Ory session `lifespan: 720h`,
`earliest_possible_extend: 24h`; the exchange extends (admin `PATCH /admin/sessions/{id}/extend`) at most daily
and refuses a session whose `authenticated_at` is older than 90 days. The browser cookie's Max-Age is set at
login; whether an extended session re-issues the cookie on whoami is not documented
(https://www.ory.com/docs/kratos/session-management/refresh-extend-sessions) — spike S1. If whoami returns the
refreshed cookie, step 5 relays it. **Fallback:** session and cookie lifespan 90 d (`2160h`), and the 30-day
idle rule enforced by identity: `identity.customer_session (kratos_session_id pk, customer_id,
last_exchange_at)`, refresh refused (and the Ory session revoked) when `last_exchange_at` is older than 30 days.

Liveness on the two **writing** identity routes only — exactly where `sessionAlive` is called today
(`identity/profile.go`: `patchMe`, `putAccount`): `PATCH /v1/me` and `PUT /v1/me/account` call whoami with the
cookie and require its session id to equal the token's `sid`. **`GET /v1/me` stays token-only, as today**
(`getMe` checks no session): it is called on every page and on checkout (`apps/web/src/shell.ts`,
`checkout.ts`), so it must not depend on Ory Kratos. The dev exemption is kept: with `IDENTITY_DEV=1` a token
minted by `/dev/token` has no Ory session and is not checked (today: a token without a `session` row is forgiven
in dev; e2e and k6 rely on it). Ory unreachable on those two routes → 503 `SERVICE_UNAVAILABLE` + `Retry-After`,
nothing written; the checkout's `PATCH /v1/me {emailIfUnset}` stays best effort (the web ignores its failure, as
today), so an Ory outage never blocks a purchase.

Revocation: "revoke every other session on password change" (`profile.go` `logout_all`) → Ory
`revoke_active_sessions` hook on the settings `password` method. `POST /v1/auth/logout` stays (same path and
body): identity revokes the current Ory session (`DELETE /admin/sessions/{sid}`) or, with `{all: true}`, every
session (`DELETE /admin/identities/{id}/sessions`), and clears the cookie.

Staff: `POST /v1/staff/auth/token` (`:8081` only) exchanges `dt_kss` for a token signed by the same key with
**`aud=backoffice`**, claims `sub = staff.id, roles, aal, auth_time`, 300 s. Refused unless the whoami session
body has `authenticator_assurance_level == "aal2"` (compared by identity; no reliance on an Ory error code) and
the staff row is active. Verifiers are audience-strict: buyer verifiers accept only `aud=web`
(`api.BuyerAuth`, `wr/adapters/access_token.go`), staff verifiers only `aud=backoffice`; test "a buyer token is
refused on every admin route and a staff token on every buyer route". `adapters.StaffAuth` changes signature —
it returns only an id today and cannot carry roles:

```go
// platform/provider/staffauth.go (today internal/wr/adapters/staff_auth.go)
type Staff struct { ID string; Roles []string; AAL string; AuthTime time.Time }
type StaffAuth interface { Verify(ctx context.Context, headers http.Header) (Staff, error) }
```
`MockStaffAuth` (dev / test, `X-Dev-Staff`) returns role `admin`; `JWTStaffAuth` replaces `RealStaffAuth` in
catalog, commerce, ticketing, notification, queue and eventlog (`STAFF_AUTH_MODE=real` + `IDENTITY_JWKS_URL`).

Service-to-service (mTLS, SAN = caller, `grpcx.Allowlist`) and admission tokens (the queue's signer): unchanged.

### 7.5 Keeping `customer-state` flowing; block and unblock

Only `identity.EmitState`, inside an identity transaction, produces `customer-state`. Sync obeys the ownership
table of §7.2 — **Ory-owned fields flow Ory → row; `status` flows row → Ory and is never overwritten from Ory**:
- **The exchange is authoritative for the mirror.** After the lock check (§7.4 step 2) it compares only
  `phone`, `email` and the verified flags; on a difference it updates the mirror columns and calls `EmitState`
  in one transaction, then mints with the new `cv`. No row for this identity (first refresh after registration,
  or the registration hook was lost) → it creates the row and the link in that transaction. A token's `cv` is
  never ahead of the outbox, and a lost webhook heals at the next refresh.
- **Webhooks shorten the delay:** `after` hooks of registration, verification and recovery → `POST
  http://identity:9131/internal/kratos/hooks/{event}` (`X-Hook-Key: $KRATOS_HOOK_API_KEY`), same mirror logic.
  The registration hook is non-blocking by default; making it blocking (`response.parse: true`, so no identity
  exists without its row) depends on S1; the lazy creation above is the fallback and is always present.

Block (`identity.Admin.Block`, over gRPC from commerce risk and the queue admin): the existing transaction
(status `locked`, audit, outbox) and the Redis marker come first and **are** the enforcement — from that commit
the exchange refuses (step 2), `BuyerAuth` refuses by marker, the queue by its locked set. The same transaction
enqueues job `identity.kratos_state` (dedupe `kratos-state:<customerId>:<state_version>`) which reads the row's
**current** status and pushes it: `locked` → Ory `state=inactive` + `DELETE /admin/identities/{id}/sessions`;
`active` / `deletion_pending` (unblock, `Admin.Unblock`) → `state=active`. Retried until done; because it reads
the row at run time, an out-of-order run cannot re-activate a locked customer. During the legacy window `Block`
also keeps revoking `session` rows as today. Test: "block committed, job not run → refresh answers
`ACCOUNT_LOCKED`, row still `locked`, Ory still `active`; job runs → Ory inactive, sessions gone".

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
http://notification:9135/internal/courier/{sms,email}` (`X-Courier-Key: $COURIER_API_KEY`). Ory renders its own
`ctx.body`; notification **ignores it** and renders from `ctx.template_type` + `ctx.template_data` (the code,
expiry, flow URL) with core-owned Vietnamese / English templates `(core, <template_type>)` (§5.6), so wording,
sender identity, budgets, audit and provider credentials live in one core service. The seam:

```go
// platform/provider/sms.go
type SMSSender interface { Send(ctx context.Context, to, body, templateType string) (providerRef string, err error) }
```
`SMS_PROVIDER=log|http` (`log` only in development / test), `SMS_HTTP_URL`, `SMS_HTTP_AUTH`, `SMS_SENDER_ID`;
budgets `SMS_MAX_PER_DEST_HOUR` (5), `SMS_MAX_PER_MIN` (300, global circuit), `SMS_ALLOWED_PREFIXES=+84`. Vendor:
a Vietnamese brand-name SMS aggregator with an HTTP API and delivery receipts, contracted by the owner (§17 D4).
Each deployment has its own single-replica courier (`kratos courier watch`): `kratos-customer-courier` and
`kratos-staff-courier` (staff recovery and verification e-mails).

### 7.8 Migrating accounts and sessions

Hashes are compatible: `identity.hashPassword` writes `$argon2id$v=19$m=19456,t=2,p=1$<salt>$<key>` — the PHC
form Ory Kratos imports; the `kratos-customer` hasher gets the same parameters (no re-hash storm).

`cmd/identity -export-kratos [-batch N]` (default 100; idempotent, resumable by id, per-item results): each
customer with status ≠ `deleted` and no `kratos_identity_id` → `PATCH /admin/identities` with traits,
`hashed_password`, `verifiable_addresses` (from `*_verified_at`), `external_id` when supported, and `state`:

| `customer.status` | Ory `state` | Note |
|---|---|---|
| `active` | `active` | |
| `deletion_pending` | `active` | still allowed to sign in today (`Admin.Unblock` restores to it); the status stays in the row |
| `locked` | `inactive` | |
| `deleted` | not exported | |

The Ory id is written back to `kratos_identity_id`. Unverified e-mails stay `contact_email` (today's rule: an
e-mail is a login only once verified). `-verify-kratos`: counts by status and by mapped state; every non-deleted
customer linked; e-mail-only and phone-only customers both present; N sampled logins on a staging copy.

Legacy window (`IDENTITY_LEGACY_SESSIONS=on`, 14 days): `/v1/auth/refresh` accepts `dt_rt` when no `dt_ks` is
present and keeps rotating it; `sid` = the `session` row id and `sessionAlive` reads that row; `Admin.Block`
revokes both kinds. A `dt_rt`-only buyer who opens a password change or any Ory settings flow has no Ory session
and is sent to login (one extra sign-in, then the normal path). After the window: at most one re-login each.

**Rollback of P2.** Before cutover: a full rehearsal on a staging copy (export, verify, both frontends, k6).
The **point of no return is the first registration or password change made in Ory**: from then on new accounts
and new secrets exist only there, and the previous image (which authenticates against
`customer.password_hash` / `otp_challenge`) would lock those people out. So P2 rolls back by image only until
the public route is switched; afterwards it is **roll-forward only**. The legacy tables are kept until the
window ends as a forensic copy, not as a rollback path; then `migrations/identity/0000N` drops `session`,
`otp_challenge`, `customer.password_hash`, `password_set_at`, `google_sub`; `OTP_PEPPER` and `OTP_MODE` go.
The cutover never happens inside an on-sale window.

### 7.9 Spike S1 — Ory behaviour that must be measured before P1 and P2 are built

One day, the **first task of P1**, against `oryd/kratos:v26.2.0` in compose; results recorded in
`docs/superpowers/reports/`. Each item has the design that holds either way.

| # | Question | Needed by | If yes | Named fallback if no |
|---|---|---|---|---|
| S1.1 | Is `external_id` accepted on identity create / import in the open-source build? | P2 | set it (operator convenience) | nothing changes: `kratos_identity_id` is the authoritative link (§7.2) |
| S1.2 | Can a blocking registration `after` hook (`response.parse`) refuse and can it rely on the identity id? | P2 | blocking hook creates the row | lazy creation at first exchange (§7.5), hook non-blocking |
| S1.3 | Batch limit and timing of `PATCH /admin/identities` with `hashed_password` | P2 | raise `-batch` | default 100, per-item retry |
| S1.4 | Does the whoami body carry `authenticator_assurance_level` for an `aal1` session of an identity that has a second factor (with `highest_available`)? | P1 | compare in identity (§7.4) | call the admin API `GET /admin/sessions/{id}` for the level |
| S1.5 | Does whoami re-issue the session cookie after an extend? | P2 | relay `Set-Cookie` (§7.4 step 5) | 90 d lifespan + `customer_session.last_exchange_at` idle rule (§7.4) |
| S1.6 | Does `account_enumeration.mitigate` cover the `code` strategy (login) on v26.2.0? | P2 | rely on it, keep the test | flow proxy normalises the first-step answer (§7.3) |
| S1.7 | Can the admin API set a password credential (`hashed_password`) and a `username` trait on an **existing** identity? | P2 | `PUT /v1/me/account` as §9 | identity keeps the request server-side and completes it through a settings flow it drives with the user's cookie; if that fails too, account setup becomes an Ory settings step in the UI |
| S1.8 | Does recovery work with `code` enabled but `passwordless_enabled: false`, and does an admin-created recovery code / link let a new staff member set a password? | P1 | onboarding as §7.10 | enable the `link` strategy for `kratos-staff` |
| S1.9 | Does Ory Kratos work behind a transaction-mode pooler? | P1 | pooled DSN | direct `:5432` with small pools (the default assumed in §11) |

### 7.10 Staff bootstrap, onboarding, recovery and the backoffice origin (P1 tasks)

- **First admin:** `cmd/identity -create-staff -email <e> -name <n> -role admin` (run as a k8s Job / compose
  one-shot by an operator): creates the Ory identity and the `identity.staff` row, prints a one-time recovery
  link from the Ory admin API (`POST /admin/recovery/link` or `/code`, per S1.8), writes an audit record with the
  system actor. Refuses when an active admin exists unless `-force`.
- **Onboarding:** an `admin` creates staff in "Staff" (`POST /v1/admin/staff`) → identity creates the identity
  (inactive until verified) and returns the recovery link once → the person opens it, sets a password, and is
  **forced to enrol TOTP** (or WebAuthn) before the first staff token (no `aal2` → no token → the SPA shows only
  the enrolment screen) and is shown lookup secrets once.
- **Recovery:** forgotten password → recovery flow by e-mail (`kratos-staff-courier`); lost second factor →
  lookup secret, else an `admin` resets the factor (`DELETE` credential via admin API; audited; re-enrolment
  forced). Role changes and deactivation: `PATCH /v1/admin/staff/{id}` → row + `metadata_public.roles` + session
  revocation.
- **Backoffice origin:** `deploy/k8s/README.md` says the `:8081` listener "has no public route: add one only
  behind a staff IdP", and the Gateway routes only `:80`. P1 adds it: hostname `BACKOFFICE_HOST` (e.g.
  `admin.<site>`), its own HTTPRoute + managed certificate in `overlays/prod-gcp/gateway.yaml`, a source
  restriction (Cloud Armor allow-list of office / VPN ranges; open question for operations only as to the
  ranges), NetworkPolicy for `web:8081`. `kratos-staff` `serve.public.base_url`, the `dt_kss` cookie host,
  `selfservice.allowed_return_urls`, WebAuthn `rp.id` / `rp.origins` and `PAYMENT_RETURN_ORIGINS`-style origin
  checks all derive from `BACKOFFICE_HOST`; changing it later invalidates WebAuthn credentials (documented).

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

- **API-first:** every route is declared in proto with `google.api.http`; HTTP + gRPC are generated from one
  service for the *generated routes*; the *chained routes* (below) keep hand-written `net/http` handlers
  mounted on the go-kratos server (`HandlePrefix` / `Route`).
- **Errors:** go-kratos renders `{code, reason, message, metadata}`; a custom `http.ErrorEncoder`
  (`platform/transport/errenc`) renders today's `{"error":{code,message,details}}` with `code = Reason`, status
  = `Code`, `Retry-After` from metadata. Over gRPC `errors.Reason` replaces `grpcx.Error`'s `ErrorInfo.Reason`
  (already the HTTP code string). `TestErrorReasonsMapped` moves and checks the proto `ErrorReason` enums.
- **JSON:** protojson alone cannot reproduce today's bodies: its output is deliberately unstable between builds
  (whitespace), orders keys by field number, renders 64-bit integers as strings (money is `orders.Money int64`
  and sales totals exceed int32) and cannot express absent / `null` / value. Therefore: (1) codec
  `platform/transport/jsonenc`: protojson marshal → decode → re-encode with `encoding/json` (deterministic, no
  whitespace) with 64-bit integers written as JSON numbers and `EmitUnpopulated` — the encoder walks the
  message descriptor to know which string values are `int64` / `uint64` fields and writes their digits
  verbatim (`json.Number`), never through `float64` (precision is lost above 2^53); key order is not part of the
  contract (the golden comparison of §14 is on parsed JSON); proven on one money-bearing route in spike S2;
  (2) routes whose semantics depend on absent-vs-null or on unknown-field errors stay raw handlers: `GET /
  PATCH /v1/me`, `PUT /v1/me/account` (`identity.Fields`); (3) the server's not-found / method-not-allowed /
  malformed-body answers are overridden to today's envelope and are part of the goldens; (4) timestamps are our
  own RFC 3339 strings, not `google.protobuf.Timestamp`.
- **Config:** go-kratos `config` (file with `${ENV:default}` placeholders + env), typed by `conf.proto`; the
  environment variable names do not change (ConfigMaps / Secrets untouched); the strict startup validation of
  `internal/api/config.go` and `wr/config` moves to `conf.Validate()` with the same error texts.
- **DI:** google/wire, `wire_gen.go` committed, `wire check` in CI.
- **Logs / metrics / traces:** go-kratos `log.Logger` over the existing `slog` JSON handler (`alert=P1` etc.
  unchanged); Prometheus registry and **metric names unchanged**; go-kratos `tracing` middleware replaces
  `otelhttp` / `otelgrpc`; `traceparent` in outbox rows unchanged.
- **Middleware — two kinds of route, never mixed.** In go-kratos every `http.Filter` wraps the router and runs
  *before* any `middleware.Middleware`, so a chain that interleaves auth with HTTP-shaped steps cannot be split
  across the two mechanisms. And such chains exist: the idempotency scope is the authenticated customer
  (`idempotency/middleware.go`: `"customer:"+api.CustomerID(ctx)`, "" answers 401) and `POST /v1/me/orders` is
  auth → rate limit → phone claim → idempotency lookup → turnstile → risk gate → guard → begin → handler
  (`orders/handler.go`).
  - *Chained routes* — every route with an `Idempotency-Key`, the guard, Turnstile or the device signature
    (`POST /v1/me/orders`, `…/cancel`, `…/payments`, payment IPN / return, `/v1/checkin/*`, `/wr/v1/*`, `/v1/me*`)
    — keep their **whole chain as `net/http` middleware in today's order**, mounted as a raw handler group on
    the go-kratos HTTP server. Their protos still exist (documentation, gRPC, goldens) but the generated HTTP
    binding is not used for them.
  - *Generated routes* — chains that are fully transport-agnostic (reads, admin APIs, all gRPC) — use go-kratos
    middleware: recovery → tracing → logging → buyer auth | staff auth + `RequireRole` → deadline-required →
    caller allow-list → protovalidate. Global Filters are only those that need no identity: recovery, tracing,
    `proxyaddr`, the audit-log recorder (it reads the subject from the context after the handler ran).
  PII masking stays in the encoders (`platform/pii`).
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
| `mail/templates` (ticket e-mail) | `services/app/ticketing/ticketing/templates`, published as a `template.upsert` (§5.6) | core keeps only core-owned templates (Ory courier messages) |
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
| `POST /v1/auth/otp/request`, `/otp/verify`, `/password/login` | **removed** → Ory flows under `/kratos/self-service/{login,registration,recovery,verification}`. `isNewCustomer` disappears with them (§7.3) |
| `PUT /v1/me/password` | **removed** → Ory settings flow, method `password` (`privileged_session_max_age: 15m` replaces the "OTP session ≤ 15 min" rule; `revoke_active_sessions` replaces `logout_all`); "forgot password" = Ory recovery flow |
| `PUT /v1/me/account` | **same path, request and response.** Identity validates as today, hashes the password itself (`identity.HashPassword`, so plaintext goes no further than it does today) and sets `username` + `hashed_password` on the Ory identity through the admin API, then writes the profile fields and `EmitState` (S1.7; `ACCOUNT_ALREADY_SET`, `USERNAME_TAKEN` kept — the latter from Ory's identifier conflict) |
| `POST /v1/auth/refresh` | same path and response; reads `dt_ks` (and `dt_rt` in the legacy window); may answer 503 |
| `POST /v1/auth/logout` (`{all}`) | same path and body; implemented on Ory sessions (§7.4) |
| `GET /v1/auth/.well-known/jwks.json`, `GET` / `PATCH /v1/me` | unchanged (raw handlers, §8.2) |
| `POST /dev/token`, `POST /dev/customers/{id}/status` (dev listener, `IDENTITY_DEV=1`) | kept (e2e, `tools/loadtest/*`, k6): `/dev/token` mints directly; the status route runs the real block / unblock incl. the Ory job |
| `GET /dev/login` | opens a `dt_rt` session today; during the legacy window unchanged; when `session` is dropped it creates an Ory session for the dev customer through the admin API and sets `dt_ks` |
| `GET /dev/otp/last` | reads the last message of the `log` SMS / mail sender (notification dev endpoint, proxied) |
| new, `:8081` only | `POST /v1/staff/auth/token`, `GET /v1/staff/me`, `/v1/admin/staff*`, `/v1/admin/sagas*`, `/v1/admin/refunds/{id}/approve\|reject`, `/kratos/*` (staff) |
| all other routes (`/v1/events*`, `/v1/me/orders*`, `/v1/payments/*`, `/v1/me/tickets*`, `/v1/checkin/*`, `/wr/v1/*`, `/v1/admin/*`, `/admin/v1/waiting-room/*`) | unchanged, field names included (§5.2), proven by goldens (§14) |

Access-token claims, issuer, audience (`web`), `kid` and JWKS URL do not change: no verifier changes in P2.

Frontends — `apps/web`: `login.ts`, signup and the password-change part of `account-page.ts` render Ory flows
(init → nodes → submit with `csrf_token`; Kratos message ids → existing i18n keys; `X-Turnstile-Token` on the
steps of §7.3; the "no code? create an account" path); `setup.ts` keeps `PUT /v1/me/account`; `api.ts` keeps
refresh and logout, drops `isNewCustomer`, and treats a 503 from refresh as "retry", never "logged out".
`apps/waiting-page/src/token-keeper.ts`: same 503 rule, otherwise unchanged. `apps/admin`: login page (password
→ TOTP / WebAuthn, forced enrolment, recovery), token keeper on `/v1/staff/auth/token`, `Authorization: Bearer`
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
| P1 | `HOLD` | `ordering.Create`: hold + order `PENDING_PAYMENT`, one tx | `ReleaseHold` → `CANCELLED` / `EXPIRED` | `hold.expires_at` — the existing job `hold.expire`; no saga timer |
| P2 | `PAYMENT_ATTEMPT` | gateway `CreatePayment` outside tx; a retry is a new attempt | none (attempt `FAILED` / `EXPIRED`) | the hold's; no saga timer |
| P3 | `CAPTURE` — **pivot** | `payment.Apply`: attempt `SUCCEEDED` + `ConvertHoldToSold` (or `Reacquire` on the late branch) + order `PAID` + outbox `order.paid`, one tx | not undoable locally: a **RefundSaga** is started in the same tx when the money cannot become a sale (late without stock, duplicate, sale-cancelled, mismatch) | +24 h query schedule, then reconcile (existing) |
| P4 | `FULFIL` | the vertical's app consumes `order.paid` (ticketing: issue tickets); reply `fulfilment.completed` | forward only: retried by command, never auto-compensated | per vertical (`ticketing` 5 min) → `STUCK` |
| P5 | `NOTIFY` | the app sends `message.request`; reply `email.sent` / `email.failed` | forward only; failure sets `degraded`, staff resend | 30 min → flag only |

Transitions (the complete set; anything else is "unexpected", see the bookkeeping rule in §10.4):

| From (state, step) | Trigger (existing code path) | To |
|---|---|---|
| — | `ordering.Create` commits | `RUNNING`, `HOLD` |
| `RUNNING`, `HOLD` | payment attempt row inserted (`payments/attempt.go`) | `RUNNING`, `PAYMENT_ATTEMPT` |
| `RUNNING`, `HOLD` \| `PAYMENT_ATTEMPT` | hold expired (`hold.expire`), customer cancel, 5 failed attempts, cancel-show job on a pending order | `COMPENSATED` (`finished_at` set) |
| `RUNNING`, `HOLD` \| `PAYMENT_ATTEMPT` | `Apply` success, `ConvertHoldToSold` ok (`markPaid`) | `RUNNING`, `FULFIL`, `past_pivot = true`, deadline armed |
| `RUNNING`, pre-pivot | `Apply` success but sale cancelled → order `CANCELLED` + refund `SALE_CANCELLED` | `COMPENSATED` + child RefundSaga |
| **`COMPENSATED`** | **late capture, `Apply.late` re-acquires** (order `EXPIRED` → `PAID`, reason `LATE_PAYMENT_REHELD`) | **`RUNNING`, `FULFIL`, `past_pivot = true`, `finished_at` cleared** — the saga reopens |
| `COMPENSATED` | late capture, no stock / show started / admission used / order `CANCELLED` → refund `LATE_PAYMENT` | stays `COMPENSATED` + child RefundSaga |
| `RUNNING` (post-pivot) or `COMPLETED` | another attempt succeeds → refund `DUPLICATE_PAYMENT` | unchanged + child RefundSaga |
| any | `Apply` amount mismatch → incident; refund `AMOUNT_MISMATCH` `REQUESTED` **only when the received amount is > 0** (`payments/apply.go`) | unchanged; + child RefundSaga in `APPROVE` when the refund row exists, else the incident alone |
| `RUNNING`, `FULFIL` | reply `fulfilment.completed` | `COMPLETED` (order status is **not** changed to `FULFILLED`: no code sets it today and the public contract stays as is) |
| `RUNNING`, `FULFIL` | deadline passed | `STUCK` (alert); a later reply still completes it |
| `RUNNING` \| `STUCK`, `FULFIL` | reply `fulfilment.failed` (the app says: permanent, a human is needed — e.g. no signing key, order unknown) | `WAITING_HUMAN` |
| `STUCK` \| `WAITING_HUMAN` | staff retry → command `fulfilment.requested`; staff resolve | `RUNNING`, `FULFIL` / `COMPLETED` (note, audited) |

Admission release (`waitingroom.orders`) is untracked on purpose: it self-heals in ≤ 900 s.

**RefundSaga** (key `refund.id`; parent = the order's PurchaseSaga). Only one refund kind changes the order
today (`payments/refund.go`: "System refunds do not change the order … except SALE_CANCELLED of the order's
paid attempt"), so the last two steps are conditional:

| # | Step | Applies to | Executes | Failure | Deadline |
|---|---|---|---|---|---|
| R1 | `APPROVE` | all | automatic for `LATE_PAYMENT`, `DUPLICATE_PAYMENT`, `SALE_CANCELLED`; staff (`finance`) for `AMOUNT_MISMATCH` and future staff requests | rejected → `COMPENSATED` (nothing happened) | 4 h waiting → alert |
| R2 | `GATEWAY_REFUND` — **pivot** | all | `refund.execute`: `QueryRefund` before any re-call, `requestId = refund.id` | transport and query errors: retried without limit with backoff (1…32 min, then hourly); **5 answered refusals that might pass (`maxRefundCalls`), a permanent refusal, or no adapter → `WAITING_HUMAN`** (today `MANUAL_REQUIRED`) | 63 min of gateway errors → `STUCK` (= `REFUND_STALLED`) |
| R3 | `APPLY` | **only a refund of the order's paid attempt while the order is `PAID` / `FULFILLED` / `PARTIALLY_REFUNDED`** — today kind `SALE_CANCELLED`; later `CUSTOMER`, `EVENT_CANCELLED` | same tx as the R2 result (`refundOrder`): `ReleaseSold`, lines `REFUNDED`, order `REFUNDED` / `PARTIALLY_REFUNDED`, outbox `order.refunded` | — | — |
| R4 | `REVERT_FULFILMENT` | same condition as R3 | the app reverts (ticketing: void the tickets of the refunded lines); reply `fulfilment.reverted` / `fulfilment.revert_refused` (ticket already `CHECKED_IN` and reason ≠ show cancelled) | refused → `WAITING_HUMAN` (P1) | 5 min → `STUCK` |

For `LATE_PAYMENT`, `DUPLICATE_PAYMENT` and `AMOUNT_MISMATCH` — and for a `SALE_CANCELLED` refund whose order is
already `CANCELLED` (a pending order paid after the cancel: `refundOrder` returns unchanged because the refund
is not of a paid attempt of a PAID order) — the saga is **`COMPLETED` at R2 success**: the
order is not touched, no `order.refunded` is written, no reply is awaited, and the tickets of a correctly paid
order whose duplicate payment was refunded stay `VALID`. `refund.completed` (existing, on `commerce.payment`)
is written for every kind as today.

Events (additive). Replies on `dticket.commerce.fulfilment.v1`:
`fulfilment.{completed,failed,reverted,revert_refused}`, each carrying `orderId`, the affected line ids and
`dt-idempotency-key` = the step key (ticketing keeps emitting `tickets.issued` on its own topic for app
consumers). `email.{sent,failed}` on `dticket.notification.email.v1`. New group `commerce.saga-replies`
(DLQ after 5, `alert=P1`).

Commands. The **first** execution of P4 / R4 needs no command: the app reacts to `order.paid` /
`order.refunded`, whose outbox rows carry `dt-idempotency-key` (via `outbox.headers`, §6.3). A **retry**
(deadline policy or staff) must not re-emit `order.paid` — `waitingroom.orders` and others would act on it
again — so it is a separate event on `dticket.commerce.order.v1`, key orderId: `fulfilment.requested` /
`fulfilment.revert_requested` `{orderId, lineIds, attempt}`. Only the vertical's fulfilment group handles these
types (every other group ignores unknown types, as today). The participant must answer idempotently **even
when the work was already done**: ticketing finds the tickets issued (or voided) and re-emits the reply.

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
  state text NOT NULL CHECK (state IN ('RUNNING','STUCK','WAITING_HUMAN','COMPLETED','COMPENSATED')),
  step text NOT NULL, past_pivot boolean NOT NULL DEFAULT false, degraded boolean NOT NULL DEFAULT false,
  deadline_at timestamptz, attempts int NOT NULL DEFAULT 0, last_error text,
  created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  UNIQUE (kind, key));
CREATE INDEX saga_open ON commerce.saga (deadline_at) WHERE finished_at IS NULL;
CREATE TABLE commerce.saga_step (            -- written only from the pivot on (remote steps, human actions)
  saga_id uuid NOT NULL REFERENCES commerce.saga(id), step text NOT NULL,
  action text NOT NULL CHECK (action IN ('execute','compensate')),
  status text NOT NULL CHECK (status IN ('STARTED','DONE','FAILED')),
  step_key text NOT NULL UNIQUE,            -- '<sagaId>:<step>:<action>' = dt-idempotency-key of command and reply
  reply_event_id uuid, actor text, note text, attempts int NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
  PRIMARY KEY (saga_id, step, action));
```

- **Same transaction, but bookkeeping never fails a domain transition.** `saga.Advance(ctx, tx, …)` runs
  inside `ordering.Create`, hold expiry, `payment.Apply`, the refund job and the reply consumer, in their
  transaction. It takes the saga row `SELECT … FOR UPDATE` — always **after** the order lock those paths
  already hold — so there is no optimistic version check that could fail (the `version` column of the earlier
  draft is gone). If the saga row is missing or in a state the transition table does not list, `Advance`
  **does not return an error**: it upserts the row into the state implied by the domain row, sets `last_error`,
  increments `dticket_saga_unexpected_total{kind,from,trigger}` and logs ERROR `alert=P1`; the domain
  transaction — which may be recording real money — commits. Only an infrastructure error (connection lost)
  propagates, exactly as for any other statement of that transaction. A CHECK violation is impossible by
  construction (the states and steps written are constants covered by a unit test against the DDL).
- **Lock order** (`docs/system/flows.md` §0 gains the last element): sale scope (`FOR SHARE`) → `orders` →
  attempt → inventory → refund → **saga**. The reply consumer has no order lock yet: it locks `orders`
  (`LockOrder`) first, then the saga. The deadline job locks `orders` then the saga, too.
- **Hot-path cost (P1 / P2 steps):** exactly one extra row — the `saga` insert in `ordering.Create` and one
  `UPDATE` in the attempt and `Apply` transactions. **No `saga_step` row and no deadline job before the
  pivot**: `hold.expire` is the timer. Gate in §16 P3.
- **Oversell stays inside commerce:** every stock effect (`Hold`, `ConvertHoldToSold`, `ReleaseHold`,
  `Reacquire`, `ReleaseSold`) is one database transaction under the existing lock order and CHECK constraints.
  No saga step spans an inventory invariant; apps receive facts, never a share of the counters.
- **Keys.** `step_key` identifies a step's command and its reply (`dt-idempotency-key`); it is **not** a job
  dedupe key. Existing job keys are unchanged (`tickets.issue:<orderId>` in ticketing, `refund:<id>`,
  `hold.expire`, `cancel:<showId>`). `job.dedupe_key` is `UNIQUE` and done rows live 7 days
  (`jobs.go`: `ON CONFLICT (dedupe_key) DO NOTHING`), so a re-armed timer with the same key would be silently
  dropped: saga jobs carry the attempt — `saga.deadline` with dedupe `saga:<id>:<step>:<attempts>`, and
  `saga.attempts` is incremented by every re-arm or retry in the same transaction.
- **Fencing:** timers are finished under the job `claim_token` fence, and the handler re-reads the saga under
  lock and does nothing if the step or attempt moved on; replies are deduplicated by `commerce.inbox` in the
  transaction that advances.
- **Out of order / duplicates:** a reply writes its `saga_step` row `DONE` whether or not the saga has reached
  that step; `advance()` is a pure function of (domain row, step rows), so an early or repeated reply
  converges. A reply for an unknown saga goes to the DLQ (P1).
- **Introduction on a live system (order matters):** (1) migration; (2) ticketing and notification deployed
  emitting replies (harmless without a consumer); (3) commerce deployed with `SAGA_CUTOFF=<timestamp>`: sagas
  are created for orders created after it, and when `Advance` finds **no saga row for an order created before
  the cutoff** (a pending order reaching `Apply`, cancel or expiry between steps 3 and 4) it creates the row
  silently in the implied state — no `last_error`, no P1, no `unexpected` metric; only a missing row for a
  post-cutoff order is "unexpected"; (4) `commerce -backfill-sagas`: every order **paid before the
  cutoff** gets a PurchaseSaga `COMPLETED` with note `pre-saga` (commerce cannot know whether tickets exist and
  must not page for history); pending orders get `RUNNING` at their current step; non-terminal refunds get a
  RefundSaga at their current step; (5) `ticketing -backfill-fulfilment -since <cutoff>` re-emits
  `fulfilment.completed` for orders paid between the cutoff and step 3. The hourly invariant and the
  "PAID > 10 min, not past `FULFIL`" check consider only orders paid after the cutoff.

### 10.5 Operations

Backoffice "Sagas" (role `finance`): `GET /v1/admin/sagas?state=STUCK,WAITING_HUMAN&kind=&vertical=&cursor=`,
`GET /v1/admin/sagas/{id}` (step timeline, event ids, trace links), `POST …/{id}/retry` (local step: re-enqueue
its job with the next attempt number; remote step: emit the command event of §10.3), `POST …/{id}/resolve
{note}` (closed outside the system, e.g. refunded in the gateway portal; fresh `auth_time`, audited), `POST
/v1/admin/refunds/{id}/approve|reject` — the missing staff flow for `MANUAL_REQUIRED`.
Metrics: `dticket_saga_open{kind,step,state,vertical}`, `dticket_saga_step_seconds{kind,step}`,
`dticket_saga_stuck{kind,step}`, `dticket_saga_waiting_human_oldest_seconds`,
`dticket_saga_compensations_total{kind,reason}`. Alerts: stuck past the pivot for 5 min → P1; a human awaited
> 4 h → P2. New commerce-local invariant replacing the skipped I5: "paid after the saga cutoff (§10.4), PAID for > 10 min
and not past `FULFIL`".
Code: `platform/saga` (definition, `Advance`, store, deadline job, metrics; no business) and
`…/commerce/internal/biz/ordering/saga_{purchase,refund}.go` (in P3: `backend/internal/saga` + `orders`, `payments`).

## 11. Data: what this spec needs from the database-per-service spec

GO-API-147 stands and runs first (P0). **The canonical list of databases (the six service databases plus
`kratos_customer` and `kratos_staff`), their instance placement, roles, connection budgets and environment
variable names live in `docs/superpowers/specs/2026-12-09-db-per-service-design.md` (§1, §3.5, §4)**; this
section states only what V2 relies on and adds. By tier: instance A holds the commerce core; B the queue core
(`waitingroom`) and the ticketing app's `catalog`; C the identity and notification cores, the two Ory Kratos
databases and the ticketing app's `ticketing`.

1. **Ory Kratos databases are "external schema" entries** of the migrate tooling, not services with a goose
   chain: `migrate -create-databases` creates database, role and ACL for them from
   `KRATOS_CUSTOMER_OWNER_DATABASE_URL` / `KRATOS_STAFF_OWNER_DATABASE_URL`; roles `svc_kratos_customer`,
   `svc_kratos_staff` are **LOGIN** roles that get `GRANT USAGE, CREATE ON SCHEMA public` in their own database —
   **not** schema ownership (an `ALTER SCHEMA … OWNER` by the non-superuser Cloud SQL owner would need `SET ROLE`
   on the target role; the grant is all Ory needs and it then owns its tables; exact statements in the DB spec
   §3.6). This is the one exception to "public is locked", because Ory's own migrations (`kratos migrate sql -e --yes`, a one-shot compose service /
   k8s Job per deployment, run with the service role's `DSN`) create the tables. `-service=all` **skips** them
   (no chain); `-verify-copy` and the baselines ignore them. Passwords: dev — `SVC_DB_PASSWORD` like every
   `svc_*` role; prod — Secret Manager entries read into the `dticket-kratos-*` Secrets' `DSN`.
   `TestDatabasesIsolated` covers both. No dticket service holds a DSN to them.
2. **Connections on instance C** (the budget table is the DB spec's; V2's contribution): Ory Kratos connects
   directly to `:5432` unless S1.9 clears the pooler — `kratos-customer` 10 × 6 pods, `kratos-staff` 5 × 2,
   two couriers 2 × 1 each, Ory migrate 5 = 79 direct connections.
3. **identity shrinks** after the P2 window: keeps `customer` (profile, status, mirrored `phone`, `email`,
   `*_verified_at`, `state_version`, `kratos_identity_id`), `staff`, outbox / inbox / job / lease / audit (and
   `customer_session` only if fallback S1.5 is taken); drops `session`, `otp_challenge`, password columns —
   forward migrations `migrations/identity/00002+`. `-verify-copy` is unaffected (P0 completes before any drop).
4. **New tables / columns**, forward migrations in the owner's chain, all with primary keys:
   `outbox.headers jsonb` in **all six chains** (§6.3); `commerce.saga`, `commerce.saga_step`,
   `commerce.inbound_parked`; `catalog.sale_command`; `identity.staff`; `notification.template`,
   `notification.inbound_parked`; `waitingroom.locked_customer`, `waitingroom.inbound_parked`; and `vertical`
   columns (§5.5; constant default, catalog-only change).
5. **A new vertical** gets its own databases on C, or on a fourth instance when load says so — a DSN decision
   (GO-API-147 goal 2), no core change.
6. **Data layer:** each service's `internal/data` opens only `<SVC>_DATABASE_URL` and runs `VerifySearchPath` +
   `VerifyDatabase` (signature and semantics as the DB spec defines them); `TestNoForeignSchemaSQL` is re-pointed
   at `services/**`.

Nothing in this spec may add a cross-database read, not even temporarily.

## 12. Deployment

- **Compose:** `kratos-{customer,staff}`, `…-migrate`, `…-courier` on `oryd/kratos:v26.2.0@sha256:<pinned>` —
  the **only** new third-party image (approved). Config in `infra/kratos/{customer,staff}/{kratos.yml,
  *.schema.json,courier-*.jsonnet,hooks/*.jsonnet}`. No published ports except dev-only loopback admin APIs for
  e2e helpers. Dev SMS and mail: `SMS_PROVIDER=log`.
- **Ports:** the internal listeners (`identity:9121`, `notification:9125`) stay **scrape-only** (today they
  admit only the Prometheus collector). Hook and courier endpoints get dedicated in-cluster ports:
  `identity:9131` (`IDENTITY_HOOK_ADDR`: `/internal/kratos/hooks/*`), `notification:9135`
  (`NOTIFICATION_COURIER_ADDR`: `/internal/courier/*`). The flow proxy's two routes (§7.3) are on identity's HTTP
  port (4021), reached only through nginx's per-listener rewrite.
- **k8s** (`deploy/k8s/base/kratos-{customer,staff}`, overlays `dev`, `dev-hpa`, `prod-gcp`): Deployment `serve`
  (2+ replicas, PDB, HPA for customer), Deployment courier (1 each), Job migrate, headless gRPC Services (§8.2),
  the backoffice HTTPRoute (§7.10), eventlog manifests (P5). **NetworkPolicy edges added**
  (`overlays/prod-gcp/networkpolicy.yaml`, and the table in `deploy/k8s/README.md`):

  | Target | Port | Allowed sources | Why |
  |---|---|---|---|
  | `kratos-customer`, `kratos-staff` | 4433 | `web`, **`identity`** | browser flows; whoami / flow proxy forward (the exchange calls the public API) |
  | `kratos-customer`, `kratos-staff` | 4434 | `identity` | admin API |
  | `identity` | 9131 | `kratos-customer`, `kratos-staff` | webhooks |
  | `notification` | 9135 | `kratos-customer-courier`, `kratos-staff-courier` | courier HTTP channels |
  | `identity` | 4021 | `web` (exists) | now also the two flow-proxy routes, selected by listener |

  `tools/k8s/manifests.test.mjs` asserts every row, plus: no Gateway / nginx route to `:4434`, `:9131`, `:9135`;
  image pinned by digest; no `--dev`; `SECRETS_*` from Secret; `:8081` reachable only through the backoffice
  route with its source restriction.
- **Secrets** (`dticket-kratos-{customer,staff}`): `DSN`, `SECRETS_COOKIE`, `SECRETS_CIPHER` (32 bytes),
  `SECRETS_DEFAULT`, `KRATOS_HOOK_API_KEY`, `COURIER_API_KEY`; notification: `SMS_HTTP_AUTH`, `SMTP_*`; identity:
  `KRATOS_{CUSTOMER,STAFF}_{PUBLIC,ADMIN}_URL`, existing `IDENTITY_PRIVATE_JWK`. Rotation: prepend a new secret.
- **HA:** Ory Kratos pods are stateless; state is in instance C (regional HA). `kratos-customer` down: no new
  logins, no refresh; identity answers refresh with 503 + `Retry-After`; clients keep their token and retry.
  Runbook `ops/runbooks/kratos.md`: pre-scale before on-sale (argon2 CPU, arrival rate of §7.4), courier
  backlog, secret rotation, staff bootstrap and factor reset.

## 13. Security

- **Cookies / CSRF:** `HttpOnly`, `Secure`, host-only, `SameSite=Lax` (customer) / `Strict` (staff), distinct
  names; Ory browser flows carry an anti-CSRF cookie + `csrf_token`; the exchange endpoints keep
  `identity.sameSiteJSON`. CORS stays off (same origin through nginx).
- **Admin API** never public (no route, NetworkPolicy, manifest test). Hooks and courier are in-cluster, so
  `clients.http.disallow_private_ip_ranges` cannot be on: restrict egress by NetworkPolicy; no user-supplied URLs.
  Hook and courier endpoints need the shared key (constant-time compare) and sit on a dedicated port (§12).
- **Abuse** (§7.3, §7.7): per-identifier limits as today plus per-IP limits sized for carrier NAT (login storms
  before a sale are legitimate). The flow proxy fails
  **closed** for code-sending flows and **open** for password login only when the Turnstile breaker says
  Cloudflare is down (the GO-API-132 policy).
- **Enumeration:** not assumed. `security.account_enumeration.mitigate: true` on `kratos-customer`, the
  byte-equal known / unknown test of P2, and the normalising flow proxy as fallback (§7.3, spike S1); throttled
  SMS are silent; registration with an existing phone is the residual leak, bounded by Turnstile and limits.
- **Staff MFA** (§7.4, §7.6): `aal2` to get a token; lost factor reset only by an `admin` (audited, re-enrolment).
- **Audit:** staff login, exchange, role change, saga resolve, refund approval → the owner's `audit_log` +
  `dticket.log.audit.v1`, with `staff.id`; PII hashed as today.
- **Kafka:** one SASL principal today; per-service principals and ACLs from the topic ownership table are a
  follow-up, not a go-live blocker.

## 14. Testing strategy

- **Contract goldens.** Before a service migrates, a recorder runs its int + e2e suites and stores `(request →
  status, selected headers, body)` per route in `services/**/testdata/golden/`, **including** unknown route
  (404), wrong method (405), malformed body, oversized body and missing auth. Comparison is on **parsed JSON**
  (key order and whitespace are not contract; value types are: a number stays a number, `null` stays `null`, an
  absent key stays absent) after normalising volatile values by rule: ids and tokens → placeholders per first
  appearance, timestamps → `<ts>`, `Date`, `traceparent`, `X-Request-Id` dropped; `Content-Type`, `Retry-After`,
  `Cache-Control`, `Set-Cookie` names and attributes compared. Same recorder for gRPC error details and Kafka
  payloads. "Byte-compatible" elsewhere in this document means equal under this comparison.
- **Existing suites move unchanged:** unit, `-tags int` (49 files), `pnpm e2e`, `e2e:scale`, `e2e:chaos`, k6
  `wr-*` / `wr-checkout`. A phase is not done while one is red or newly skipped.
- **Architecture:** `TestTierRules`, `TestModuleTableOwnership`, `TestEveryProjectionHasRebuild`, layer imports,
  `wire check`, `buf breaking` (`WIRE_JSON`). A **vertical smoke test**: a fake vertical `demo` — a test-only
  program under `platform/testkit/demovertical` that imports **no** `services/**/internal` package and drives
  only the public surface (HTTP routes, gRPC admin APIs in the allow-list, Kafka topics): defines a scope and
  sku, buys, pays with MOCK, reports fulfilment, requests an e-mail with its own template — with zero changes
  under `services/core/**`. It is the executable definition of "core is generic".
- **Ory Kratos** (real `oryd/kratos` testcontainer, `testkit.StartKratos`): exchange mints identical claims;
  **block committed, job not run → refresh refused `ACCOUNT_LOCKED`, row still locked**; unblock restores Ory
  state; lost webhook healed at next exchange; `dt_rt` accepted only in the window; no `aal2` → no staff token;
  **buyer token refused on admin routes and staff token on buyer routes** (audience); role matrix; import
  round-trip incl. e-mail-only and `deletion_pending` customers; **per-username lockout parity** with today's
  limiter through the flow proxy; **known vs unknown identifier answers equal** (code login, password login,
  recovery); `PUT /v1/me/account` twice → `ACCOUNT_ALREADY_SET`; settings `profile` method refused. e2e: buyer
  login / signup / recovery; staff bootstrap → onboarding → TOTP login (code computed in the test).
- **Sagas:** crash matrix (failpoint before and after every commit of every step, kill, restart; assert
  convergence, invariants I1–I6 and M1–M3, one ticket set, **exactly one gateway refund call**); the gateway mock
  becomes a separate process with durable state (closes GO-API-117), then the same test on the VNPay sandbox.
  Named cases: **hold expiry races IPN, both commit orders** (expiry first → late branch reopens the saga or
  refunds; IPN first → expiry is a no-op); **duplicate payment refunded → order stays PAID, tickets stay
  VALID, RefundSaga `COMPLETED` at R2, no `order.refunded`**; late payment without stock → refund, no R3 / R4;
  5 answered refusals → `WAITING_HUMAN`; unexpected saga state inside `Apply` → domain transaction commits,
  P1 logged; re-armed deadline is not swallowed by job dedupe; staff retry emits `fulfilment.requested` and
  ticketing answers without issuing twice; duplicate / reordered replies; unknown saga; property test of
  `advance()`; backfill leaves no pre-cutoff order `STUCK`; chaos: ticketing down 10 min after `order.paid` →
  `STUCK` alert → recovery → `COMPLETED`.
- **Kafka:** an invalid `scope-state` record of vertical A parks its key and does not delay vertical B;
  `waitingroom.locked_customer` equals `ListLockedCustomers` after a rebuild; outbox `headers` reach the record.
- **Idempotency scope (P7 exit):** "an idempotent replay with another customer's token is refused" and the
  mount-order test of `POST /v1/me/orders` (auth before lookup before guard), on the go-kratos build.

## 15. Observability

Ory Kratos: Prometheus scrape, OTLP traces, JSON logs without sensitive values. New series:
`dticket_identity_kratos_seconds{op}`, `dticket_identity_flowproxy_total{flow,method,outcome}`,
`dticket_notification_sms_total{outcome}`, courier queue depth / oldest. Alerts: exchange 5xx > 5 % for 2 min (P1
on sale days), courier oldest > 60 s, SMS global circuit open, staff login failure spike. Kafka: existing
`dticket_kafka_*` / `dticket_outbox_*` series plus a lag exporter (go-live condition 3), per-group lag alerts on
the new groups. go-kratos services keep the metric names, log fields and `/readyz` semantics of
`docs/system/operations.md`; `vertical` becomes a label only on low-cardinality business series. Sagas: §10.5.

## 16. Roadmap

Each phase ends shippable and updates `docs/system/*`. Rollback is by image, **except P2 after its point of no
return** (§7.8) and any phase's forward migrations (additive, so the previous image runs on the new schema).

| Phase | Scope | Exit criteria | Go-live blocker closed |
|---|---|---|---|
| **P0** | Database per service (GO-API-147), including the two Ory databases as external-schema entries | its own exit tests; dev cutover done | prerequisite |
| **P1** | **Spike S1 first** (§7.9). `kratos-staff` + courier; `identity.staff`; `-create-staff` bootstrap, onboarding, recovery (§7.10); backoffice hostname / route / source restriction; staff token; `StaffAuth` → `Staff` value, `JWTStaffAuth` everywhere; role matrix; flow proxy (staff); `apps/admin` login; gRPC headless + round_robin; NetworkPolicy edges of §12 | S1 report written, every fallback decision recorded; no admin route reachable without an `aal2` staff token outside dev; audience cross-test, role table test and admin e2e green; a new staff member can be onboarded end to end without database access | "`STAFF_AUTH_MODE` real, RBAC missing" (conditions 5, 8) |
| **P2** | `kratos-customer` + courier; code + password flows; flow proxy with per-identifier limits and Turnstile; courier → notification with core templates; `SMSSender` + vendor; `PUT /v1/me/account` on the admin API; account import; legacy-session window; `apps/web` | identity starts in prod configuration; rehearsal on a staging copy done (`-verify-kratos` clean); buyer e2e green; lockout parity and known / unknown equality tests green; **k6 login storm**: 200 password logins/s and 100 code-login starts/s sustained 10 min with p95 ≤ 800 ms and no 5xx, exchange 500 rps with p95 ≤ 150 ms (Ory hasher argon2id m = 19 456 KiB, t = 2, p = 1 — today's parameters; targets derived from 100 000 buyers arriving in ~10 min, to be re-derived from the real on-sale plan); hot-path k6 unchanged | "no OTP provider: identity cannot start in prod" |
| **P3** | Backbone + sagas on today's code: topic ownership table and `TestTierRules`; `outbox.headers`; `commerce.scope-state` (emit → backfill → verify → switch groups, §6.2), `commerce.fulfilment`, `notification.request` + templates (§5.6); `waitingroom.locked_customer` in parallel with the gRPC source; `dt-vertical`, `vertical` columns; purchase + refund sagas, introduction order of §10.4, backoffice page, durable gateway mock; `catalog.sale_command` | no core group on an app topic; crash matrix and the named saga cases green; refund re-call proven once-only (mock + sandbox); every order paid after the cutoff has a saga row and no pre-cutoff order is `STUCK`; `MANUAL_REQUIRED` has a staff flow; **k6 `wr-checkout` hold p95 / p99 and IPN apply p95 within 5 % of the pre-P3 baseline on the same host** | "refund re-call after pod death unverified" (condition 10); manual-refund flow |
| — | **Go-live is possible here**, with the remaining non-architecture conditions of `docs/system/operations.md` (VNPay API enablement, alert rules, staging p95, cameras) | | |
| **P4** | **Spike S2 first** (go-kratos v3: one generated route with the `jsonenc` codec and a money field, error encoder, raw chained-route group, not-found override; fallback v2.9.2). `api/`, `platform/`, tree of §8.1, golden recorder; **identity** on go-kratos | goldens equal (§14); int + e2e green; image rollback rehearsed | — |
| **P5** | notification, eventlog (incl. its k8s deployment), ticketing | same; device-auth goldens; check-in e2e | — |
| **P6** | catalog (`modules/media`, sale-lock pool) | same; stop-sale / cancel chaos cases | — |
| **P7** | commerce: modules ordering / inventory / payment / risk / guard, generic internal vocabulary and table renames, `TestModuleTableOwnership`, vertical smoke test | same; chained routes mounted raw with the idempotency-scope and mount-order tests green; `e2e:chaos` full; invariants clean; hold p95 ≤ baseline on staging | — |
| **P8** | queue; removal of `ListLockedCustomers` if the projection was proven through one on-sale | §8.4 gate; chaos CH-* green | — |
| **P9** | Cleanup: delete `backend/internal`, chi, `cmd/api` alias, legacy flags and tables; final docs | no `backend/internal/*` left; one layout | — |

P1 and P3 are independent after P0 and may run in parallel; P2 follows P1. P4–P9: one service per release,
never inside an on-sale freeze. A second vertical can start after P3 on the `/v1` field names; `/v2` routes with
generic names are added when it needs them (§5.2) — starting it early is the best test of the core boundary.

## 17. Decisions taken by the owner (2026-12-09)

The eight questions of the first draft were answered; all recommendations were accepted.

| # | Decision | Where |
|---|---|---|
| D1 | go-kratos **v3.0.x**, pinned; spike S2 at the start of P4 confirms it; fallback v2.9.2 with the same layout | §8.1, §16 P4 |
| D2 | `commerce` is **one deployable with one database** and enforced modules (ordering, inventory, payment, risk, guard); payment is the first extraction, on the stated trigger; separate inventory / order services are rejected | §5.3 |
| D3 | **Go-live before the framework migration:** launch after P0–P3; P4–P9 afterwards | §16 |
| D4 | SMS through a **Vietnamese brand-name SMS aggregator** (HTTP API, delivery receipts) contracted by the owner; code depends only on `SMSSender`; e-mail keeps `SMTP_*` | §7.7 |
| D5 | **Two Ory Kratos deployments** of one image: `kratos-customer`, `kratos-staff` | §7.1 |
| D6 | Existing customer sessions: **14-day dual-accept window**, then one re-login; never inside an on-sale window | §7.8 |
| D7 | **No renames** of deployables, databases, roles or topics to show the tier; the tier is a directory and an ownership table | §8.1, §6.2 |
| D8 | SMS code is a **customer** first factor; never for staff. Staff: TOTP by default, WebAuthn for `admin` / `finance` | §7.1 |

Left to operations, not to design: the vendor contract (D4), the backoffice source ranges (§7.10), the real
on-sale arrival plan that fixes the P2 load targets (§16).

## 18. Risks

- go-kratos v3 is five months old; contrib modules and the layout template may lag → spike, fallback v2.9.2.
- protojson differences break a frontend silently → the `jsonenc` codec proven in S2, parsed-JSON goldens with
  type checks, raw handlers for chained and absent-vs-null routes (§8.2).
- "Generic core" designed from one vertical tends to be ticketing with other names → the `demo` vertical test,
  and the honest admission that the vocabulary will be corrected by the first real second vertical.
- Table renames in the oversell-proof SQL (P7) → metadata-only renames, invariants file in the same commit,
  full int + chaos + k6 before merge; if in doubt keep physical names and rename only the API.
- Ory Kratos becomes a dependency of login and refresh → ≥ 2 replicas, pre-scale, 503-tolerant clients.
- Open-source Ory Kratos has no CAPTCHA or rate limiting → the flow proxy and SMS budgets are mandatory.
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
   no alert). Proof: crash matrix with the durable mock and the sandbox; the order-then-saga row locks and the `claim_token` fence; the
   `STUCK` chaos case.
4. **Customer state diverges from Ory Kratos, or the import mislinks accounts** (stale `customer_proj`, a
   locked customer imported active, an unverified e-mail becoming a login). Proof: sync-on-exchange tests,
   block → sessions revoked, `-verify-kratos`, sampled logins on a staging copy, legacy tables kept for the window.
5. **Incompatible responses or events after a service moves** (protojson, renamed fields, a rebuilt
   projection missing rows). Proof: golden replay per route, `buf breaking` `WIRE_JSON`, e2e of all four
   frontends per migrated service, `TestEveryProjectionHasRebuild`.
