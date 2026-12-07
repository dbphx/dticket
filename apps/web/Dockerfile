# syntax=docker/dockerfile:1
# nginx image serving the buyer web (apps/web), the waiting page (apps/waiting-page), the backoffice
# (apps/admin, /backoffice/) and the check-in PWA (apps/checkin, /checkin/) with the compose
# `full` profile's config (infra/compose/nginx.conf). Context: the repo root.
#
# BUILD_MODE picks the frontend build (default dev, what docker-compose.yml builds):
# - dev:  `pnpm pages:build`: VITE_DEV_TOKEN_FRAGMENT=1 (the dev #token= hand-off), VITE_CHECKIN_TEST_HOOK=1 (the
#         check-in PWA's window.__dtScan e2e hook), VITE_PAYMENT_SANDBOX=1 (gateway sandbox pages), payment methods
#         MOCK unless set. A local / e2e image, never a production one.
# - prod: `pnpm pages:build:prod`: every dev switch off. tools/web/prod-build.mjs refuses the build unless
#         VITE_PAYMENT_METHODS lists real gateways only (no MOCK) and VITE_TURNSTILE_SITE_KEY is a real site key (not
#         empty, not a Cloudflare test key), then scans the built dist/ for dev markers (__dtScan, the token hand-off,
#         MOCK, test keys, localhost, source maps) and fails the build on any:
#   docker build -f apps/web/Dockerfile --build-arg BUILD_MODE=prod --build-arg VITE_PAYMENT_METHODS=VNPAY,MOMO \
#     --build-arg VITE_TURNSTILE_SITE_KEY="$TURNSTILE_SITE_KEY" -t "$REG/web:$TAG" .
# nginx: both modes use infra/compose/nginx.conf (the :80 edge and :8081 backoffice, the waiting-room edge limits,
# real_ip, the backoffice CSP template) plus infra/compose/nginx-mode/$BUILD_MODE/: dev adds the :3000 queue-http
# tooling port and the :4020 api facade (/dev/*); prod adds no listener and closes the MOCK gateway's
# /v1/payments/mock* (any case) on the edge, and an entrypoint guard: the container refuses to start unless
# ADMIN_MEDIA_ORIGIN and ADMIN_UPLOAD_ORIGIN (backoffice CSP) are https, non-local origins. The last step runs
# dticket-nginx-check (infra/compose/nginx-check.sh): renders the templates, requires `nginx -T` to succeed, and in
# prod fails unless the listen ports are exactly 80 and 8081, no location has /dev/, the closure is there and no CSP
# names a local or http origin. Check a built image the same way (ops/runbooks/gcp-setup.md §1).
ARG BUILD_MODE=dev
FROM node:24-alpine AS build
RUN corepack enable
WORKDIR /src
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm fetch
COPY tsconfig.base.json ./
COPY packages/config/ packages/config/
COPY packages/qr/ packages/qr/
COPY apps/web/ apps/web/
COPY apps/waiting-page/ apps/waiting-page/
COPY apps/admin/ apps/admin/
COPY apps/checkin/ apps/checkin/
COPY tools/web/prod-build.mjs tools/web/
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --offline --frozen-lockfile --filter "@dticket/web..." --filter "@dticket/waiting-page..." --filter "@dticket/admin..." --filter "@dticket/checkin..."
# dev | prod (see the header)
ARG BUILD_MODE
# Payment methods the checkout offers (comma list, display order). Empty: MOCK in dev (pnpm pages:build), a build
# error in prod. E.g. MOCK,VNPAY for the sandbox; VNPAY,MOMO in production.
ARG VITE_PAYMENT_METHODS=
# Gateway hosts the checkout may redirect to (comma list); empty = the defaults in apps/web/src/config.ts.
ARG VITE_PAYMENT_HOSTS=
# Cloudflare Turnstile site key of the checkout and the waiting page (GO-API-132); empty = no widget, the dev token
# (the queue / api must then run TURNSTILE_MODE=mock). Dev: Cloudflare's test keys (docs/system/testing.md).
# Prod: required, the site's real key.
ARG VITE_TURNSTILE_SITE_KEY=
# The backoffice's link to the public site (apps/admin/src/public-site.ts); empty = the host without "admin.".
ARG VITE_PUBLIC_WEB_URL=
RUN export VITE_PAYMENT_METHODS="$VITE_PAYMENT_METHODS" VITE_PAYMENT_HOSTS="$VITE_PAYMENT_HOSTS" \
      VITE_TURNSTILE_SITE_KEY="$VITE_TURNSTILE_SITE_KEY" VITE_PUBLIC_WEB_URL="$VITE_PUBLIC_WEB_URL" && \
    case "$BUILD_MODE" in \
      dev) pnpm pages:build ;; \
      prod) pnpm pages:build:prod ;; \
      *) echo "BUILD_MODE=$BUILD_MODE: want dev or prod" >&2; exit 1 ;; \
    esac

