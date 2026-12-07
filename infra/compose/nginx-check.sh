#!/bin/sh
# dticket-nginx-check dev|prod: checks the web image's effective nginx config (apps/web/Dockerfile runs it as the
# last build step; the runbook runs it against a pushed image, ops/runbooks/gcp-setup.md §1).
#   docker run --rm --entrypoint dticket-nginx-check -e ADMIN_MEDIA_ORIGIN=https://media.DOMAIN \
#     -e ADMIN_UPLOAD_ORIGIN=https://storage.googleapis.com IMAGE prod
# Renders the templates the way the entrypoint does (sourcing the image's *.envsh first, so a prod image refuses
# local origins here too), requires `nginx -T` to succeed, then for prod: the listen ports are exactly 80 and
# 8081, no location contains /dev/, the edge closes the MOCK gateway, and no CSP names a local or http origin.
# Run as root (writes /etc/nginx/wr); exits non-zero with the reason on any failure.
set -eu
mode="${1:-}"
case "$mode" in dev|prod) ;; *) echo "usage: dticket-nginx-check dev|prod" >&2; exit 2 ;; esac
fail() { echo "dticket-nginx-check $mode: $*" >&2; exit 1; }

for f in $(find /docker-entrypoint.d -maxdepth 1 -type f -name '*.envsh' | sort -V); do
    [ -x "$f" ] || continue
    . "$f" || fail "$f refused the env"
done
/docker-entrypoint.d/20-envsubst-on-templates.sh >/dev/null || fail "template rendering failed"
out=$(mktemp)
nginx -T >"$out" 2>&1 || { cat "$out" >&2; fail "nginx -T failed"; }
conf=$(mktemp)
sed 's/#.*//' "$out" >"$conf"

if [ "$mode" = prod ]; then
    ports=$(grep -E '^[[:space:]]*listen[[:space:]]' "$conf" | sed -E 's/^[[:space:]]*listen[[:space:]]+([^;[:space:]]+).*/\1/; s/.*://' | sort -u | tr '\n' ' ')
    [ "$ports" = "80 8081 " ] || fail "listen ports are '$ports', want exactly '80 8081 ' (a dev listener such as :3000 / :4020?)"
    if grep -nE 'location[[:space:]][^{]*/dev/' "$conf" >&2; then fail "a /dev/ location (above)"; fi
    grep -qF 'location ~* ^/v1/payments/mock(/|$)' "$conf" || fail "the edge does not close /v1/payments/mock (edge.d/no-dev-routes.conf)"
    if grep -n 'Content-Security-Policy' "$conf" | grep -E 'localhost|127\.0\.0\.1|http://' >&2; then fail "a CSP names a local or http origin (above)"; fi
fi
rm -f "$out" "$conf"
echo "dticket-nginx-check $mode: ok"
