package grpcx

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var testAuthz = map[string][]string{"/" + testService + "/*": {"catalog"}}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func rawClient(t *testing.T, addr string, creds credentials.TransportCredentials) *grpc.ClientConn {
	t.Helper()
	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// A non-dev server rejects a call without a deadline (INVALID_ARGUMENT) before anything else; a dev
// server accepts it; health checks never need one; the Dial client refuses to send one.
func TestDeadlineRequired(t *testing.T) {
	pki := newPKI(t)
	prod := &testSrv{}
	addr := serve(t, NewServer(ServerOptions{Name: "commerce", Authz: testAuthz, TLS: pki.serverTLS(t, "commerce")}), prod)
	cc := rawClient(t, addr, credentials.NewTLS(pki.clientTLS(t, "catalog", "commerce")))

	err := call(context.Background(), cc, getThing)
	require.Equal(t, codes.InvalidArgument, status.Code(err), err)
	require.Contains(t, status.Convert(err).Message(), "deadline")
	require.Zero(t, prod.gets.Load())

	require.NoError(t, call(withTimeout(t), cc, getThing), "with a deadline the allowed caller passes")
	require.EqualValues(t, 1, prod.gets.Load())

	hc, err := healthpb.NewHealthClient(cc).Check(context.Background(), &healthpb.HealthCheckRequest{})
	require.NoError(t, err, "health needs no deadline")
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, hc.GetStatus())

	dev := &testSrv{}
	daddr := serve(t, NewServer(ServerOptions{Name: "commerce", Authz: testAuthz, Dev: true}), dev)
	dcc := rawClient(t, daddr, insecure.NewCredentials())
	require.NoError(t, call(metadata.AppendToOutgoingContext(context.Background(), MDCaller, "catalog"), dcc, getThing))
	require.EqualValues(t, 1, dev.gets.Load())

	gcc, err := Dial(context.Background(), daddr, ClientOptions{Caller: "catalog"})
	require.NoError(t, err)
	defer gcc.Close()
	err = call(context.Background(), gcc, getThing)
	require.Equal(t, codes.InvalidArgument, status.Code(err), "the client refuses a call without a deadline")
	require.EqualValues(t, 1, dev.gets.Load(), "nothing was sent")
}

// An unknown caller gets PERMISSION_DENIED in prod mode (identity = the client certificate's SAN, the
// header is ignored); in dev mode it is allowed and logged.
func TestAuthzDenied(t *testing.T) {
	pki := newPKI(t)
	var logs syncBuf
	impl := &testSrv{}
	addr := serve(t, NewServer(ServerOptions{Name: "commerce", Log: slog.New(slog.NewJSONHandler(&logs, nil)),
		Authz: testAuthz, TLS: pki.serverTLS(t, "commerce")}), impl)

	dial := func(caller string) *grpc.ClientConn {
		cc, err := Dial(context.Background(), addr, ClientOptions{Caller: caller, TLS: pki.clientTLS(t, caller, "commerce")})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		return cc
	}
	err := call(withTimeout(t), dial("evil"), getThing)
	require.Equal(t, codes.PermissionDenied, status.Code(err), err)
	require.Zero(t, impl.gets.Load())
	require.Contains(t, logs.String(), "grpc caller refused")

	// a forged header does not help: the certificate says who calls
	evilCert, err := Dial(context.Background(), addr, ClientOptions{Caller: "catalog", TLS: pki.clientTLS(t, "evil", "commerce")})
	require.NoError(t, err)
	defer evilCert.Close()
	require.Equal(t, codes.PermissionDenied, status.Code(call(withTimeout(t), evilCert, getThing)))
	require.Contains(t, logs.String(), "differs from the certificate")

	// the allowed caller passes, and the handler sees caller and actor
	ctx := WithActor(withTimeout(t), "staff-7")
	require.NoError(t, call(ctx, dial("catalog"), setThing))
	seen := impl.seen.Load().(context.Context)
	require.Equal(t, "catalog", Caller(seen))
	require.Equal(t, "staff-7", Actor(seen))

	// a method missing from the allowlist is refused too (default deny)
	strict := &testSrv{}
	saddr := serve(t, NewServer(ServerOptions{Name: "x", Authz: map[string][]string{}, TLS: pki.serverTLS(t, "x")}), strict)
	scc, err := Dial(context.Background(), saddr, ClientOptions{Caller: "catalog", TLS: pki.clientTLS(t, "catalog", "x")})
	require.NoError(t, err)
	defer scc.Close()
	require.Equal(t, codes.PermissionDenied, status.Code(call(withTimeout(t), scc, getThing)))

	// dev: allowed + logged
	var devLogs syncBuf
	dev := &testSrv{}
	daddr := serve(t, NewServer(ServerOptions{Name: "commerce", Log: slog.New(slog.NewJSONHandler(&devLogs, nil)),
		Authz: testAuthz, Dev: true}), dev)
	dcc, err := Dial(context.Background(), daddr, ClientOptions{Caller: "evil"})
	require.NoError(t, err)
	defer dcc.Close()
	require.NoError(t, call(withTimeout(t), dcc, getThing))
	require.EqualValues(t, 1, dev.gets.Load())
	require.Contains(t, devLogs.String(), "dev: allowed")
	require.Contains(t, devLogs.String(), `"caller":"evil"`)
	require.Equal(t, "evil", Caller(dev.seen.Load().(context.Context)), "dev identity is the header")
}

// Outside dev, a server that cannot authenticate callers is refused at startup: no TLS, or TLS that
// does not require and verify a client certificate.
func TestServerRefusesWithoutMTLS(t *testing.T) {
	pki := newPKI(t)
	require.Panics(t, func() { NewServer(ServerOptions{Name: "commerce"}) })
	weak := pki.serverTLS(t, "commerce")
	weak.ClientAuth = tls.VerifyClientCertIfGiven
	require.Panics(t, func() { NewServer(ServerOptions{Name: "commerce", TLS: weak}) })
	require.NotPanics(t, func() { NewServer(ServerOptions{Name: "commerce", TLS: pki.serverTLS(t, "commerce")}) })
	require.NotPanics(t, func() { NewServer(ServerOptions{Name: "commerce", Dev: true}) })
}

// grpc.health.v1 Watch("") follows the readiness function: the current status at once, then each change.
func TestHealthWatchFollowsReadiness(t *testing.T) {
	old := WatchInterval
	WatchInterval = 20 * time.Millisecond
	t.Cleanup(func() { WatchInterval = old })
	var down atomic.Bool
	down.Store(true)
	s := NewServer(ServerOptions{Name: "t", Dev: true})
	require.True(t, SetReadiness(s, func(context.Context) error {
		if down.Load() {
			return errors.New("pg down")
		}
		return nil
	}))
	addr := serve(t, s, &testSrv{})
	cc := rawClient(t, addr, insecure.NewCredentials())
	w, err := healthpb.NewHealthClient(cc).Watch(withTimeout(t), &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	r, err := w.Recv()
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, r.GetStatus())
	down.Store(false)
	r, err = w.Recv()
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, r.GetStatus())
	down.Store(true)
	r, err = w.Recv()
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, r.GetStatus())
}
