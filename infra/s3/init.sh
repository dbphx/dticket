#!/bin/sh
# One-shot setup of the dev object store (docker-compose service s3-init, same SeaweedFS image as s3). Idempotent.
# Talks plain S3 API (SigV4 signed below with busybox sha256sum + xxd + nc: the image has no curl, aws or mc),
# so the same calls would work against any S3 store; nothing here depends on SeaweedFS.
#   - $S3_UPLOAD_BUCKET: private; presigned PUT target of the backoffice (raw uploads). Bucket CORS: PUT from
#     $CORS_ORIGIN only (the backoffice origin). Anonymous GET / LIST refused: infra/s3/s3.json grants the
#     anonymous identity nothing on it.
#   - $S3_BUCKET: processed media only; anonymous GetObject (no List, no Write) comes from infra/s3/s3.json.
#     The CDN (infra/cdn/nginx.conf) reads it unsigned (production: CloudFront with OAC, no anonymous access).
#   - no lifecycle rule: the hourly media.abandoned task deletes the raw upload of every abandoned asset.
#   - the seed's placeholder covers (infra/s3/seed, rows in backend/migrations/seed/catalog.sql) into $S3_BUCKET.
set -eu
: "${S3_HOST:=s3}" "${S3_PORT:=8333}" "${S3_REGION:=us-east-1}"
: "${S3_BUCKET:=dticket-media-dev}" "${S3_UPLOAD_BUCKET:=dticket-uploads-dev}" "${CORS_ORIGIN:=http://localhost:8081}"
: "${S3_ACCESS_KEY:?}" "${S3_SECRET_KEY:?}"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

sha_hex() { sha256sum | cut -d' ' -f1; }
str_hex() { printf '%s' "$1" | xxd -p | tr -d '\n'; }
xor_hex() { # $1 hex (64 bytes), $2 byte (hex) → hex of each byte xor $2
  printf '%s\n' "$1" | fold -w2 | while read -r b; do printf '%02x' $((0x$b ^ 0x$2)); done
}
hmac_hex() { # HMAC-SHA256: $1 key (hex, ≤ 64 bytes), $2 message → hex
  k=$(printf '%-128s' "$1" | tr ' ' 0)
  inner=$({ xor_hex "$k" 36 | xxd -r -p; printf '%s' "$2"; } | sha_hex)
  { xor_hex "$k" 5c | xxd -r -p; printf '%s' "$inner" | xxd -r -p; } | sha_hex
}

# s3 METHOD PATH QUERY BODYFILE [header:value ...] → prints the HTTP status, the response body to $tmp/out
s3() {
  method=$1 path=$2 query=$3 body=$4
  shift 4
  now=$(date -u +%Y%m%dT%H%M%SZ)
  day=${now%%T*}
  hash=$(sha_hex <"$body")
  host="$S3_HOST:$S3_PORT"
  # canonical headers: lower-case names, sorted; the extra ones come in sorted already (callers keep it so)
  extra=""
  signed=""
  for h in "$@"; do
    extra="$extra${h%%:*}:${h#*:}
"
    signed="$signed${h%%:*};"
  done
  canon_headers="${extra}host:$host
x-amz-content-sha256:$hash
x-amz-date:$now
"
  signed="${signed}host;x-amz-content-sha256;x-amz-date"
  creq=$(printf '%s\n%s\n%s\n%s\n%s\n%s' "$method" "$path" "$query" "$canon_headers" "$signed" "$hash")
  scope="$day/$S3_REGION/s3/aws4_request"
  sts=$(printf 'AWS4-HMAC-SHA256\n%s\n%s\n%s' "$now" "$scope" "$(printf '%s' "$creq" | sha_hex)")
  key=$(hmac_hex "$(str_hex "AWS4$S3_SECRET_KEY")" "$day")
  key=$(hmac_hex "$key" "$S3_REGION")
  key=$(hmac_hex "$key" s3)
  key=$(hmac_hex "$key" aws4_request)
  sig=$(hmac_hex "$key" "$sts")
  url=$path
  [ -n "$query" ] && url="$path?$query"
  {
    printf '%s %s HTTP/1.1\r\nHost: %s\r\n' "$method" "$url" "$host"
    for h in "$@"; do printf '%s: %s\r\n' "${h%%:*}" "${h#*:}"; done
    printf 'x-amz-content-sha256: %s\r\nx-amz-date: %s\r\n' "$hash" "$now"
    printf 'Authorization: AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s\r\n' \
      "$S3_ACCESS_KEY" "$scope" "$signed" "$sig"
    printf 'Content-Length: %s\r\nConnection: close\r\n\r\n' "$(wc -c <"$body" | tr -d ' ')"
    cat "$body"
  } | nc -w 10 "$S3_HOST" "$S3_PORT" >"$tmp/out" || true
  sed -n '1s/^HTTP\/1\.[01] \([0-9]*\).*/\1/p' "$tmp/out"
}

: >"$tmp/empty"
ok=0
for _ in $(seq 1 120); do
  if [ "$(s3 GET / "" "$tmp/empty")" = 200 ]; then
    ok=1
    break
  fi
  sleep 1
done
[ "$ok" = 1 ] || { echo "s3-init: $S3_HOST:$S3_PORT not reachable" >&2; cat "$tmp/out" >&2; exit 1; }

need() { # $1 expected status list (space separated), $2 status, $3 what
  case " $1 " in *" $2 "*) ;; *) echo "s3-init: $3: HTTP $2" >&2; cat "$tmp/out" >&2; exit 1 ;; esac
}

for b in "$S3_BUCKET" "$S3_UPLOAD_BUCKET"; do
  st=$(s3 PUT "/$b" "" "$tmp/empty")
  # 409 BucketAlreadyOwnedByYou / BucketAlreadyExists on a re-run
  need "200 409" "$st" "create bucket $b"
done

cat >"$tmp/cors.xml" <<XML
<CORSConfiguration><CORSRule><AllowedOrigin>$CORS_ORIGIN</AllowedOrigin><AllowedMethod>PUT</AllowedMethod><AllowedHeader>*</AllowedHeader><ExposeHeader>ETag</ExposeHeader><MaxAgeSeconds>600</MaxAgeSeconds></CORSRule></CORSConfiguration>
XML
md5=$(md5sum <"$tmp/cors.xml" | cut -d' ' -f1 | xxd -r -p | base64)
need 200 "$(s3 PUT "/$S3_UPLOAD_BUCKET" "cors=" "$tmp/cors.xml" "content-md5:$md5")" "cors on $S3_UPLOAD_BUCKET"

n=0
for f in $(cd /seed && find media -type f -name '*.jpg' | sort); do
  need 200 "$(s3 PUT "/$S3_BUCKET/$f" "" "/seed/$f" "cache-control:public, max-age=31536000, immutable" \
    "content-type:image/jpeg")" "seed $f"
  n=$((n + 1))
done
echo "s3-init: buckets $S3_BUCKET (media) and $S3_UPLOAD_BUCKET (uploads, CORS $CORS_ORIGIN) ready, $n seed objects"
