package grpcx

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The fake server answers UNAVAILABLE: a Get* read is attempted 3 times (retry policy), a write once.
func TestRetryOnlyReads(t *testing.T) {
	impl := &testSrv{answer: func(context.Context) error { return status.Error(codes.Unavailable, "down") }}
	addr := serve(t, NewServer(ServerOptions{Name: "commerce", Authz: testAuthz, Dev: true}), impl)

	reads := ReadMethods(testDesc)
	require.Equal(t, []string{testService + "/GetThing"}, reads)
	cc, err := Dial(context.Background(), addr, ClientOptions{Caller: "catalog", RetryReads: reads})
	require.NoError(t, err)
	defer cc.Close()

	err = call(withTimeout(t), cc, getThing)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.EqualValues(t, 3, impl.gets.Load(), "a read is retried: 3 attempts")

	err = call(withTimeout(t), cc, setThing)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.EqualValues(t, 1, impl.sets.Load(), "a write is never retried")

	// another error code is not retried, even on a read
	impl.answer = func(context.Context) error { return Error("NOT_FOUND", nil, 0) }
	require.Equal(t, codes.NotFound, status.Code(call(withTimeout(t), cc, getThing)))
	require.EqualValues(t, 4, impl.gets.Load())

	_, err = Dial(context.Background(), addr, ClientOptions{RetryReads: []string{"NoSlash"}})
	require.Error(t, err)
}

// The server's allowlist refusal is a deployment error (a wrong certificate SAN, a caller missing from
// Allowlist): the client logs it alert=P1 (final review I7: the queue's identity calls degraded silently). A
// business PERMISSION_DENIED (ACCOUNT_BLOCKED …) and any other code are not alerts.
func TestAlertRefused(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	refused := status.Errorf(codes.PermissionDenied, refusedPrefix+"%q may not call %s", "queue-http", "/m")
	require.True(t, alertRefused(refused, "/dticket.identity.v1.CustomerAdminService/ListLockedCustomers", "waiting-room"))
	require.Contains(t, buf.String(), `"alert":"P1"`)
	require.Contains(t, buf.String(), "ListLockedCustomers")
	buf.Reset()
	require.False(t, alertRefused(Error("ACCOUNT_BLOCKED", nil, 0), "/m", "commerce"))
	require.False(t, alertRefused(status.Error(codes.Unavailable, "down"), "/m", "commerce"))
	require.False(t, alertRefused(nil, "/m", "commerce"))
	require.Empty(t, buf.String())
}

// A restarted peer is redialled within seconds: the reconnect backoff is capped at 3 s (gRPC default: 120 s).
func TestClientConnectParams(t *testing.T) {
	b := ClientConnectParams.Backoff
	require.Equal(t, 200*time.Millisecond, b.BaseDelay)
	require.InDelta(t, 1.6, b.Multiplier, 1e-9)
	require.InDelta(t, 0.2, b.Jitter, 1e-9)
	require.Equal(t, 3*time.Second, b.MaxDelay)
	require.Equal(t, 2*time.Second, ClientConnectParams.MinConnectTimeout)
}
