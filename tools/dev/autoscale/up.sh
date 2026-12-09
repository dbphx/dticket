#!/usr/bin/env bash
# pnpm dev:k8s:up: the dev-hpa overlay (deploy/k8s/overlays/dev-hpa) on OrbStack's Kubernetes, against the running
# compose data stack of `pnpm full:up` (project dticket-full). Reads the compose stack, never changes it: no compose
# command, no replica count, no container stopped. Makes the dev Secrets and the dev CA ConfigMap from .dev/tls and the
# compose keys volume (the signing keys the compose services use), applies metrics-server when the Metrics API is
# missing (OrbStack's k3s ships without it), applies the overlay and waits for every Deployment.
# Needs: `orb start k8s` (context orbstack), `pnpm full:up` running, the dticket-*:local images (built by full:up).
set -euo pipefail
cd "$(dirname "$0")/../../.."

CTX=orbstack
NS=dticket
k() { kubectl --context "$CTX" "$@"; }

kubectl config get-contexts "$CTX" >/dev/null 2>&1 || { echo "dev:k8s:up: no kube context '$CTX': run 'orb start k8s'" >&2; exit 1; }
for c in pg-commerce pg-wrcat pg-core pgbouncer redis kafka; do
  [ "$(docker inspect -f '{{.State.Running}}' "dticket-full-$c-1" 2>/dev/null)" = true ] \
    || { echo "dev:k8s:up: dticket-full-$c-1 is not running: pnpm full:up first" >&2; exit 1; }
done
for img in identity catalog commerce ticketing notification queue web; do
  docker image inspect "dticket-$img:local" >/dev/null 2>&1 || { echo "dev:k8s:up: image dticket-$img:local missing: pnpm full:up builds it" >&2; exit 1; }
done
[ -f .dev/tls/ca.pem ] || { echo "dev:k8s:up: .dev/tls/ca.pem missing: pnpm full:up runs devtls" >&2; exit 1; }
openssl x509 -in .dev/tls/server.pem -noout -ext subjectAltName 2>/dev/null | grep -q 'kafka.dticket-full.orb.local' \
  || { echo "dev:k8s:up: the devtls server certificate lacks the OrbStack names: rerun devtls (pnpm full:up) and restart redis / kafka" >&2; exit 1; }

# metrics-server: only when the Metrics API is missing (vendored, pinned: deploy/k8s/addons/metrics-server/README.md)
if ! k get apiservice v1beta1.metrics.k8s.io >/dev/null 2>&1; then
  echo "dev:k8s:up: applying metrics-server (deploy/k8s/addons/metrics-server)"
  k apply -f deploy/k8s/addons/metrics-server/components.yaml
fi
k -n kube-system rollout status deploy/metrics-server --timeout=180s

# the signing keys of the compose services (keys volume of dticket-full; the repo's .env.local as a fallback)
# (alpine pinned: the tag infra/pgbouncer builds from)
if KEYS=$(docker run --rm -v dticket-full_keys:/keys:ro alpine:3.20 cat /keys/.env.local 2>/dev/null); then :; else
  echo "dev:k8s:up: keys volume unreadable, using .env.local" >&2
  KEYS=$(cat .env.local)
fi
# the keys tool writes single-quoted KEY='value' lines (eval: macOS bash 3.2 cannot `source <(...)`)
eval "$KEYS"

PW=${SVC_DB_PASSWORD:-dticket-svc-dev}
REDIS_URL="rediss://:${REDIS_PASSWORD:-dticket-redis-dev}@redis.dticket-full.orb.local:6379/0"
KAFKA_USER=${KAFKA_SASL_USERNAME:-dticket}
KAFKA_PASS=${KAFKA_SASL_PASSWORD:-dticket-kafka-dev}
# one database per service (GO-API-147): each through PgBouncer (transaction pooling, one route per database),
# read-write; the catalog's sale lock (a session advisory lock) straight to its instance, pg-wrcat
IDENTITY_DATABASE_URL="postgres://svc_identity:${PW}@pgbouncer.dticket-full.orb.local:6432/identity?search_path=identity&target_session_attrs=read-write"
CATALOG_DATABASE_URL="postgres://svc_catalog:${PW}@pgbouncer.dticket-full.orb.local:6432/catalog?search_path=catalog&target_session_attrs=read-write"
CATALOG_SALE_LOCK_DATABASE_URL="postgres://svc_catalog:${PW}@pg-wrcat.dticket-full.orb.local:5432/catalog?search_path=catalog"
COMMERCE_DATABASE_URL="postgres://svc_commerce:${PW}@pgbouncer.dticket-full.orb.local:6432/commerce?search_path=commerce&target_session_attrs=read-write"
TICKETING_DATABASE_URL="postgres://svc_ticketing:${PW}@pgbouncer.dticket-full.orb.local:6432/ticketing?search_path=ticketing&target_session_attrs=read-write"
NOTIFICATION_DATABASE_URL="postgres://svc_notification:${PW}@pgbouncer.dticket-full.orb.local:6432/notification?search_path=notification&target_session_attrs=read-write"
WAITINGROOM_DATABASE_URL="postgres://svc_waitingroom:${PW}@pgbouncer.dticket-full.orb.local:6432/waitingroom?search_path=waitingroom&target_session_attrs=read-write"

