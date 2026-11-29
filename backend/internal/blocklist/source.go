package blocklist

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
)

// LockedSource is where a Checker reloads the set of locked customers from (Run, every RefreshEvery; plan
// services-split Task 8, cross-module row #13). Each process reads the copy it owns:
//   - identity: TableSource, its own customer table;
//   - commerce (the api): ProjectionSource, commerce.customer_proj (fed by identity.customer.state);
//   - waiting-room (the queue): GRPCSource, identity's CustomerAdminService.ListLockedCustomers.
//
// An error keeps the previous set (Checker.Refresh).
type LockedSource interface {
	Locked(ctx context.Context) (map[string]struct{}, error)
}

// StatusSource is a LockedSource that can also answer for one customer: the Checker's read when Redis
// cannot answer (TableSource, ProjectionSource). Without it the Checker answers from the last locked set.
type StatusSource interface {
	LockedSource
	IsLocked(ctx context.Context, customerID string) (bool, error)
}

// TableSource reads identity.customer (status = 'locked'): identity's own table, on any pool that may read
// it (svc_identity, or the owner role in tests and tools).
type TableSource struct{ Pool *pgxpool.Pool }

func (s TableSource) Locked(ctx context.Context) (map[string]struct{}, error) {
	return collectIDs(ctx, s.Pool, `SELECT id::text FROM identity.customer WHERE status = 'locked'`)
}

func (s TableSource) IsLocked(ctx context.Context, cid string) (bool, error) {
	return oneStatus(ctx, s.Pool, `SELECT status = 'locked' FROM identity.customer WHERE id = $1`, cid)
}

// ProjectionSource reads commerce.customer_proj (status = 'locked'): commerce's copy of identity's customer
// state, applied within relay lag of the block (the Redis marker covers that lag).
type ProjectionSource struct{ Pool *pgxpool.Pool }

func (s ProjectionSource) Locked(ctx context.Context) (map[string]struct{}, error) {
	return collectIDs(ctx, s.Pool, `SELECT customer_id::text FROM commerce.customer_proj WHERE status = 'locked'`)
}

func (s ProjectionSource) IsLocked(ctx context.Context, cid string) (bool, error) {
	return oneStatus(ctx, s.Pool, `SELECT status = 'locked' FROM commerce.customer_proj WHERE customer_id = $1`, cid)
}

// GRPCPageSize is the page of GRPCSource (the RPC's maximum).
const GRPCPageSize = 5000

// GRPCTimeout bounds one ListLockedCustomers page (plan "gRPC rules": 1 s).
const GRPCTimeout = time.Second

// GRPCSource pages through identity's CustomerAdminService.ListLockedCustomers (1 s per page, retried on
// UNAVAILABLE by the client's service config). A failed page fails the whole refresh: the Checker keeps
// the last complete set, never a partial one.
type GRPCSource struct {
	Client   identityv1.CustomerAdminServiceClient
	PageSize int32
}

func (s GRPCSource) Locked(ctx context.Context) (map[string]struct{}, error) {
	size := s.PageSize
	if size <= 0 || size > GRPCPageSize {
		size = GRPCPageSize
	}
	set := map[string]struct{}{}
	token := ""
	for page := 0; ; page++ {
		if page > 10_000 {
			return nil, errors.New("blocklist: ListLockedCustomers did not end")
		}
		pctx, cancel := context.WithTimeout(ctx, GRPCTimeout)
		res, err := s.Client.ListLockedCustomers(pctx, &identityv1.ListLockedCustomersRequest{PageToken: token, PageSize: size})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("ListLockedCustomers: %w", err)
		}
		for _, id := range res.GetCustomerIds() {
			set[id] = struct{}{}
		}
		if token = res.GetNextPageToken(); token == "" {
			return set, nil
		}
	}
}

func collectIDs(ctx context.Context, pool *pgxpool.Pool, sql string) (map[string]struct{}, error) {
	rows, err := pool.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, nil
}

func oneStatus(ctx context.Context, pool *pgxpool.Pool, sql, cid string) (bool, error) {
	var locked bool
	err := pool.QueryRow(ctx, sql, cid).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return locked, err
}
