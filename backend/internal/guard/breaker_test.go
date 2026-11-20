package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock           { return &fakeClock{t: time.Now()} }
func (c *fakeClock) Now() time.Time      { return c.t }
func (c *fakeClock) Add(d time.Duration) { c.t = c.t.Add(d) }
func (c *fakeClock) AddMs(ms int64)      { c.Add(time.Duration(ms) * time.Millisecond) }

func TestBreaker(t *testing.T) {
	t.Run("5 failures within 2 s open it for 5 s", func(t *testing.T) {
		c := newFakeClock()
		b := NewBreaker(c.Now)
		for i := 0; i < 4; i++ {
			b.Failure()
			c.AddMs(100)
		}
		require.False(t, b.IsOpen())
		b.Failure()
		require.True(t, b.IsOpen())
		c.AddMs(4_999)
		require.True(t, b.IsOpen())
		c.AddMs(1)
		require.False(t, b.IsOpen())
	})
	t.Run("failures spread over more than 2 s do not open it", func(t *testing.T) {
		c := newFakeClock()
		b := NewBreaker(c.Now)
		for i := 0; i < 10; i++ {
			b.Failure()
			c.AddMs(600)
		}
		require.False(t, b.IsOpen())
	})
	t.Run("a success resets the count", func(t *testing.T) {
		c := newFakeClock()
		b := NewBreaker(c.Now)
		for i := 0; i < 4; i++ {
			b.Failure()
		}
		b.Success()
		b.Failure()
		require.False(t, b.IsOpen())
	})
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassify(t *testing.T) {
	op := func(o string, err error) error { return &net.OpError{Op: o, Net: "tcp", Err: err} }
	cases := []struct {
		name       string
		err        error
		down, slow bool
	}{
		{"nil", nil, false, false},
		{"dial refused", op("dial", &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}), true, false},
		{"dial timeout is no connection", op("dial", timeoutErr{}), true, false},
		{"ECONNREFUSED", fmt.Errorf("x: %w", syscall.ECONNREFUSED), true, false},
		{"read ECONNRESET", op("read", &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}), true, false},
		{"write EPIPE", op("write", syscall.EPIPE), true, false},
		{"ETIMEDOUT (dead TCP)", op("read", syscall.ETIMEDOUT), true, false},
		{"EOF", io.EOF, true, false},
		{"net.ErrClosed", fmt.Errorf("use: %w", net.ErrClosed), true, false},
		{"client closed", redis.ErrClosed, true, false},
		{"other net.OpError", op("read", errors.New("boom")), true, false},
		{"DNS", &net.DNSError{Err: "no such host", Name: "redis"}, true, false},
		{"READONLY", errors.New("READONLY You can't write against a read only replica."), true, false},
		{"LOADING", errors.New("LOADING Redis is loading the dataset in memory"), true, false},
		{"MASTERDOWN", errors.New("MASTERDOWN Link with MASTER is down"), true, false},
		{"guard timeout", &TimeoutError{What: "x", D: time.Millisecond}, false, true},
		{"read i/o timeout", op("read", os.ErrDeadlineExceeded), false, true},
		{"bare deadline", os.ErrDeadlineExceeded, false, true},
		{"net.Error timeout", timeoutErr{}, false, true},
		{"context deadline", context.DeadlineExceeded, false, true},
		{"pool timeout", redis.ErrPoolTimeout, false, true},
		{"script error", errors.New("ERR Error running script"), false, false},
		// B1 (CH-13): Redis alive but refusing writes is not "down" (no in-process fallback); callers fail
		// closed (503) on anything that is not down
		{"OOM", errors.New("OOM command not allowed when used memory > 'maxmemory'."), false, false},
		{"EXECABORT", errors.New("EXECABORT Transaction discarded because of previous errors."), false, false},
		{"cancelled", context.Canceled, false, false},
		{"redis nil", redis.Nil, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			down, slow := classify(c.err)
			require.Equal(t, c.down, down, "down")
			require.Equal(t, c.slow, slow, "slow")
		})
	}
}

func TestWithTimeout(t *testing.T) {
	ctx := context.Background()
	v, err := withTimeout(ctx, time.Second, "fast", func(context.Context) (int, error) { return 7, nil })
	require.NoError(t, err)
	require.Equal(t, 7, v)

	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	_, err = withTimeout(ctx, 30*time.Millisecond, "hung", func(context.Context) (int, error) { <-release; return 0, nil })
	require.Less(t, time.Since(start), 500*time.Millisecond)
	var te *TimeoutError
	require.ErrorAs(t, err, &te)
	_, slow := classify(err)
	require.True(t, slow)

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = withTimeout(cctx, time.Second, "cancelled", func(c context.Context) (int, error) {
		require.NoError(t, c.Err()) // the call itself is not cancelled
		<-release
		return 0, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestTuneRedisOptions(t *testing.T) {
	o := &redis.Options{}
	TuneRedisOptions(o, 250*time.Millisecond)
	require.Equal(t, -1, o.MaxRetries)
	require.Equal(t, 1, o.DialerRetries)
	require.Equal(t, 200*time.Millisecond, o.DialTimeout)
	o = &redis.Options{DialTimeout: 50 * time.Millisecond}
	TuneRedisOptions(o, 250*time.Millisecond)
	require.Equal(t, 50*time.Millisecond, o.DialTimeout)
}
