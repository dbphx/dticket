//go:build int

package identity_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/identity/identitytest"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// CustomerAdminService.BlockCustomer over gRPC (caller waiting-room, the queue's admin block): in one identity
// transaction the customer is locked, its live sessions are revoked (no refresh), one identity.customer.state
// (status locked, version +1) is written after the row lock and identity's own CUSTOMER_BLOCK audit row names
// the staff actor; after the commit the blocklist marker id:blocked:{cid} is set. A second block is
// idempotent (previous status locked); UnblockCustomer restores the status from identity's audit, clears the
// marker and emits active; the revoked sessions stay revoked. Unknown and deleted customers are NOT_FOUND.
func TestBlockCustomerSetsMarkerRevokesSessionsEmitsState(t *testing.T) {
	e := startStateEnv(t)
	cc := identitytest.Start(t, e.purl, e.rdb, "waiting-room")
	c := identityv1.NewCustomerAdminServiceClient(cc)
	staff := uuid.NewString()

	_, cid := e.login(t, "+84912000101")
	_, _ = e.login(t, "+84912000101") // two live sessions
	var live int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM session WHERE subject_id = $1 AND revoked_at IS NULL`, cid).Scan(&live))
	require.Equal(t, 2, live)
	v0 := e.version(t, cid)
	n0 := len(e.states(t, cid))

	bctx, cancel := grpcxCtx(staff)
	defer cancel()
	res, err := c.BlockCustomer(bctx, &identityv1.BlockCustomerRequest{CustomerId: cid, Reason: "bot", Actor: &commonv1.Actor{StaffId: staff}})
	require.NoError(t, err)
	require.Equal(t, "active", res.GetPreviousStatus())

	var st string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&st))
	require.Equal(t, "locked", st)
	n, err := e.rdb.Exists(ctx, blocklist.Key(cid)).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "the blocklist marker")
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM session WHERE subject_id = $1 AND revoked_at IS NULL`, cid).Scan(&live))
	require.Zero(t, live, "every live session revoked")
	var reason string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT DISTINCT revoke_reason FROM session WHERE subject_id = $1`, cid).Scan(&reason))
	require.Equal(t, "admin", reason)
	states := e.states(t, cid)
	require.Len(t, states, n0+1, "one state event")
	require.Equal(t, "locked", states[len(states)-1].GetStatus())
	require.Equal(t, v0+1, states[len(states)-1].GetVersion())
	require.Equal(t, v0+1, e.version(t, cid))
	var actor, prev string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT actor::text, details->>'previousStatus' FROM audit_log
	  WHERE action = 'CUSTOMER_BLOCK' AND target = $1`, cid).Scan(&actor, &prev))
	require.Equal(t, []string{staff, "active"}, []string{actor, prev}, "identity's own audit")

	// idempotent
	res, err = c.BlockCustomer(bctx, &identityv1.BlockCustomerRequest{CustomerId: cid, Reason: "again"})
	require.NoError(t, err)
	require.Equal(t, "locked", res.GetPreviousStatus())

	// unblock: the status before the first block, marker gone, state active; sessions stay revoked
	ur, err := c.UnblockCustomer(bctx, &identityv1.UnblockCustomerRequest{CustomerId: cid, Reason: "human"})
	require.NoError(t, err)
	require.Equal(t, "active", ur.GetStatus())
	n, err = e.rdb.Exists(ctx, blocklist.Key(cid)).Result()
	require.NoError(t, err)
	require.Zero(t, n, "marker cleared")
	states = e.states(t, cid)
	require.Equal(t, "active", states[len(states)-1].GetStatus())
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM session WHERE subject_id = $1 AND revoked_at IS NULL`, cid).Scan(&live))
	require.Zero(t, live)

	// unknown and deleted customers: NOT_FOUND (HTTP 404), nothing written
	_, err = c.BlockCustomer(bctx, &identityv1.BlockCustomerRequest{CustomerId: uuid.NewString()})
	require.Equal(t, codes.NotFound, status.Code(err))
	gone := uuid.NewString()
	_, err = e.pool.Exec(ctx, `INSERT INTO customer (id, status) VALUES ($1, 'deleted')`, gone)
	require.NoError(t, err)
	_, err = c.BlockCustomer(bctx, &identityv1.BlockCustomerRequest{CustomerId: gone})
	require.Equal(t, codes.NotFound, status.Code(err))
	st2, _, _, _, _ := grpcx.HTTPError(err)
	require.Equal(t, 404, st2)
	require.Empty(t, e.states(t, gone))
}

// N replicas (GO-API-116): a block's marker write runs after its commit, so an unblock committed and finished
// (marker cleared) on another replica before it must not leave the marker of a customer who is active again
// (id:blocked:{cid} has no TTL: the customer would be refused until the next unblock). beforeSet runs the whole
// unblock between the block's commit and its marker write.
func TestBlockMarkerDoesNotOutliveAConcurrentUnblock(t *testing.T) {
	e := startStateEnv(t)
	_, cid := e.login(t, "+84912000131")
	other := &identity.Admin{Pool: e.pool, Redis: e.rdb}
	ran := false
	slow := &identity.Admin{Pool: e.pool, Redis: beforeSet{Cmdable: e.rdb, fn: func() {
		if ran {
			return
		}
		ran = true
		st, err := other.Unblock(ctx, cid, "", "appeal accepted", "")
		require.NoError(t, err)
		require.Equal(t, "active", st)
	}}}
	prev, err := slow.Block(ctx, cid, "fraud", "")
	require.NoError(t, err)
	require.Equal(t, "active", prev)
	require.True(t, ran, "the unblock ran between the block's commit and its marker")

	var st string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&st))
	require.Equal(t, "active", st, "the unblock committed last")
	n, err := e.rdb.Exists(ctx, blocklist.Key(cid)).Result()
	require.NoError(t, err)
	require.Zero(t, n, "no marker on an active customer")

	// a plain block still leaves its marker
	_, err = other.Block(ctx, cid, "fraud", "")
	require.NoError(t, err)
	n, err = e.rdb.Exists(ctx, blocklist.Key(cid)).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

// beforeSet runs fn before every SET (the blocklist marker write).
type beforeSet struct {
	redis.Cmdable
	fn func()
}

func (b beforeSet) Set(ctx context.Context, key string, value any, exp time.Duration) *redis.StatusCmd {
	b.fn()
	return b.Cmdable.Set(ctx, key, value, exp)
}

// ListLockedCustomers pages through the locked customers by id: every locked one exactly once, in id order,
// no other status, next_page_token "" on the last page; a page size above the maximum is capped, a bad token
// is BAD_REQUEST.
func TestListLockedCustomersPaged(t *testing.T) {
	e := startStateEnv(t)
	c := identityv1.NewCustomerAdminServiceClient(identitytest.Start(t, e.purl, nil, "waiting-room"))
	var locked []string
	for i := range 10 {
		id := uuid.NewString()
		st := "locked"
		if i%3 == 0 {
			st = []string{"active", "deletion_pending", "deleted", "active"}[i/3]
		} else {
			locked = append(locked, id)
		}
		_, err := e.pool.Exec(ctx, `INSERT INTO customer (id, phone, status) VALUES ($1, $2, $3)`, id, "+849"+id[:8], st)
		require.NoError(t, err)
	}
	sort.Strings(locked)
	require.Len(t, locked, 6)

	cctx, cancel := grpcxCtx("")
	defer cancel()
	var got []string
	var sizes []int
	token := ""
	for page := 0; page < 10; page++ {
		res, err := c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageToken: token, PageSize: 4})
		require.NoError(t, err)
		got = append(got, res.GetCustomerIds()...)
		sizes = append(sizes, len(res.GetCustomerIds()))
		if token = res.GetNextPageToken(); token == "" {
			break
		}
	}
	require.Equal(t, locked, got, "every locked customer once, by id")
	require.Equal(t, []int{4, 2}, sizes)

	// an exact multiple of the page: the last full page names a token, the next one is empty
	res, err := c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageSize: 3})
	require.NoError(t, err)
	require.Equal(t, locked[:3], res.GetCustomerIds())
	res, err = c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageSize: 3, PageToken: res.GetNextPageToken()})
	require.NoError(t, err)
	require.Equal(t, locked[3:], res.GetCustomerIds())
	res, err = c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageSize: 3, PageToken: res.GetNextPageToken()})
	require.NoError(t, err)
	require.Empty(t, res.GetCustomerIds())
	require.Empty(t, res.GetNextPageToken())

	// default / capped page size: all in one page
	res, err = c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageSize: 1_000_000})
	require.NoError(t, err)
	require.Equal(t, locked, res.GetCustomerIds())
	require.Empty(t, res.GetNextPageToken())

	_, err = c.ListLockedCustomers(cctx, &identityv1.ListLockedCustomersRequest{PageToken: "not-an-id"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// grpcxCtx is a call context with a deadline (the server refuses none outside dev) and the staff actor.
func grpcxCtx(staff string) (context.Context, context.CancelFunc) {
	c := context.Background()
	if staff != "" {
		c = grpcx.WithActor(c, staff)
	}
	return context.WithTimeout(c, 6*time.Second)
}
