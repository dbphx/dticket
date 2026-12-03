package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// I4 / M1: identity's own Redis client: short timeouts, no command retry (its scripts are not idempotent:
// failScript INCR, hitScript), one dial attempt, so a Redis outage surfaces fast as a 503.
func TestIdentityRedisClient(t *testing.T) {
	rdb, err := newIdentityRedis("redis://127.0.0.1:6379/0", "")
	require.NoError(t, err)
	defer rdb.Close()
	o := rdb.Options()
	require.Equal(t, 0, o.MaxRetries, "no command retry")
	require.Equal(t, 1, o.DialerRetries)
	require.LessOrEqual(t, o.ReadTimeout, time.Second)
	require.Greater(t, o.ReadTimeout, time.Duration(0))
	require.LessOrEqual(t, o.DialTimeout, 500*time.Millisecond)
}
