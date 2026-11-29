package grpcx

import (
	"context"
	"testing"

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
