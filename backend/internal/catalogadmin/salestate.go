package catalogadmin

// Event state and sale state (plan services-split Task 9; "Controller rulings": commerce owns sale state).
//
// Every admin write of an event, its shows or its ticket types ends its transaction with emitState: the
// event's state_version + 1 and the catalog.event.state snapshot in the outbox (key = event id, after
// lockEvent), which commerce projects (consumer group commerce.catalog-projection).
//
// Stop-sale, resume-sale, and event / show cancel are commerce's: the route first calls commerce's
// SaleStateService (in-process in this binary, a gRPC client from Task 12), which applies the command under
// its own locks (it waits for holds in flight) and commits; only then does the route run its transaction,
// which records the same change in catalog's rows and writes the snapshot and the fact event
// (catalog.event.sale_stopped / sale_resumed / catalog.event.cancelled / catalog.show.cancelled). If the
// command fails the route answers 503 and catalog is left unchanged. A repeated command is a no-op success,
// so after a failure between the two transactions the admin repeats the action and both sides agree. The
// sale commands of one event run one at a time (saleLock), so their checks before the command still hold
// when catalog's transaction runs.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// WithSaleState sets commerce's SaleStateService. Without it the stop / resume / cancel routes answer 503
// SERVICE_UNAVAILABLE (catalog never changes sale state on its own).
func (m *Module) WithSaleState(c commercev1.SaleStateServiceClient) *Module {
	m.sale = c
	return m
}

// emitState ends an admin write: state_version + 1 and the catalog.event.state snapshot (in t, under the
// event lock the caller took).
func emitState(ctx context.Context, t pgx.Tx, eventID string) error {
	_, err := catalog.EmitEventState(ctx, t, eventID)
	return err
}

// saleCommandTimeout bounds one SaleStateService call (the plan's 6 s: commerce's lock_timeout 5 s + margin).
const saleCommandTimeout = 6 * time.Second

var errSaleUnavailable = &apiErr{status: http.StatusServiceUnavailable, code: "SERVICE_UNAVAILABLE",
	msg: "The sale service is unavailable: nothing was changed, try again shortly.", retry: "2"}

// saleCall runs one SaleStateService call and maps its error: commerce's own answers (ADMIN_BUSY_RETRY when
// buyers hold the event, INVALID_STATE_TRANSITION) pass through; anything else (commerce down, an internal
// error) is 503 SERVICE_UNAVAILABLE.
func (m *Module) saleCall(ctx context.Context, staff string, call func(ctx context.Context, actor *commonv1.Actor) error) error {
	if m.sale == nil {
		m.log.Error("catalog admin: no sale state service configured")
		return errSaleUnavailable
	}
	cctx, cancel := context.WithTimeout(grpcx.WithActor(ctx, staff), saleCommandTimeout)
	defer cancel()
	err := call(cctx, &commonv1.Actor{StaffId: staff})
	if err == nil {
		return nil
	}
	status, code, msg, details, retry := grpcx.HTTPError(err)
	if status >= 500 && code != "ADMIN_BUSY_RETRY" {
		m.log.Error("catalog admin: sale state command failed, catalog unchanged", "err", err.Error())
		return errSaleUnavailable
	}
	ae := fail(status, code, msg, details)
	if retry > 0 {
		ae.retry = grpcx.RetryAfterSeconds(retry)
	}
	return ae
}

// saleLockClass is the first key of the sale command advisory lock (two-key form: its own key space, never
// the slug locks' one-key pg_advisory_xact_lock).
const saleLockClass = 9

var errAdminBusy = &apiErr{status: http.StatusServiceUnavailable, code: "ADMIN_BUSY_RETRY",
	msg: "The event is busy, try again in a few seconds.", retry: "2"}

// saleLock serialises the sale commands (stop, resume, cancel event or show) of one event, from the check
// before the command to the end of catalog's transaction: a session advisory lock on a connection of its own
// (no transaction stays open during the call to commerce). Waits at most adminLockTimeout (then 503
// ADMIN_BUSY_RETRY). release unlocks; a connection whose unlock failed is closed, never pooled with the lock.
func (r *Repo) saleLock(ctx context.Context, eventID string) (release func(), err error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second) // = adminLockTimeout
	for {
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1::int, hashtext($2))`, saleLockClass, eventID).Scan(&ok); err != nil {
			conn.Release()
			return nil, err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			conn.Release()
			return nil, errAdminBusy
		}
		select {
		case <-ctx.Done():
			conn.Release()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		var ok bool
		if err := conn.QueryRow(uctx, `SELECT pg_advisory_unlock($1::int, hashtext($2))`, saleLockClass, eventID).Scan(&ok); err != nil || !ok {
			_ = conn.Hijack().Close(uctx) // the session ends: its advisory locks go with it
			return
		}
		conn.Release()
	}, nil
}

// eventStatus reads an event's status outside a transaction (the check before a sale command, under
// saleLock; the transaction checks again under lockEvent).
func (r *Repo) eventStatus(ctx context.Context, id string) (status string, stopped bool, err error) {
	err = r.pool.QueryRow(ctx, `SELECT status::text, sale_stopped_at IS NOT NULL FROM event WHERE id = $1`, id).Scan(&status, &stopped)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, errEventNotFound
	}
	return status, stopped, err
}

// showIDs lists an event's shows (the CancelEvent command: commerce queues the cancel of each).
func (r *Repo) showIDs(ctx context.Context, eventID string) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT id::text FROM show WHERE event_id = $1 ORDER BY id`, eventID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
