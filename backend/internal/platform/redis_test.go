package platform

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// G6: go-redis re-sends a command whose reply timed out (MaxRetries 3 by default), which re-runs a
// non-idempotent Lua script. A no-retry client fails once instead; dial retries are kept (a refused dial
// never reached Redis, so retrying it is safe) unless the tuning asks otherwise.
func TestNewRedisNoRetry(t *testing.T) {
	rdb, err := NewRedisNoRetry("redis://127.0.0.1:6379/0", RedisTuning{ReadTimeout: 2 * time.Second})
	require.NoError(t, err)
	defer rdb.Close()
	o := rdb.Options()
	require.Equal(t, 0, o.MaxRetries, "-1 is stored as 0: no command retry")
	require.Equal(t, 2*time.Second, o.ReadTimeout)
	require.Equal(t, 2*time.Second, o.WriteTimeout)
	require.Equal(t, 5, o.DialerRetries, "go-redis default dial retries kept")

	rdb2, err := NewRedisNoRetry("redis://127.0.0.1:6379/0", RedisTuning{
		ReadTimeout: 300 * time.Millisecond, DialTimeout: 200 * time.Millisecond, DialerRetries: 1,
	})
	require.NoError(t, err)
	defer rdb2.Close()
	o = rdb2.Options()
	require.Equal(t, 0, o.MaxRetries)
	require.Equal(t, 1, o.DialerRetries)
	require.Equal(t, 200*time.Millisecond, o.DialTimeout)
	require.Equal(t, 300*time.Millisecond, o.ReadTimeout)

	_, err = NewRedisNoRetry("nope://", RedisTuning{})
	require.Error(t, err)
}

func TestNewRedisKeepsDefaults(t *testing.T) {
	rdb, err := NewRedis("redis://127.0.0.1:6379/0")
	require.NoError(t, err)
	defer rdb.Close()
	require.Equal(t, 3, rdb.Options().MaxRetries)
}
