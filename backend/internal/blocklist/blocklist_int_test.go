//go:build int

package blocklist

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

func TestChecker(t *testing.T) {
	var purl, rurl string
	var stop func()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	go func() { defer wg.Done(); rurl, stop = testkit.StartRedisStoppable(t) }()
	wg.Wait()
	pool, err := platform.NewPGPool(bg, purl, 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	opt, err := redis.ParseURL(rurl)
	require.NoError(t, err)
	opt.MaxRetries = -1
	opt.DialTimeout = 200 * time.Millisecond
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })

	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	c := New(Options{Redis: rdb, Pool: pool, Now: clock})

	cid := uuid.NewString()
	_, err = pool.Exec(bg, `INSERT INTO customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
	require.NoError(t, err)

	b, err := c.Blocked(bg, cid)
	require.NoError(t, err)
	require.False(t, b)

	// the marker blocks, within the cache window (≤ 1 s)
	require.NoError(t, Mark(bg, rdb, cid))
	b, _ = c.Blocked(bg, cid)
	require.False(t, b, "cached for up to 1 s")
	now = now.Add(time.Second + time.Millisecond)
	b, err = c.Blocked(bg, cid)
	require.NoError(t, err)
	require.True(t, b)

	// unmarked: free again after the cache window
	require.NoError(t, Unmark(bg, rdb, cid))
	now = now.Add(2 * time.Second)
	b, _ = c.Blocked(bg, cid)
	require.False(t, b)

	// Redis down: PG customer.status is the source of truth
	_, err = pool.Exec(bg, `UPDATE customer SET status = 'locked' WHERE id = $1`, cid)
	require.NoError(t, err)
	other := uuid.NewString() // no customer row: not blocked
	stop()
	now = now.Add(2 * time.Second)
	b, err = c.Blocked(bg, cid)
	require.NoError(t, err)
	require.True(t, b, "PG fallback")
	b, err = c.Blocked(bg, other)
	require.NoError(t, err)
	require.False(t, b)

	// a non-UUID id is never blocked and never queried
	b, err = c.Blocked(bg, "not-a-uuid")
	require.NoError(t, err)
	require.False(t, b)
}