FROM nginx:1.27-alpine
COPY infra/compose/nginx.conf /etc/nginx/nginx.conf
COPY infra/compose/real_ip.conf /etc/nginx/real_ip.conf
COPY infra/compose/upstreams.conf /etc/nginx/upstreams.conf
# GO-API-124 F6: the waiting room's per-IP edge limits, rendered at start by the image's envsubst step
# (/etc/nginx/templates → /etc/nginx/wr); override with WR_EDGE_* in the container env.
COPY infra/compose/nginx-templates/ /etc/nginx/templates/
ENV NGINX_ENVSUBST_OUTPUT_DIR=/etc/nginx/wr
RUN mkdir -p /etc/nginx/wr
# per device (IP + X-Device-Hash) and per IP (a cap for ~1 000 buyers behind one carrier NAT IP); see
# infra/compose/nginx-templates/wr_limit_zones.conf.template
# backoffice CSP (nginx-templates/admin_csp.conf.template): the media (img-src) and upload (connect-src) origins.
# These defaults are the compose dev stack's; a BUILD_MODE=prod container refuses to start until both are set to
# https origins (nginx-mode/prod/docker-entrypoint.d/05-dticket-prod-origins.envsh), and empties the dev CDN.
ENV ADMIN_MEDIA_ORIGIN=http://localhost:8090
ENV ADMIN_DEV_CDN_ORIGIN=http://localhost:8090
ENV ADMIN_UPLOAD_ORIGIN=http://localhost:9000
ENV WR_EDGE_JOIN_RATE=5r/s
ENV WR_EDGE_JOIN_BURST=20
ENV WR_EDGE_JOIN_IP_RATE=50r/s
ENV WR_EDGE_JOIN_IP_BURST=500
ENV WR_EDGE_REDEEM_RATE=10r/s
ENV WR_EDGE_REDEEM_BURST=40
ENV WR_EDGE_REDEEM_IP_RATE=100r/s
ENV WR_EDGE_REDEEM_IP_BURST=1000
COPY --from=build /src/apps/waiting-page/dist /usr/share/nginx/html
COPY --from=build /src/apps/web/dist /usr/share/nginx/web
COPY --from=build /src/apps/admin/dist /usr/share/nginx/admin
COPY --from=build /src/apps/checkin/dist /usr/share/nginx/checkin
# The mode's nginx pieces (header): nginx-mode/<mode>/ goes to /etc/nginx, except its docker-entrypoint.d/ (prod:
# the origin guard) which joins the image's own. Then the config check (infra/compose/nginx-check.sh, also in the
# image as dticket-nginx-check for the runbook); prod checks with stand-in https origins, the real ones come at run
# time. The rendered templates are dropped again: the entrypoint renders them at start from the container env.
COPY infra/compose/nginx-check.sh /usr/local/bin/dticket-nginx-check
COPY infra/compose/nginx-mode/ /tmp/nginx-mode/
ARG BUILD_MODE
RUN set -e; \
    case "$BUILD_MODE" in dev|prod) ;; *) echo "BUILD_MODE=$BUILD_MODE: want dev or prod" >&2; exit 1 ;; esac; \
    mkdir -p /etc/nginx/listeners.d /etc/nginx/edge.d; \
    cp -R "/tmp/nginx-mode/$BUILD_MODE/." /etc/nginx/; \
    if [ -d /etc/nginx/docker-entrypoint.d ]; then \
      chmod 0755 /etc/nginx/docker-entrypoint.d/*; mv /etc/nginx/docker-entrypoint.d/* /docker-entrypoint.d/; rmdir /etc/nginx/docker-entrypoint.d; \
    fi; \
    rm -rf /tmp/nginx-mode; \
    chmod 0755 /usr/local/bin/dticket-nginx-check; \
    if [ "$BUILD_MODE" = prod ]; then \
      ADMIN_MEDIA_ORIGIN=https://media.build-check.invalid ADMIN_UPLOAD_ORIGIN=https://upload.build-check.invalid dticket-nginx-check prod; \
    else \
      dticket-nginx-check dev; \
    fi; \
    rm -f /etc/nginx/wr/*.conf
