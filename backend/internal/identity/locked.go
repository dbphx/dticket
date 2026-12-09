package identity

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/blocklist"
)

// LockedCustomers is identity's blocklist source (blocklist.StatusSource): its own customer table (status =
// 'locked'; schema-qualified, so any pool on identity's database reads it). Commerce reads its copy
// (blocklist.ProjectionSource on customer_proj), the queue identity's gRPC (blocklist.GRPCSource).
type LockedCustomers struct{ Pool *pgxpool.Pool }

var _ blocklist.StatusSource = LockedCustomers{}

func (s LockedCustomers) Locked(ctx context.Context) (map[string]struct{}, error) {
	return blocklist.CollectIDs(ctx, s.Pool, `SELECT id::text FROM identity.customer WHERE status = 'locked'`)
}

func (s LockedCustomers) IsLocked(ctx context.Context, cid string) (bool, error) {
	return blocklist.OneStatus(ctx, s.Pool, `SELECT status = 'locked' FROM identity.customer WHERE id = $1`, cid)
}
