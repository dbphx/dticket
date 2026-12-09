//go:build int

package payments

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/wr/core"
)

// wrTables is the guard's QueueDirectory for these tests: the order path's fixtures seed the waiting room's own
// tables (waitingroom.waiting_room_session / _revocation / _admission) on the combined test database, and this
// reads them with the rules of the guard's projection directory (commerce.wr_queue / wr_revocation, whose own
// tests are internal/guard's). Test-only: commerce reads the waiting room only through its projection
// (GUARD_QUEUE_SOURCE=wrpg was removed with database-per-service).
type wrTables struct{ pool *pgxpool.Pool }

func (d wrTables) EventQueueSession(ctx context.Context, eventID string) (*guard.EventQueueSession, error) {
	if eventID == "" || !core.ValidQid(eventID) || eventID == core.MainQid {
		return nil, nil
	}
	var s guard.EventQueueSession
	err := d.pool.QueryRow(ctx, `SELECT prequeue_at, opens_at, prequeue_at <= now()
		FROM waitingroom.waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED' ORDER BY prequeue_at DESC LIMIT 1`, eventID).
		Scan(&s.PrequeueAt, &s.OpensAt, &s.Live)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.PrequeueAt, s.OpensAt = s.PrequeueAt.UTC(), s.OpensAt.UTC()
	return &s, nil
}

func (d wrTables) LiveSession(ctx context.Context, qid string) (*guard.LiveSession, error) {
	var s guard.LiveSession
	var hb, hr int
	err := d.pool.QueryRow(ctx, `SELECT id::text, epoch, hold_budget, hold_rate FROM waitingroom.waiting_room_session
		WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now() ORDER BY prequeue_at DESC LIMIT 1`, qid).
		Scan(&s.ID, &s.Epoch, &hb, &hr)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.HoldBudget, s.HoldRate = float64(hb), float64(hr)
	return &s, nil
}

func (d wrTables) Revoked(ctx context.Context, sessionID string) (map[string]bool, map[string]bool, error) {
	ids := func(sql string) (map[string]bool, error) {
		rows, err := d.pool.Query(ctx, sql, sessionID)
		if err != nil {
			return nil, err
		}
		list, err := pgx.CollectRows(rows, pgx.RowTo[string])
		out := make(map[string]bool, len(list))
		for _, id := range list {
			out[strings.ToLower(id)] = true
		}
		return out, err
	}
	cids, err := ids(`SELECT customer_id::text FROM waitingroom.waiting_room_revocation WHERE session_id = $1`)
	if err != nil {
		return nil, nil, err
	}
	jtis, err := ids(`SELECT jti::text FROM waitingroom.waiting_room_admission
		WHERE session_id = $1 AND revoked_at IS NOT NULL AND expires_at > now()`)
	return cids, jtis, err
}

// customerTable is the order route's customer read in these tests: identity's customer row on the combined test
// database (env.buyer seeds it). Test-only: commerce reads its buyer from customer_proj (CUSTOMER_SOURCE=table
// was removed with database-per-service).
type customerTable struct{ pool *pgxpool.Pool }

func (s customerTable) Get(ctx context.Context, customerID string, _ int64) (orders.Buyer, orders.CustomerStatus, error) {
	var b orders.Buyer
	var st orders.CustomerStatus
	err := s.pool.QueryRow(ctx, `SELECT status, phone_verified_at IS NOT NULL, full_name, COALESCE(contact_email, email)::text, phone
              FROM identity.customer WHERE id::text = $1`, customerID).Scan(&st.Status, &st.PhoneVerified, &b.Name, &b.Email, &b.Phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return orders.Buyer{}, orders.CustomerStatus{}, nil
	}
	return b, st, err
}
