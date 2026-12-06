package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
)

// tickBudgetKey marks a tick's ctx with the deadline of its PG work (TickPGBudget).
type tickBudgetKey struct{}

func withTickBudget(ctx context.Context, start time.Time) context.Context {
	return context.WithValue(ctx, tickBudgetKey{}, start.Add(TickPGBudget))
}

// errTickBudget marks a PG call cut short only because earlier calls of the same tick had spent the tick's
// budget (it got less than starvedBelow). PG answered those earlier calls, so it is slow, not down: such a
// failure never counts toward the §9.2 outage hard pause (review round 1, item 4).
var errTickBudget = errors.New("tick PG budget spent")

// starvedBelow: a call allotted less than this before the budget ran out is "starved"; one that had at least this
// long and still timed out is a real failure (PG cannot answer one query within the tick).
const starvedBelow = time.Second

// tickRepo bounds the PG calls made inside a tick (GO-API-124 F3, stress R8): none runs past the tick's budget
// (TickPGBudget). A call outside a tick (no budget in ctx) passes through unchanged.
type tickRepo struct{ inner Repo }

func newTickRepo(r Repo) Repo {
	if r == nil {
		return nil
	}
	if t, ok := r.(tickRepo); ok {
		return t
	}
	return tickRepo{inner: r}
}

// pgDo runs fn under the tick's budget; see errTickBudget for how a cut-short call is reported.
func pgDo[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	end, ok := ctx.Value(tickBudgetKey{}).(time.Time)
	if !ok {
		return fn(ctx)
	}
	allotted := time.Until(end)
	cctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	v, err := fn(cctx)
	if err != nil && ctx.Err() == nil && cctx.Err() != nil && allotted < starvedBelow {
		return v, fmt.Errorf("%w: %w", errTickBudget, err)
	}
	return v, err
}

func pgDo0(ctx context.Context, fn func(context.Context) error) error {
	_, err := pgDo(ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, fn(ctx) })
	return err
}

func (t tickRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	return pgDo(ctx, func(ctx context.Context) (*pg.SessionRow, error) { return t.inner.LiveSession(ctx, qid) })
}

func (t tickRepo) SessionByID(ctx context.Context, id string) (*pg.SessionRow, error) {
	return pgDo(ctx, func(ctx context.Context) (*pg.SessionRow, error) { return t.inner.SessionByID(ctx, id) })
}

func (t tickRepo) UpdateSessionState(ctx context.Context, id string, state core.SessionState, from []core.SessionState) (bool, error) {
	return pgDo(ctx, func(ctx context.Context) (bool, error) { return t.inner.UpdateSessionState(ctx, id, state, from) })
}

func (t tickRepo) RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.RaiseCeiling(ctx, sessionID, newCeiling) })
}

func (t tickRepo) AppendServingLog(ctx context.Context, x pg.ServingLogRow) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.AppendServingLog(ctx, x) })
}

func (t tickRepo) Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.Audit(ctx, actor, action, target, details, c) })
}

func (t tickRepo) ActiveAdmissionHolds(ctx context.Context, sessionID string, now time.Time) ([]pg.AdmissionHold, error) {
	return pgDo(ctx, func(ctx context.Context) ([]pg.AdmissionHold, error) {
		return t.inner.ActiveAdmissionHolds(ctx, sessionID, now)
	})
}

func (t tickRepo) SyncHoldsUsed(ctx context.Context, rows []pg.HoldsUsed) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.SyncHoldsUsed(ctx, rows) })
}

func (t tickRepo) LatestServing(ctx context.Context, sessionID string) (*pg.LatestServing, error) {
	return pgDo(ctx, func(ctx context.Context) (*pg.LatestServing, error) { return t.inner.LatestServing(ctx, sessionID) })
}

func (t tickRepo) OpenBatch(ctx context.Context, sessionID string) (*pg.OpenBatchRow, error) {
	return pgDo(ctx, func(ctx context.Context) (*pg.OpenBatchRow, error) { return t.inner.OpenBatch(ctx, sessionID) })
}

func (t tickRepo) PersistAutoHardPause(ctx context.Context, id string, pausedAt time.Time, reason string) (bool, error) {
	return pgDo(ctx, func(ctx context.Context) (bool, error) {
		return t.inner.PersistAutoHardPause(ctx, id, pausedAt, reason)
	})
}

func (t tickRepo) UpsertTicketsSync(ctx context.Context, sessionID string, rows []pg.TicketRow) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.UpsertTicketsSync(ctx, sessionID, rows) })
}

func (t tickRepo) CarriedOrders(ctx context.Context, qid, sessionID string) ([]pg.CarriedOrder, error) {
	return pgDo(ctx, func(ctx context.Context) ([]pg.CarriedOrder, error) {
		return t.inner.CarriedOrders(ctx, qid, sessionID)
	})
}

func (t tickRepo) ProbeWrite(ctx context.Context, id string) error {
	return pgDo0(ctx, func(ctx context.Context) error { return t.inner.ProbeWrite(ctx, id) })
}

func (t tickRepo) AutoResume(ctx context.Context, id string, at time.Time, unpersisted bool, actor string,
	details func(cur *pg.SessionRow) map[string]any) (*pg.SessionRow, error) {
	return pgDo(ctx, func(ctx context.Context) (*pg.SessionRow, error) {
		return t.inner.AutoResume(ctx, id, at, unpersisted, actor, details)
	})
}
