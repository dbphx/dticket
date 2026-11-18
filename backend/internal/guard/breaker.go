package guard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

// Breaker (M2) is shared by the guard's Redis callers: >= threshold failures within window open it for
// openFor; while open, Redis counts as down (in-process fallbacks). B1: only connection-class failures
// (classify → down) may be recorded; a timeout is "slow" and never reaches the breaker.
type Breaker struct {
	now       func() time.Time
	threshold int
	window    time.Duration
	openFor   time.Duration

	mu          sync.Mutex
	fails       int
	firstFailAt time.Time
	openUntil   time.Time
}

// NewBreaker: 5 failures within 2 s open it for 5 s (TS RedisBreaker defaults). nil now = time.Now.
func NewBreaker(now func() time.Time) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{now: now, threshold: 5, window: 2 * time.Second, openFor: 5 * time.Second}
}

func (b *Breaker) IsOpen() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now().Before(b.openUntil)
}

func (b *Breaker) Success() {
	b.mu.Lock()
	b.fails = 0
	b.mu.Unlock()
}

// Failure records one connection-class failure. Callers never pass a timeout here (B1).
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.fails == 0 || now.Sub(b.firstFailAt) > b.window {
		b.fails = 0
		b.firstFailAt = now
	}
	b.fails++
	if b.fails >= b.threshold {
		b.openUntil = now.Add(b.openFor)
		b.fails = 0
	}
}

// ---------- Redis error classification ----------

var replyDown = regexp.MustCompile(`^(READONLY|LOADING|MASTERDOWN)\b`)

// classify sorts a Redis error (go-redis, or withTimeout's TimeoutError):
//   - down: the connection (or the node) cannot serve: refused / reset / broken pipe / unreachable,
//     a failed dial, EOF on the socket, a closed client or pool, READONLY / LOADING / MASTERDOWN;
//   - slow: the call timed out on a connected client (os.ErrDeadlineExceeded, net.Error.Timeout(),
//     context deadline, waiting for a pooled connection). The abandoned call may still commit in Redis;
//   - neither: any other error (script error, cancelled request...): not proof that Redis is down.
//
// Only down errors may feed the Breaker or move a caller to an in-process / PG fallback (B1).
func classify(err error) (down, slow bool) {
	if err == nil {
		return false, false
	}
	// a dial that fails (even by timing out) means no connection at all
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true, false
	}
	// before the generic timeout test: syscall.ETIMEDOUT reports Timeout() but is a dead TCP connection
	for _, target := range []error{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE, syscall.EHOSTUNREACH,
		syscall.ENETUNREACH, syscall.ECONNABORTED, syscall.ETIMEDOUT} {
		if errors.Is(err, target) {
			return true, false
		}
	}
	var ne net.Error
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, redis.ErrPoolTimeout) || errors.Is(err, redis.ErrPoolExhausted) ||
		(errors.As(err, &ne) && ne.Timeout()) {
		return false, true
	}
	for _, target := range []error{io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, redis.ErrClosed} {
		if errors.Is(err, target) {
			return true, false
		}
	}
	var dns *net.DNSError
	if op != nil || errors.As(err, &dns) {
		return true, false
	}
	return replyDown.MatchString(err.Error()), false
}

// TimeoutError: withTimeout gave up waiting. The call itself may still complete (and commit) in Redis.
type TimeoutError struct {
	What string
	D    time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s: timed out after %d ms", e.What, e.D.Milliseconds())
}
func (e *TimeoutError) Timeout() bool   { return true }
func (e *TimeoutError) Temporary() bool { return true }
func (e *TimeoutError) Unwrap() error   { return os.ErrDeadlineExceeded }

// withTimeout runs fn and stops waiting after d (TS withTimeout): a hung Redis call never stalls the
// request. fn runs on a context that ignores the request's cancellation, so an abandoned call completes
// in the background (bounded by the client's own read timeout) instead of poisoning its connection.
func withTimeout[T any](ctx context.Context, d time.Duration, what string, fn func(context.Context) (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	inner := context.WithoutCancel(ctx)
	go func() {
		v, err := fn(inner)
		ch <- result{v, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	var zero T
	select {
	case r := <-ch:
		return r.v, r.err
	case <-t.C:
		return zero, &TimeoutError{What: what, D: d}
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
