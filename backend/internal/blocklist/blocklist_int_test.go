//go:build int

package blocklist

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

// customerTable is identity's own source (identity.LockedCustomers, which imports this package) for these
// tests: identity.customer on StartPG's database.
type customerTable struct{ pool *pgxpool.Pool }

func (s customerTable) Locked(ctx context.Context) (map[string]struct{}, error) {
	return CollectIDs(ctx, s.pool, `SELECT id::text FROM identity.customer WHERE status = 'locked'`)
}

func (s customerTable) IsLocked(ctx context.Context, cid string) (bool, error) {
	return OneStatus(ctx, s.pool, `SELECT status = 'locked' FROM identity.customer WHERE id = $1`, cid)
}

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
	c := New(Options{Redis: rdb, Source: customerTable{pool}, Now: clock}) // identity.customer

	cid := uuid.NewString()
	_, err = pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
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

	// Redis down: the source (identity.customer.status, customerTable) answers for the customer
	_, err = pool.Exec(bg, `UPDATE identity.customer SET status = 'locked' WHERE id = $1`, cid)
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

// Round 5 / I5: PG is the source of truth. A marker lost with Redis data (FLUSHALL, failover, restart
// without AOF) must not unblock anyone: each process refreshes the locked set from PG (≤ 2 s) and a cid in
// it is blocked whatever Redis says.
func TestCheckerSurvivesRedisLoss(t *testing.T) {
	var purl, rurl string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	go func() { defer wg.Done(); rurl = testkit.StartRedis(t) }()
	wg.Wait()
	pool, err := platform.NewPGPool(bg, purl, 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	opt, err := redis.ParseURL(rurl)
	require.NoError(t, err)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	now := time.Unix(1_800_000_000, 0)
	c := New(Options{Redis: rdb, Source: customerTable{pool}, Now: func() time.Time { return now }})

	cid := uuid.NewString()
	_, err = pool.Exec(bg, `INSERT INTO identity.customer (id, email, status) VALUES ($1, $2, 'locked')`, cid, cid+"@x.vn")
	require.NoError(t, err)
	require.NoError(t, Mark(bg, rdb, cid))
	require.NoError(t, rdb.FlushAll(bg).Err()) // the marker is gone, without any Redis error

	require.NoError(t, c.Refresh(bg))
	b, err := c.Blocked(bg, cid)
	require.NoError(t, err)
	require.True(t, b, "PG says locked")

	// unlocked in PG (unblock): free again after the next refresh and the cache window
	_, err = pool.Exec(bg, `UPDATE identity.customer SET status = 'active' WHERE id = $1`, cid)
	require.NoError(t, err)
	require.NoError(t, c.Refresh(bg))
	now = now.Add(2 * time.Second)
	b, _ = c.Blocked(bg, cid)
	require.False(t, b)

	// Run refreshes on its own, every RefreshEvery (≤ 2 s)
	require.LessOrEqual(t, RefreshEvery, 2*time.Second)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	real := New(Options{Redis: rdb, Source: customerTable{pool}})
	go real.Run(ctx)
	_, err = pool.Exec(bg, `UPDATE identity.customer SET status = 'locked' WHERE id = $1`, cid)
	require.NoError(t, err)
	require.Eventually(t, func() bool { b, _ := real.Blocked(bg, cid); return b }, 5*time.Second, 100*time.Millisecond)
}
