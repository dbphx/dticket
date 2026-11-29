// Package grpcx is the shared gRPC layer between dticket services (plan 2026-11-30-services-split, "gRPC
// rules"): the server with its interceptor chain (NewServer), the client (Dial), the error contract that
// carries the public HTTP error envelope across a hop (Error, HTTPError) and the caller allowlist (authz.go).
package grpcx

import (
	"context"

	"google.golang.org/grpc/metadata"
)

// Metadata keys between services. A buyer JWT is never forwarded over gRPC.
const (
	// MDCaller names the calling service (dev/compose identity; prod uses the client certificate's SAN).
	MDCaller = "x-dticket-caller"
	// MDActor is the staff member behind an admin call. Sent only on admin calls; the callee writes its
	// own audit row with it.
	MDActor = "x-dticket-actor"
)

type actorKey struct{}
type callerKey struct{}

// WithActor returns ctx whose outgoing gRPC calls (through a Dial-ed client) carry x-dticket-actor.
func WithActor(ctx context.Context, staffID string) context.Context {
	return context.WithValue(ctx, actorKey{}, staffID)
}

// Actor is the staff actor of an incoming call (x-dticket-actor), "" when the call has none.
func Actor(ctx context.Context) string {
	return firstMD(ctx, MDActor)
}

// Caller is the authenticated caller of an incoming call as the server's identity interceptor saw it
// (certificate SAN in prod, x-dticket-caller in dev), "" when unknown.
func Caller(ctx context.Context) string {
	c, _ := ctx.Value(callerKey{}).(string)
	return c
}

func withCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func outgoingActor(ctx context.Context) string {
	a, _ := ctx.Value(actorKey{}).(string)
	return a
}

func firstMD(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}
