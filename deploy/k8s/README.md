# Kubernetes manifests (base)

`deploy/k8s/base` holds k8s-ready manifests for the dticket Go services (plan services-split Task 15). It is **not a
cluster setup**: Postgres, Redis, Kafka, the edge (ingress or the nginx gateway), certificates and the Secrets belong to
the platform, and an overlay per environment pins the image tags and sizes the replicas and resources.

Validated without a cluster, in CI and locally:

```sh
pnpm k8s:validate     # kubectl kustomize of base, overlays/dev and overlays/prod-gcp, then tools/k8s/manifests.test.mjs (the rules below)
```

There is no CI configuration in this repository yet; the CI job runs `pnpm k8s:validate` and `pnpm test:gateway`
(tools/gateway/routes.test.mjs, the gateway table below against every service's routes).

## Layout

| Path | What |
|---|---|
| `kustomization.yaml` | namespace `dticket`, label `app.kubernetes.io/part-of: dticket`, the image list (one image per binary) |
| `common/` | ConfigMap `dticket-common` (APP_ENV, LOG_LEVEL, KAFKA_BROKERS, issuer, audience, staff auth) |
| `<svc>/` | `deployment.yaml`, `service.yaml`, `pdb.yaml`, `configmap.yaml` for identity, catalog, commerce, ticketing, notification, queue-http, queue-controller |
| `web/` | the nginx gateway (image `dticket/web`, `apps/web/Dockerfile --build-arg BUILD_MODE=prod`): `:80` buyer edge, `:8081` backoffice; no Secret, probes `GET /` on `http` |
| `jobs/` | `migrate` (`-service=all -backfill-event-state`) and `kafkatopics` (`ensure -env production`), run before each rollout |

Images: `backend/Dockerfile` with `--build-arg BIN=<identity|catalog|commerce|ticketing|notification|queue|migrate|keys|kafkatopics>`
(distroless static, user `nonroot` 65532). queue-http and queue-controller run the same `dticket/queue` image with
`WR_ROLE=http|controller`. `cmd/api` is the deprecated alias of commerce and is not deployed.

## Ports

| Service | `http` (routes) | `grpc` | `internal` (probes, /metrics) |
|---|---|---|---|
| identity | 4021 | 9021 | 9121 |
| catalog | 4022 | 9022 | 9122 |
| commerce | 4023 | 9023 | 9020 |
| ticketing | 4024 | – (9024 reserved) | 9124 |
| notification | 4025 | – | 9125 |
| queue-http | 3000 | – | 3090 |
| queue-controller | – | – | 3100 (`WR_CONTROLLER_METRICS_PORT`) |

The `internal` port is never routed by the edge. The `grpc` ports are cluster-internal (mTLS, `GRPC_TLS_*` from the
Secret `dticket-<svc>-grpc-tls`). The certificate's SAN is the caller name of `grpcx.Allowlist`, not the Deployment
name: `identity`, `catalog`, `commerce`, `notification`, and **`waiting-room` for both queue Deployments**
(`queue-http`, `queue-controller`; identity's `CustomerAdminService` allows `waiting-room` only). A wrong SAN is
`PERMISSION_DENIED`, logged `alert=P1` by the calling client.

## Rules every workload keeps (checked by `tools/k8s/manifests.test.mjs`)

- Probes: startup and liveness `GET /healthz`, readiness `GET /readyz`, all on the `internal` port. Readiness fails
  only on a fatal dependency (Postgres); Redis and Kafka are reported, not fatal (the relays keep the rows, the guard
  and rate limits have their own Redis-down rules). The controller has no traffic: its `/readyz` is its `/healthz`.
- `terminationGracePeriodSeconds: 30` (the services drain HTTP for up to 15 s and stop gRPC within 5 s).
- Pod: `runAsNonRoot`, user/group 65532, seccomp `RuntimeDefault`, no service account token. Container: read-only
  root filesystem (an `emptyDir` on `/tmp` only), no privilege escalation, every capability dropped.
- Config: `envFrom` ConfigMap `dticket-common`, ConfigMap `dticket-<svc>`, Secret `dticket-<svc>`.
- Rollout `maxUnavailable: 0`, a PodDisruptionBudget `minAvailable: 1`, spread over nodes.
- `resources`: **placeholders**, to be sized from k6 runs and production metrics.

## Secrets (provisioned by the platform, never committed)

Every service opens its pools with `VerifyDatabase(ctx, pool, want, dev)` and refuses a pool whose `current_database()` is not its own database (`/commerce`, `/waitingroom`, ...): a wrong DSN path in a Secret is a crash loop, not a silent cross-wiring. Each ConfigMap also sets `PG_INSTANCE`: the logical instance name of the service's database (`pg-commerce`, `pg-wrcat`, `pg-core`; the same in dev and prod, not the Cloud SQL instance id), which the backend reads as the `pg_instance` label of the pool gauges `dticket_pg_pool_*` on `/metrics` (labels `db`, `pg_instance`, `pool`; empty means `unknown`; not `instance`, which Prometheus sets to the scrape target). The settings removed with database-per-service (`CUSTOMER_SOURCE`, `SALE_STATE_SOURCE`, `GUARD_QUEUE_SOURCE`, `TICKETING_MODE`, `NOTIFICATION_MODE`, commerce's `IDENTITY_MODE`, `AVAILABILITY_SOURCE`, `WR_AVAILABILITY_SOURCE`, `WR_ORDER_EVENTS`) are not in any ConfigMap; do not add them back.

| Secret | Keys (env) |
|---|---|
| `dticket-identity` | `IDENTITY_DATABASE_URL` (`svc_identity`, `search_path=identity`), `REDIS_URL`, `IDENTITY_PRIVATE_JWK`, `OTP_PEPPER` |
| `dticket-catalog` | `CATALOG_DATABASE_URL`, `CATALOG_SALE_LOCK_DATABASE_URL` (prod: a DIRECT Postgres DSN, Cloud SQL private IP `:5432`, not the pooler: the sale lock is a session advisory lock), `S3_*` credentials and buckets |
| `dticket-commerce` | `COMMERCE_DATABASE_URL`, `REDIS_URL`, `TURNSTILE_SECRET`, `PAYMENT_METHODS` (e.g. `VNPAY,MOMO`), and the keys of each gateway it lists: VNPay `VNPAY_TMN_CODE`, `VNPAY_HASH_SECRET`, `VNPAY_PAY_URL`, `VNPAY_API_URL`; MoMo `MOMO_PARTNER_CODE`, `MOMO_ACCESS_KEY`, `MOMO_SECRET_KEY`, `MOMO_ENDPOINT`. Optional: `PAYMENT_PUBLIC_BASE_URL` (overrides the ConfigMap's; the origin the gateways call for IPN / return). Every commerce Pod of a database must get the same gateways: a Pod without one hands that gateway's jobs back every minute (WARN `gateway not enabled in this process`) |
| `dticket-ticketing` | `TICKETING_DATABASE_URL`, `TICKET_SIGNING_KEYS`, `TICKET_SIGNING_ACTIVE_KID` (the ticket QR keys) |
| `dticket-notification` | `NOTIFICATION_DATABASE_URL`, `SMTP_*` |
| `dticket-queue-http`, `dticket-queue-controller` | `WAITINGROOM_DATABASE_URL`, `REDIS_URL`, `INTERNAL_TOKEN` (queue-http, >= 16 chars), `WR_TICKET_KEYS` + `WR_TICKET_ACTIVE_KID`, `WR_ADMISSION_KEYS` + `WR_ADMISSION_ACTIVE_KID` (the waiting room signing keys, queue-http), `TURNSTILE_SECRET` (both: the controller builds the verifier too; a Cloudflare test secret is refused in production). The base ConfigMaps set the queue's production adapters `IDENTITY_MODE=real` (the queue's `mock`/`real`), `TURNSTILE_MODE=real`, `METRICS_MODE=real`, and `TURNSTILE_HOSTNAMES` as a placeholder (`dticket.example.invalid`): **set the real buyer hostname(s)** in `overlays/prod-gcp/config.yaml` (both queue ConfigMaps), else every join is refused `BOT_CHECK_FAILED`. Unset or `mock` modes, or no `TURNSTILE_HOSTNAMES`, make the queue refuse to start under `APP_ENV=production` |
| every service Secret above | prod-gcp adds `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD` (Managed Kafka service account key), and `REDIS_URL` is `rediss://` (Memorystore) |
| `dticket-kafkatopics` | `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD` (optional Secret of the `kafkatopics` Job: Managed Kafka needs SASL even to create topics) |
| `dticket-migrate` | the six owner DSNs, direct `:5432`, user `dticket` of the instance: `COMMERCE_OWNER_DATABASE_URL` (A), `WAITINGROOM_OWNER_DATABASE_URL`, `CATALOG_OWNER_DATABASE_URL` (B), `IDENTITY_OWNER_DATABASE_URL`, `TICKETING_OWNER_DATABASE_URL`, `NOTIFICATION_OWNER_DATABASE_URL` (C), each ending `/<svc>`. No `DATABASE_URL` (it selects the removed legacy mode). `KRATOS_CUSTOMER_OWNER_DATABASE_URL` and `KRATOS_STAFF_OWNER_DATABASE_URL` (instance C) join in the Ory phase |
| `dticket-<svc>-grpc-tls` | `tls.crt`, `tls.key` (SAN: `identity`, `catalog`, `commerce`, `notification`; `waiting-room` for `dticket-queue-http-grpc-tls` and `dticket-queue-controller-grpc-tls`), `ca.crt` |

prod-gcp also needs the ConfigMap `dticket-redis-ca` (key `ca.pem`, the Memorystore server CA, a public certificate)
in the namespace: identity, commerce, queue-http and queue-controller mount it at `/etc/dticket/redis-ca` (`REDIS_CA_FILE`).
Service DSNs through the pooler carry `target_session_attrs=read-write` (samples in `overlays/prod-gcp/config.yaml`).

Not complete for a production launch: the buyer OTP has no provider yet (`OTP_MODE` only accepts `log`, refused
outside development: identity does not start under `APP_ENV=production`, i.e. in `overlays/dev` and `overlays/prod-gcp`), and the prod values in the ConfigMaps (`KAFKA_BROKERS`, public URLs, `TURNSTILE_HOSTNAMES`, `PAYMENT_RETURN_ORIGINS`) are placeholders.

Replace before deploy (`overlays/prod-gcp/config.yaml`, all placeholders today): `KAFKA_BROKERS`, `PAYMENT_RETURN_ORIGINS`, `TURNSTILE_HOSTNAMES` (both queue ConfigMaps), `ADMIN_MEDIA_ORIGIN` and `ADMIN_UPLOAD_ORIGIN` (ConfigMap `dticket-web`: the backoffice CSP origins, https and not local, else the prod web image refuses to start), the `*.example.invalid` public URLs of base (`PAYMENT_PUBLIC_BASE_URL`, `MEDIA_PUBLIC_BASE_URL`), and `A_IP` / `B_IP` / `C_IP` in the DSNs of the Secrets (the private IPs of the three Cloud SQL instances).

Startup check: `go test ./backend/cmd/...` runs `TestK8sOverlaysStart` in each service's package. It renders every
overlay (`kubectl kustomize`; skipped without kubectl), assembles each Deployment's env from its ConfigMaps plus
placeholder Secrets (the keys in the table above) and runs the binary's own startup validation, so a missing or
wrong ConfigMap value that would crash-loop a Pod fails the build (`internal/testkit/k8senv`).

## Single-leader work with several replicas

Base pins no replica count (one by default): `overlays/dev` runs 1 of each; `overlays/prod-gcp` scales each by an HPA
(min 2) and pins queue-controller at 2. What must run once is leased in the service's `periodic_lease` table: the outbox
relay (`outbox.relay`, lease 10 s, renewed every 3 s) and the periodic jobs (`jobs.Runner.Every`); queued jobs are
claimed `FOR UPDATE SKIP LOCKED`; Kafka consumers share their consumer group; the waiting room controller elects its
leader in Redis. In-memory caches are per replica by design. `docker-compose.yml` runs one replica of each; `docker-compose.scale.yml` (`pnpm full:up:scale`) runs commerce ×3, queue-http ×2, queue-controller ×2 to prove
it: chaos CH-16 (one replica killed mid-order) and CH-20 (the relay leader killed mid-batch) in `e2e/chaos`.

## Overlays

| Overlay | What |
|---|---|
| `overlays/dev` | the base at 1 replica per workload, no HPA |
| `overlays/dev-hpa` | OrbStack Kubernetes against the compose data stack (`pnpm dev:k8s:up` / `dev:k8s:down`): real HPAs (CPU 60 %; web 1-3, queue-http 1-4, commerce 1-4, the others 1-2; queue-controller 1), images `dticket-*:local` with `imagePullPolicy: Never`, gateway on localhost:18080 / 18081 / 14020, development mocks, Secrets made by `tools/dev/autoscale/up.sh`; metrics-server from `addons/metrics-server` (docs/system/operations.md) |
| `overlays/prod-gcp` | GKE Autopilot, `asia-southeast1`: HPA (CPU 60 %; web 2-6, queue-http 2-10, commerce 2-10, identity / catalog / ticketing / notification 2-6; queue-controller fixed 2), zone spread (`topology.kubernetes.io/zone`), a ServiceAccount per service with a Workload Identity annotation, Gateway API (`gke-l7-global-external-managed`, Cloud Armor `dticket-armor`; domain and certificate are placeholders), NetworkPolicies, Kafka TLS + SASL PLAIN, Redis CA mount |

prod-gcp details worth knowing:

- `API_TASK_COUNT` is `"2"`, only the fallback when commerce cannot read its heartbeat count from Postgres.
- nginx trusts `X-Forwarded-For` only from `35.191.0.0/16`, `130.211.0.0/22` and the Gateway's reserved static IP (`LB_STATIC_IP/32`, placeholder; the Gateway binds it through `addresses`): the global ALB appends its forwarding-rule IP to the header, and `real_ip_recursive` must skip it to reach the buyer. ConfigMap `dticket-web-real-ip` over `/etc/nginx/real_ip.conf`; never RFC1918, every pod is in it.
- The web pod sets the sysctl `net.ipv4.ip_unprivileged_port_start=0` so nginx binds :80 as user 65532 with no capability.
- web's resolver and upstreams: the image default `/etc/nginx/upstreams.conf` (`infra/compose/upstreams.conf`) is for compose (Docker DNS, short names). dev and prod-gcp mount `components/web-upstreams` over it: `resolver kube-dns.kube-system.svc.cluster.local valid=10s` and `<svc>.dticket.svc.cluster.local:<port>` servers, same groups and options.
- NetworkPolicy: `web` accepts only the load balancer ranges on 80 and 8081. Each Go service has its own policy (`<svc>-ingress`) opening each port to its real callers only, plus the managed Prometheus collector (`gmp-system`) on the internal port. Egress is not restricted. The edges, with the client code that needs each:

| Target | Port | Allowed sources | Client |
|---|---|---|---|
| each service with routes | its `http` port | web | the nginx upstreams |
| identity | 4021 (JWKS) | + commerce, queue-http, ticketing | `internal/commerce/app/app.go:304`, `internal/wr/adapters/adapters.go:92`, `cmd/ticketing/main.go:75` |
| queue-http | 3000 (JWKS) | + commerce | `internal/commerce/app/app.go:262` (the guard) |
| identity | 9021 (gRPC) | commerce, queue-http | `internal/commerce/app/app.go:667`, `cmd/queue/main.go:264` (`runHTTP`: CustomerAdmin and ListLockedCustomers; the controller never dials identity) |
| commerce | 9023 (gRPC) | catalog, notification | `cmd/catalog/main.go:257`, `internal/notification/orders.go:34` |
| catalog 9022, ticketing 9024 | gRPC | nobody (health only / reserved) | none |

  No service calls commerce from the queue, and web reaches no gRPC port. Add the edge here and in `networkpolicy.yaml` with any new client.
- The backoffice listener (`:8081`) has no public route: add one only behind a staff IdP.
- **Go-live requirement:** the `dticket/web` image must be a production build: `docker build -f apps/web/Dockerfile --build-arg BUILD_MODE=prod --build-arg VITE_PAYMENT_METHODS=VNPAY,MOMO --build-arg VITE_TURNSTILE_SITE_KEY=<real site key> .` (`pnpm pages:build:prod`: no `VITE_DEV_TOKEN_FRAGMENT`, `VITE_CHECKIN_TEST_HOOK`, `VITE_PAYMENT_SANDBOX`; the build fails on MOCK, a missing or Cloudflare test Turnstile key, and on any dev marker left in the bundles, `tools/web/prod-build.mjs`). The default `BUILD_MODE=dev` is the compose image and must never be pushed. nginx: both modes use `infra/compose/nginx.conf` (:80, :8081, edge limits, real_ip, CSP); dev adds `infra/compose/nginx-mode/dev/` (the :3000 tooling port and the :4020 facade with `/dev/*`), prod adds only `nginx-mode/prod/` (closes `/v1/payments/mock*` in any case on the edge, and an entrypoint guard), and the build runs `dticket-nginx-check` (`infra/compose/nginx-check.sh`; prod: listen ports exactly 80 and 8081, no `/dev/` location, the mock closure, no local/http CSP origin; `tools/gateway/routes.test.mjs` checks both variants). The prod container refuses to start unless `ADMIN_MEDIA_ORIGIN` and `ADMIN_UPLOAD_ORIGIN` (backoffice CSP) are https, non-local origins: prod-gcp sets them in ConfigMap `dticket-web` (`config.yaml`, placeholders).

## Edge (final gateway table)

`infra/compose/nginx.conf` is the reference; an ingress must keep the same table (checked against every service's
routes by `tools/gateway/routes.test.mjs`):

| Listener | Path | Service |
|---|---|---|
| buyer edge | `/wr/v1/*` (`/wr/v1/status` cached 1 s) | queue-http |
| buyer edge | `/v1/auth/`, `= /v1/me`, `/v1/me/account`, `/v1/me/password` | identity |
| buyer edge | `^~ /v1/me/orders`, `/v1/payments/`, `~ ^/v1/shows/[^/]+/seats$` | commerce |
| buyer edge | `/v1/events` | catalog |
| buyer edge | `^~ /v1/me/tickets`, `^~ /v1/checkin/` (`= /v1/checkin/enroll`: 10 r/min per IP, burst 5, JSON 429) | ticketing |
| buyer edge | `^~ /v1/admin/`, any other `/v1/` | 404 |
| backoffice | `~ ^/v1/admin/(shows/[^/]+/(checkin\|attendees)\|checkin/)` | ticketing |
| backoffice | `/v1/admin/emails` | notification (commerce as backup) |
| backoffice | `/v1/admin/trace` | eventlog. The gateway side is in place (`upstream eventlog` in `components/web-upstreams/configmap.yaml`, so the web pod starts); **the eventlog Deployment / Service / NetworkPolicy and a ClickHouse to write to are not in these manifests yet** (GO-API-131 phase 1 is compose only): until they are, the route answers 502 here and nothing else is affected |
| backoffice | `/v1/admin/risk-flags`, `/v1/admin/sales` | commerce |
| backoffice | `/v1/admin/` (rest; seat map upload ≤ 3 MB) | catalog |
| backoffice | `/admin/v1/waiting-room/` | queue-http |

`/dev/*` exists only in development (`IDENTITY_DEV=1`) and only on the compose / dev facade :4020, never on an edge.
