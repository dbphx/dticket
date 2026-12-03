package controller

import (
	"context"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
)

// tickBudgetKey marks a tick's ctx with the deadline of its PG work (TickPGBudget).
type tickBudgetKey struct{}

func withTickBudget(ctx context.Context, start time.Time) context.Context {
	return context.WithValue(ctx, tickBudgetKey{}, start.Add(TickPGBudget))
}

// tickRepo bounds the PG calls made inside a tick (GO-API-124 F3, stress R8): TickPGCallTimeout each, and none
// past the tick's budget. A call outside a tick (no budget in ctx) passes through unchanged.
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

func pgCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	end, ok := ctx.Value(tickBudgetKey{}).(time.Time)
	if !ok {
		return ctx, func() {}
	}
	if d := time.Now().Add(TickPGCallTimeout); d.Before(end) {
		end = d
	}
	return context.WithDeadline(ctx, end)
}

func (t tickRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.LiveSession(ctx, qid)
}

func (t tickRepo) SessionByID(ctx context.Context, id string) (*pg.SessionRow, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.SessionByID(ctx, id)
}

func (t tickRepo) UpdateSessionState(ctx context.Context, id string, state core.SessionState, from []core.SessionState) (bool, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.UpdateSessionState(ctx, id, state, from)
}

func (t tickRepo) RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.RaiseCeiling(ctx, sessionID, newCeiling)
}

func (t tickRepo) AppendServingLog(ctx context.Context, x pg.ServingLogRow) error {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.AppendServingLog(ctx, x)
}

func (t tickRepo) Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.Audit(ctx, actor, action, target, details, c)
}

func (t tickRepo) ActiveAdmissionHolds(ctx context.Context, sessionID string, now time.Time) ([]pg.AdmissionHold, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.ActiveAdmissionHolds(ctx, sessionID, now)
}

func (t tickRepo) SyncHoldsUsed(ctx context.Context, rows []pg.HoldsUsed) error {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.SyncHoldsUsed(ctx, rows)
}

func (t tickRepo) LatestServing(ctx context.Context, sessionID string) (*pg.LatestServing, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.LatestServing(ctx, sessionID)
}

func (t tickRepo) OpenBatch(ctx context.Context, sessionID string) (*pg.OpenBatchRow, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.OpenBatch(ctx, sessionID)
}

func (t tickRepo) PersistAutoHardPause(ctx context.Context, id string, pausedAt time.Time) (bool, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.PersistAutoHardPause(ctx, id, pausedAt)
}

func (t tickRepo) UpsertTicketsSync(ctx context.Context, sessionID string, rows []pg.TicketRow) error {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.UpsertTicketsSync(ctx, sessionID, rows)
}

func (t tickRepo) CarriedOrders(ctx context.Context, qid, sessionID string) ([]pg.CarriedOrder, error) {
	ctx, cancel := pgCtx(ctx)
	defer cancel()
	return t.inner.CarriedOrders(ctx, qid, sessionID)
}
