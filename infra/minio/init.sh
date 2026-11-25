#!/bin/sh
# One-shot setup of the dev object store (docker-compose service minio-init, image pgsty/mc). Idempotent.
#   - bucket $S3_BUCKET (private: no listing, no anonymous access)
#   - anonymous GET on media/ only: the CDN (infra/cdn/nginx.conf) reads it unsigned; uploads/ stays private
#     (production: CloudFront with OAC, no anonymous access at all, 01 §1.6)
#   - lifecycle: uploads/ expire after 1 day (abandoned or refused uploads; media.process deletes the rest)
#   - the seed's placeholder covers (infra/minio/seed, rows in backend/migrations/seed/dev.sql)
set -eu
: "${S3_BUCKET:=dticket-media-dev}"
alias_ok=0
for _ in $(seq 1 60); do
  if mc alias set local http://minio:9000 "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD" >/dev/null 2>&1 && mc ls local >/dev/null 2>&1; then
    alias_ok=1
    break
  fi
  sleep 1
done
[ "$alias_ok" = 1 ] || { echo "minio-init: minio not reachable" >&2; exit 1; }

mc mb --ignore-existing "local/$S3_BUCKET"
mc anonymous set none "local/$S3_BUCKET"
mc anonymous set download "local/$S3_BUCKET/media/"
mc ilm import "local/$S3_BUCKET" <<'JSON'
{"Rules":[{"ID":"expire-uploads","Status":"Enabled","Filter":{"Prefix":"uploads/"},"Expiration":{"Days":1}}]}
JSON
mc cp --recursive --attr "Cache-Control=public, max-age=31536000, immutable;Content-Type=image/jpeg" \
  /seed/media/ "local/$S3_BUCKET/media/"
echo "minio-init: bucket $S3_BUCKET ready"
