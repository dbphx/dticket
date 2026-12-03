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
| `web/` | the nginx gateway (image `dticket/web`, `apps/web/Dockerfile`): `:80` buyer edge, `:8081` backoffice; no Secret, probes `GET /` on `http` |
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

| Secret | Keys (env) |
|---|---|
| `dticket-identity` | `IDENTITY_DATABASE_URL` (`svc_identity`, `search_path=identity`), `REDIS_URL`, `IDENTITY_PRIVATE_JWK`, `OTP_PEPPER` |
| `dticket-catalog` | `CATALOG_DATABASE_URL`, `CATALOG_SALE_LOCK_DATABASE_URL` (prod: a DIRECT Postgres DSN, Cloud SQL private IP `:5432`, not the pooler: the sale lock is a session advisory lock), `S3_*` credentials and buckets |
| `dticket-commerce` | `COMMERCE_DATABASE_URL`, `REDIS_URL`, payment provider keys (`VNPAY_*`, `MOMO_*`), `PAYMENT_METHODS`, `TURNSTILE_SECRET` |
| `dticket-ticketing` | `TICKETING_DATABASE_URL`, `TICKET_SIGNING_KEYS`, `TICKET_SIGNING_ACTIVE_KID` (the ticket QR keys) |
| `dticket-notification` | `NOTIFICATION_DATABASE_URL`, `SMTP_*` |
| `dticket-queue-http`, `dticket-queue-controller` | `WAITINGROOM_DATABASE_URL`, `REDIS_URL`, `INTERNAL_TOKEN`, `WR_TICKET_KEYS`, `WR_ADMISSION_KEYS` (the waiting room signing keys), `TURNSTILE_SECRET` |
| every service Secret above | prod-gcp adds `KAFKA_SASL_USERNAME`, `KAFKA_SASL_PASSWORD` (Managed Kafka service account key), and `REDIS_URL` is `rediss://` (Memorystore) |
| `dticket-migrate` | `DATABASE_URL` (the owner role `dticket`) |
| `dticket-<svc>-grpc-tls` | `tls.crt`, `tls.key` (SAN: `identity`, `catalog`, `commerce`, `notification`; `waiting-room` for `dticket-queue-http-grpc-tls` and `dticket-queue-controller-grpc-tls`), `ca.crt` |

prod-gcp also needs the ConfigMap `dticket-redis-ca` (key `ca.pem`, the Memorystore server CA, a public certificate)
in the namespace: identity, commerce, queue-http and queue-controller mount it at `/etc/dticket/redis-ca` (`REDIS_CA_FILE`).
Service DSNs through the pooler carry `target_session_attrs=read-write` (samples in `overlays/prod-gcp/config.yaml`).

Not complete for a production launch: the buyer OTP has no provider yet (`OTP_MODE` only accepts `log`, refused
outside development), and the prod values in the ConfigMaps (`KAFKA_BROKERS`, public URLs) are placeholders.

## Single-leader work with several replicas

Base pins no replica count (one by default): `overlays/dev` runs 1 of each; `overlays/prod-gcp` scales each by an HPA
(min 2) and pins queue-controller at 2. What must run once is leased in the service's `periodic_lease` table: the outbox
relay (`outbox.relay`, lease 10 s, renewed every 3 s) and the periodic jobs (`jobs.Runner.Every`); queued jobs are
claimed `FOR UPDATE SKIP LOCKED`; Kafka consumers share their consumer group; the waiting room controller elects its
leader in Redis. In-memory caches are per replica by design. Compose runs commerce with `deploy.replicas: 2` to prove
it: chaos CH-16 (one replica killed mid-order) and CH-20 (the relay leader killed mid-batch) in `e2e/chaos`.

## Overlays

| Overlay | What |
|---|---|
| `overlays/dev` | the base at 1 replica per workload, no HPA |
| `overlays/prod-gcp` | GKE Autopilot, `asia-southeast1`: HPA (CPU 60 %; web 2-6, queue-http 2-10, commerce 2-10, identity / catalog / ticketing / notification 2-6; queue-controller fixed 2), zone spread (`topology.kubernetes.io/zone`), a ServiceAccount per service with a Workload Identity annotation, Gateway API (`gke-l7-global-external-managed`, Cloud Armor `dticket-armor`; domain and certificate are placeholders), NetworkPolicies, Kafka TLS + SASL PLAIN, Redis CA mount |

prod-gcp details worth knowing:

- `API_TASK_COUNT` is `"2"`, only the fallback when commerce cannot read its heartbeat count from Postgres.
- nginx trusts `X-Forwarded-For` only from `35.191.0.0/16` and `130.211.0.0/22` (ConfigMap `dticket-web-real-ip` over `/etc/nginx/real_ip.conf`); never RFC1918, every pod is in it.
- NetworkPolicy: `web` accepts only the load balancer ranges on 80 and 8081; the Go services accept only dticket pods (web and each other) plus the managed Prometheus collector on the internal ports. Egress is not restricted.
- The backoffice listener (`:8081`) has no public route: add one only behind a staff IdP.
- The web image's nginx.conf resolves upstreams with the compose resolver (`127.0.0.11`); an image for a cluster must point `resolver` at kube-dns before this overlay serves traffic.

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
| backoffice | `/v1/admin/risk-flags` | commerce |
| backoffice | `/v1/admin/` (rest; seat map upload ≤ 3 MB) | catalog |
| backoffice | `/admin/v1/waiting-room/` | queue-http |

`/dev/*` exists only in development (`IDENTITY_DEV=1`) and only on the compose / dev facade :4020, never on an edge.
