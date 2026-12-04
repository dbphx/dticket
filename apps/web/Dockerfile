# syntax=docker/dockerfile:1
# nginx image serving the buyer web (apps/web), the waiting page (apps/waiting-page), the backoffice
# (apps/admin, /backoffice/) and the check-in PWA (apps/checkin, /checkin/) with the compose
# `full` profile's config (infra/compose/nginx.conf). Context: the repo root.
# Built with `pnpm pages:build`, i.e. VITE_DEV_TOKEN_FRAGMENT=1 (the dev #token= hand-off) and
# VITE_CHECKIN_TEST_HOOK=1 (the check-in PWA's window.__dtScan e2e hook): a local image, never a production one.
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
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --offline --frozen-lockfile --filter "@dticket/web..." --filter "@dticket/waiting-page..." --filter "@dticket/admin..." --filter "@dticket/checkin..."
# Payment methods the checkout offers (comma list, display order): MOCK by default; e.g. MOCK,VNPAY for the sandbox.
ARG VITE_PAYMENT_METHODS=MOCK
# Gateway hosts the checkout may redirect to (comma list); empty = the defaults in apps/web/src/config.ts.
ARG VITE_PAYMENT_HOSTS=
# Cloudflare Turnstile site key of the checkout and the waiting page (GO-API-132); empty = no widget, the dev token
# (the queue / api must then run TURNSTILE_MODE=mock). Dev: Cloudflare's test keys (docs/system/operations.md).
ARG VITE_TURNSTILE_SITE_KEY=
RUN VITE_PAYMENT_METHODS=$VITE_PAYMENT_METHODS VITE_PAYMENT_HOSTS=$VITE_PAYMENT_HOSTS VITE_TURNSTILE_SITE_KEY=$VITE_TURNSTILE_SITE_KEY pnpm pages:build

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
# backoffice CSP img-src: the media origin when it is not the dev CDN (nginx-templates/admin_csp.conf.template)
ENV ADMIN_MEDIA_ORIGIN=http://localhost:8090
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
