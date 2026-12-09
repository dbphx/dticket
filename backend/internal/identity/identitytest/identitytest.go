// Package identitytest starts identity's gRPC (ProfileService, CustomerAdminService) for the tests of the
// services that call it (waiting room, commerce): the real server and allowlist in dev mode, over the test
// database's identity schema.
package identitytest

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// Start serves identity's gRPC on a loopback port over pgURL's database (owner role; the pool's search_path
// is set to identity) and returns a client connection with caller name caller. rdb gets the blocklist marker
// of a block (nil: none).
func Start(t testing.TB, pgURL string, rdb redis.Cmdable, caller string) *grpc.ClientConn {
	t.Helper()
	cc, err := grpcx.Dial(context.Background(), Serve(t, pgURL, rdb), grpcx.ClientOptions{Caller: caller,
		RetryReads: grpcx.ReadMethods(identityv1.ProfileService_ServiceDesc)})
	if err != nil {
		t.Fatalf("identitytest: dial: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// Serve is Start's server alone: identity's gRPC on a loopback port, its address (host:port) for a process
// under test that dials IDENTITY_GRPC itself.
func Serve(t testing.TB, pgURL string, rdb redis.Cmdable) string {
	t.Helper()
	u, err := platform.WithSearchPath(pgURL, identity.Schema)
	if err != nil {
		t.Fatalf("identitytest: %v", err)
	}
	pool, err := platform.NewPGPool(context.Background(), u, 4, 3*time.Second)
	if err != nil {
		t.Fatalf("identitytest: pool: %v", err)
	}
	t.Cleanup(pool.Close)
	admin := &identity.Admin{Pool: pool}
	if rdb != nil {
		admin.Redis = rdb
	}
	gs, err := identity.NewGRPCServer(identity.GRPCServerOptions{Dev: true, Admin: admin})
	if err != nil {
		t.Fatalf("identitytest: server: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("identitytest: listen: %v", err)
	}
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	return ln.Addr().String()
}
