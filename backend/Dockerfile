# syntax=docker/dockerfile:1
# One small image per Go binary: docker build -f backend/Dockerfile --build-arg BIN=queue|commerce|catalog|identity|ticketing|notification|eventlog|migrate|keys|kafkatopics|devtls . (api = the deprecated alias of commerce)
# (context: the repo root, for go.work). Lua scripts and SQL migrations are //go:embed-ed in the binary.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.work go.work.sum ./
COPY backend/go.mod backend/go.sum backend/
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY backend/ backend/
ARG BIN=queue
# distroless/static has no libc: CGO off
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./backend/cmd/${BIN} \
 && mkdir -p /out/keys

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
# owned by nonroot, so a fresh named volume mounted at /keys is writable by cmd/keys
COPY --from=build --chown=65532:65532 /out/keys /keys
USER nonroot:nonroot
ENTRYPOINT ["/app"]
