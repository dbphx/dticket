package blocklist

import (
	"context"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
)

// fakeIdentity serves ListLockedCustomers from a sorted id list, page by page; failAfter > 0 makes every page
// after the first failAfter of a refresh answer UNAVAILABLE (identity going down mid-refresh); down fails all.
type fakeIdentity struct {
	identityv1.UnimplementedCustomerAdminServiceServer
	mu        sync.Mutex
	ids       []string
	down      atomic.Bool
	failAfter atomic.Int32
	pages     atomic.Int32
}

func (f *fakeIdentity) ListLockedCustomers(_ context.Context, req *identityv1.ListLockedCustomersRequest) (*identityv1.ListLockedCustomersResponse, error) {
	n := f.pages.Add(1)
	if f.down.Load() || (f.failAfter.Load() > 0 && n > f.failAfter.Load()) {
		return nil, status.Error(codes.Unavailable, "identity down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var page []string
	for _, id := range f.ids {
		if id > req.GetPageToken() && len(page) < int(req.GetPageSize()) {
			page = append(page, id)
		}
	}
	next := ""
	if len(page) == int(req.GetPageSize()) {
		next = page[len(page)-1]
	}
	return &identityv1.ListLockedCustomersResponse{CustomerIds: page, NextPageToken: next}, nil
}

func (f *fakeIdentity) set(ids ...string) {
	f.mu.Lock()
	f.ids = append([]string(nil), ids...)
	sort.Strings(f.ids)
	f.mu.Unlock()
}

// The waiting room's locked set comes from identity over gRPC (ListLockedCustomers, paged). When identity
// cannot answer, whether at the first page or in the middle of a refresh, the Checker keeps the last complete
// set: a blocked customer stays blocked (never a partial or empty set), even with Redis down (no marker).
func TestGRPCSourceKeepsLastSetOnError(t *testing.T) {
	fake := &fakeIdentity{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	identityv1.RegisterCustomerAdminServiceServer(gs, fake)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })

	// Redis is down for the whole test (no marker can help): the locked set alone decides
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })

	const a, b, c, d, e = "0190a1b2-0000-7000-8000-00000000000a", "0190a1b2-0000-7000-8000-00000000000b",
		"0190a1b2-0000-7000-8000-00000000000c", "0190a1b2-0000-7000-8000-00000000000d", "0190a1b2-0000-7000-8000-00000000000e"
	fake.set(a, b, c, d, e)
	chk := New(Options{Redis: rdb, Source: GRPCSource{Client: identityv1.NewCustomerAdminServiceClient(cc), PageSize: 2}})
	ctx := context.Background()
	require.NoError(t, chk.Refresh(ctx))
	require.EqualValues(t, 3, fake.pages.Load(), "five ids in pages of two")
	for _, id := range []string{a, c, e} {
		blocked, err := chk.Blocked(ctx, id)
		require.NoError(t, err)
		require.True(t, blocked, id)
	}

	// identity fails mid-refresh (page 2 of 3, after the unblock of a): the whole refresh fails, the last
	// complete set stays
	fake.set(b, c, d, e)
	fake.pages.Store(0)
	fake.failAfter.Store(1)
	require.Error(t, chk.Refresh(ctx))
	blocked, err := chk.Blocked(ctx, e)
	require.NoError(t, err)
	require.True(t, blocked, "an id of a page that failed is still blocked")

	// identity down entirely: the last set still holds
	fake.failAfter.Store(0)
	fake.down.Store(true)
	require.Error(t, chk.Refresh(ctx))
	for _, id := range []string{a, b, e} {
		blocked, err := chk.Blocked(ctx, id)
		require.NoError(t, err)
		require.True(t, blocked, id)
	}
	// Redis cannot answer and GRPCSource has no per-customer read: the last set answers, both ways
	blocked, err = chk.Blocked(ctx, d)
	require.NoError(t, err)
	require.True(t, blocked)
	blocked, err = chk.Blocked(ctx, "0190a1b2-0000-7000-8000-0000000000ff")
	require.NoError(t, err)
	require.False(t, blocked, "not in the last set")

	// identity back: the next refresh applies the unblock of a
	fake.down.Store(false)
	require.NoError(t, chk.Refresh(ctx))
	blocked, _ = chk.Blocked(ctx, a)
	require.False(t, blocked, "unblocked once identity answers")
}
