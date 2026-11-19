# syntax=docker/dockerfile:1
# nginx image serving the buyer web (apps/web) and the waiting page (apps/waiting-page) with the compose
# `full` profile's config (infra/compose/nginx.conf). Context: the repo root.
# Built with `pnpm pages:build`, i.e. VITE_DEV_TOKEN_FRAGMENT=1 (the dev #token= hand-off): a local image,
# never a production one.
FROM node:24-alpine AS build
RUN corepack enable
WORKDIR /src
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
RUN --mount=type=cache,target=/root/.local/share/pnpm/store pnpm fetch
COPY tsconfig.base.json ./
COPY packages/config/ packages/config/
COPY apps/web/ apps/web/
COPY apps/waiting-page/ apps/waiting-page/
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --offline --frozen-lockfile --filter "@dticket/web..." --filter "@dticket/waiting-page..."
RUN pnpm pages:build

FROM nginx:1.27-alpine
COPY infra/compose/nginx.conf /etc/nginx/nginx.conf
COPY --from=build /src/apps/waiting-page/dist /usr/share/nginx/html
COPY --from=build /src/apps/web/dist /usr/share/nginx/web
