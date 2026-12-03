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
RUN pnpm pages:build

FROM nginx:1.27-alpine
COPY infra/compose/nginx.conf /etc/nginx/nginx.conf
COPY infra/compose/real_ip.conf /etc/nginx/real_ip.conf
COPY infra/compose/upstreams.conf /etc/nginx/upstreams.conf
COPY --from=build /src/apps/waiting-page/dist /usr/share/nginx/html
COPY --from=build /src/apps/web/dist /usr/share/nginx/web
COPY --from=build /src/apps/admin/dist /usr/share/nginx/admin
COPY --from=build /src/apps/checkin/dist /usr/share/nginx/checkin