k create namespace "$NS" --dry-run=client -o yaml | k apply -f -
k -n "$NS" create configmap dticket-dev-ca --from-file=ca.pem=.dev/tls/ca.pem --dry-run=client -o yaml | k apply -f -
secret() { # secret <name> KEY=value...
  local name=$1; shift
  local args=()
  for kv in "$@"; do args+=("--from-literal=$kv"); done
  k -n "$NS" create secret generic "$name" "${args[@]}" --dry-run=client -o yaml | k apply -f -
}
KAFKA=("KAFKA_SASL_USERNAME=$KAFKA_USER" "KAFKA_SASL_PASSWORD=$KAFKA_PASS")
secret dticket-identity "IDENTITY_DATABASE_URL=$IDENTITY_DATABASE_URL" "REDIS_URL=$REDIS_URL" "${KAFKA[@]}" \
  "IDENTITY_PRIVATE_JWK=$IDENTITY_PRIVATE_JWK" "IDENTITY_KID=$IDENTITY_KID" "OTP_PEPPER=$OTP_PEPPER" \
  "IDENTITY_DEV=${IDENTITY_DEV:-1}" "COOKIE_INSECURE=${COOKIE_INSECURE:-1}"
secret dticket-catalog "CATALOG_DATABASE_URL=$CATALOG_DATABASE_URL" "CATALOG_SALE_LOCK_DATABASE_URL=$CATALOG_SALE_LOCK_DATABASE_URL" \
  "${KAFKA[@]}" "S3_ACCESS_KEY=dticket" "S3_SECRET_KEY=dticket-dev-secret"
# Payment gateways: the same ones as the compose commerce (the repo's .env), when set there. This cluster's
# commerce shares the compose database and runs payment.query / refund.execute jobs: without VNPAY_* it would only
# hand VNPay jobs back (GO-API-127 P4), and with VNPAY it can do them. Keys missing from .env keep the overlay's
# defaults (PAYMENT_METHODS=MOCK, PAYMENT_PUBLIC_BASE_URL=http://localhost:18080 in config.yaml): Secret values
# win over the ConfigMap's (envFrom order). Values are never printed.
# VITE_PAYMENT_METHODS / VITE_PAYMENT_HOSTS are baked into dticket-web:local when compose builds it (build args
# from the same .env): the web Pod has no runtime setting for them, so nothing to pass here.
dotenv() { # dotenv KEY: the value of KEY in .env (last line wins; surrounding quotes removed), empty if absent
  [ -f .env ] || return 0
  local line
  line=$(grep -E "^[[:space:]]*(export[[:space:]]+)?$1=" .env | tail -n 1) || return 0
  line=${line#*=}
  line=${line%$'\r'}
  case $line in \"*\") line=${line#\"}; line=${line%\"} ;; \'*\') line=${line#\'}; line=${line%\'} ;; esac
  printf '%s' "$line"
}
PAY=()
for key in PAYMENT_METHODS PAYMENT_PUBLIC_BASE_URL VNPAY_TMN_CODE VNPAY_HASH_SECRET VNPAY_PAY_URL VNPAY_API_URL \
  MOMO_PARTNER_CODE MOMO_ACCESS_KEY MOMO_SECRET_KEY MOMO_ENDPOINT; do
  val=$(dotenv "$key")
  [ -n "$val" ] && PAY+=("$key=$val")
done
[ ${#PAY[@]} -gt 0 ] && echo "dev:k8s:up: commerce gets the payment keys of .env: $(printf '%s\n' "${PAY[@]}" | cut -d= -f1 | tr '\n' ' ')"
secret dticket-commerce "COMMERCE_DATABASE_URL=$COMMERCE_DATABASE_URL" "REDIS_URL=$REDIS_URL" "${KAFKA[@]}" ${PAY[@]+"${PAY[@]}"}
secret dticket-ticketing "TICKETING_DATABASE_URL=$TICKETING_DATABASE_URL" "${KAFKA[@]}" \
  "TICKET_SIGNING_KEYS=$TICKET_SIGNING_KEYS" "TICKET_SIGNING_ACTIVE_KID=$TICKET_SIGNING_ACTIVE_KID"
secret dticket-notification "NOTIFICATION_DATABASE_URL=$NOTIFICATION_DATABASE_URL" "${KAFKA[@]}"
for q in queue-http queue-controller; do
  secret "dticket-$q" "WAITINGROOM_DATABASE_URL=$WAITINGROOM_DATABASE_URL" "REDIS_URL=$REDIS_URL" "${KAFKA[@]}" \
    "INTERNAL_TOKEN=dev-internal-token-change-me" \
    "WR_TICKET_KEYS=$WR_TICKET_KEYS" "WR_TICKET_ACTIVE_KID=$WR_TICKET_ACTIVE_KID" \
    "WR_ADMISSION_KEYS=$WR_ADMISSION_KEYS" "WR_ADMISSION_ACTIVE_KID=$WR_ADMISSION_ACTIVE_KID"
done

k apply -k deploy/k8s/overlays/dev-hpa
for d in identity catalog commerce ticketing notification queue-http queue-controller web; do
  k -n "$NS" rollout status "deploy/$d" --timeout=300s
done
k -n "$NS" get pods -o wide
k -n "$NS" get hpa
echo "dev-hpa up: buyer http://localhost:18080, backoffice http://localhost:18081, api facade http://localhost:14020"
