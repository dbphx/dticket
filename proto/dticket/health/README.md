# Health

There is no `dticket.health` proto package. Every gRPC server uses the standard
[`grpc.health.v1.Health`](https://github.com/grpc/grpc/blob/master/doc/health-checking.md) service,
registered by `grpcx.NewServer` (`backend/internal/platform/grpcx`).

- `Check` with an empty `service` answers the process readiness: `SERVING` when every check of the
  `health.Registry` passes (the same checks as HTTP `/readyz`), `NOT_SERVING` otherwise.
- HTTP `/healthz` is liveness only (the process answers), unchanged.
- The health and reflection RPCs need no deadline and no caller identity (probes, grpcurl).
