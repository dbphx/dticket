package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/config"
)

// Same precedence as the TS dev scripts (node --env-file-if-exists=.env.example … .env … .env.local):
// the process env wins, then .env.local, then .env, then .env.example.
func TestLoadEnvFilesPrecedence(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0o600))
	}
	write(".env.example", "Q_T_A=example\nQ_T_B=example\nQ_T_C=example\nQ_T_P=example\n")
	write(".env", "Q_T_B=dotenv\nQ_T_C=dotenv\n")
	write(".env.local", "Q_T_C=local\n")
	for _, k := range []string{"Q_T_A", "Q_T_B", "Q_T_C"} {
		require.NoError(t, os.Unsetenv(k))
		t.Cleanup(func() { _ = os.Unsetenv(k) })
	}
	t.Setenv("Q_T_P", "process")

	require.NoError(t, loadEnvFiles(root))
	require.Equal(t, "example", os.Getenv("Q_T_A"))
	require.Equal(t, "dotenv", os.Getenv("Q_T_B"))
	require.Equal(t, "local", os.Getenv("Q_T_C"))
	require.Equal(t, "process", os.Getenv("Q_T_P"))
}

func TestLoadEnvFilesFindsRootFromCwd(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".env.example"), []byte("Q_T_ROOT=found\n"), 0o600))
	sub := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	t.Chdir(sub)
	require.NoError(t, os.Unsetenv("Q_T_ROOT"))
	t.Cleanup(func() { _ = os.Unsetenv("Q_T_ROOT") })
	require.NoError(t, loadEnvFiles(""))
	require.Equal(t, "found", os.Getenv("Q_T_ROOT"))
}

// hangingServer is an http.Server whose Shutdown never drains (a stuck long request): it returns only when
// its ctx is done.
type hangingServer struct{}

func (hangingServer) Shutdown(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

func TestShutdownHTTP_DrainHasASubBudgetAndCloseGetsTheRest(t *testing.T) {
	const drain, total = 200 * time.Millisecond, 600 * time.Millisecond
	var closeErrAtStart error
	var closeLeft time.Duration
	start := time.Now()
	err := shutdownHTTP(context.Background(), hangingServer{}, func(ctx context.Context) error {
		closeErrAtStart = ctx.Err()
		dl, ok := ctx.Deadline()
		require.True(t, ok)
		closeLeft = time.Until(dl)
		return nil
	}, drain, total)
	took := time.Since(start)
	require.Error(t, err, "the drain did not finish: shutdown reports it")
	require.NoError(t, closeErrAtStart, "Close (final TicketWriter flush) gets a live ctx even when the drain timed out")
	require.InDelta(t, float64(total-drain), float64(closeLeft), float64(100*time.Millisecond))
	require.Less(t, took, total)
}

func TestShutdownHTTP_CleanDrain(t *testing.T) {
	called := false
	err := shutdownHTTP(context.Background(), &http.Server{}, func(ctx context.Context) error {
		called = true
		require.NoError(t, ctx.Err())
		return nil
	}, time.Second, 2*time.Second)
	require.NoError(t, err)
	require.True(t, called)
	require.Equal(t, 10*time.Second, HTTPDrainTimeout)
	require.Less(t, HTTPDrainTimeout, ShutdownTimeout)
}

// G6 / I2: both roles (http: join/leave/redeem Lua; controller: advance.lua) get a client that never
// re-sends a command, so a Lua script whose reply timed out is not run twice; one dial attempt, bounded like a
// reply (GO-API-128).
func TestQueueRedisNoRetryForBothRoles(t *testing.T) {
	for _, role := range []string{"http", "controller"} {
		rdb, err := newQueueRedis(config.Config{Role: role, RedisURL: "redis://127.0.0.1:6379/0"})
		require.NoError(t, err, role)
		o := rdb.Options()
		require.Equal(t, 0, o.MaxRetries, "%s: no command retry", role)
		require.Equal(t, QueueRedisReadTimeout, o.ReadTimeout, role)
		require.Equal(t, 1, o.DialerRetries, "%s: one dial attempt", role)
		require.Equal(t, QueueRedisReadTimeout, o.DialTimeout, role)
		_ = rdb.Close()
	}
}

// GO-API-128 (chaos CH-03): a frozen Redis (docker pause, a black-holed primary) still completes the TCP
// handshake in the kernel and then never sends a byte. Every command of either role must fail within about one
// read timeout, over TLS too: there the dial itself hangs in the TLS handshake, and go-redis's defaults (5 s
// dial timeout × 5 dial attempts) made each command, and so /wr/v1/status, hang for 25 s.
func TestQueueRedisFrozenServerFailsWithinReadTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	var held []net.Conn
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()
	go func() {
		for {
			c, err := ln.Accept() // accepted, never read, never answered
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()
	for _, scheme := range []string{"rediss", "redis"} {
		t.Run(scheme, func(t *testing.T) {
			rdb, err := newQueueRedis(config.Config{Role: "http", RedisURL: scheme + "://" + ln.Addr().String() + "/0"})
			require.NoError(t, err)
			defer rdb.Close()
			start := time.Now()
			err = rdb.Get(context.Background(), "k").Err()
			took := time.Since(start)
			require.Error(t, err)
			t.Logf("failed after %s: %v", took.Round(10*time.Millisecond), err)
			require.Less(t, took, QueueRedisReadTimeout+time.Second, "a frozen Redis fails one command in about one read timeout")
		})
	}
}
