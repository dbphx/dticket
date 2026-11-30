package saleproj

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
)

// QueueCancelShow is the job of a cancelled show (dedupe key "cancel:"+showId): closing its live orders.
const QueueCancelShow = "orders.cancel_show"

// ErrEventCancelled: stop or resume of a cancelled event (a cancellation is final).
var ErrEventCancelled = errors.New("saleproj: the event is cancelled")

// ErrInvalidID: an event or show id is not a uuid.
var ErrInvalidID = errors.New("saleproj: invalid id")

// Commands is SaleStateService's implementation: commerce's sale state commands. Each runs in its own
// transaction under lock_timeout 5 s, sale_event FOR UPDATE first, then the affected sale_show rows ↑ id, and
// is idempotent: a repeat returns changed = false. A row commerce has not seen yet (the projection consumer
// lags) is inserted with the sale state and version 0; the next snapshot fills its descriptive columns.
type Commands struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

func (c *Commands) log() *slog.Logger {
	if c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

// StopSale sets sale_stopped (new holds refused). Already stopped: changed = false.
func (c *Commands) StopSale(ctx context.Context, eventID string) (bool, error) {
	return c.setStopped(ctx, eventID, true)
}

// ResumeSale clears sale_stopped. Not stopped: changed = false.
func (c *Commands) ResumeSale(ctx context.Context, eventID string) (bool, error) {
	return c.setStopped(ctx, eventID, false)
}

func (c *Commands) setStopped(ctx context.Context, eventID string, stop bool) (bool, error) {
	if err := validIDs(eventID); err != nil {
		return false, err
	}
	changed := false
	err := c.tx(ctx, func(tx pgx.Tx) error {
		stopped, cancelled, err := lockSaleEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if cancelled {
			return ErrEventCancelled
		}
		if stopped == stop {
			return nil
		}
		changed = true
		_, err = tx.Exec(ctx, `UPDATE commerce.sale_event SET sale_stopped = $2 WHERE id = $1`, eventID, stop)
		return err
	})
	if err == nil && changed {
		c.log().Info("sale state", "eventId", eventID, "saleStopped", stop)
	}
	return changed, err
}

// CancelEvent cancels the event (cancelled, status CANCELLED) and queues orders.cancel_show for each show:
// showIDs (catalog's) and the shows commerce has of the event. Already cancelled: changed = false, and the
// jobs of shows not queued before are queued (dedupe: once per show).
func (c *Commands) CancelEvent(ctx context.Context, eventID string, showIDs []string) (bool, error) {
	return c.cancel(ctx, eventID, "", showIDs, true)
}

// CancelShow cancels the show (status CANCELLED) and queues its orders.cancel_show; with cancelEvent (the
// event's last scheduled show) it cancels the event as CancelEvent does. Already done: changed = false.
func (c *Commands) CancelShow(ctx context.Context, eventID, showID string, cancelEvent bool) (bool, error) {
	if err := validIDs(showID); err != nil {
		return false, err
	}
	return c.cancel(ctx, eventID, showID, []string{showID}, cancelEvent)
}

func (c *Commands) cancel(ctx context.Context, eventID, showID string, showIDs []string, cancelEvent bool) (bool, error) {
	if err := validIDs(append([]string{eventID}, showIDs...)...); err != nil {
		return false, err
	}
	changed := false
	var queued []string
	err := c.tx(ctx, func(tx pgx.Tx) error {
		changed, queued = false, nil
		_, cancelled, err := lockSaleEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		// shows commerce has not seen yet: inserted (status unknown until the snapshot), then every affected show
		// is locked ↑ id
		ids := append([]string(nil), showIDs...)
		sort.Strings(ids)
		for _, id := range ids {
			if _, err := tx.Exec(ctx, `INSERT INTO commerce.sale_show (id, event_id) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`,
				id, eventID); err != nil {
				return err
			}
		}
		// an event cancel affects every show commerce has of the event
		rows, err := tx.Query(ctx, `SELECT id::text, status FROM commerce.sale_show
          WHERE ($3::boolean AND event_id = $1::uuid) OR id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, eventID, ids, cancelEvent)
		if err != nil {
			return err
		}
		type show struct {
			id     string
			status *string
		}
		shows, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (show, error) {
			var s show
			return s, r.Scan(&s.id, &s.status)
		})
		if err != nil {
			return err
		}
		if cancelEvent && !cancelled {
			changed = true
			if _, err := tx.Exec(ctx, `UPDATE commerce.sale_event SET cancelled = true, status = 'CANCELLED' WHERE id = $1`, eventID); err != nil {
				return err
			}
		}
		for _, s := range shows {
			if s.id == showID && (s.status == nil || *s.status != "CANCELLED") {
				changed = true
				if _, err := tx.Exec(ctx, `UPDATE commerce.sale_show SET status = 'CANCELLED' WHERE id = $1`, s.id); err != nil {
					return err
				}
			}
			if s.id == showID || cancelEvent {
				if err := jobs.Enqueue(ctx, tx, QueueCancelShow, "cancel:"+s.id,
					map[string]string{"showId": s.id, "eventId": eventID}, time.Now()); err != nil {
					return err
				}
				queued = append(queued, s.id)
			}
		}
		return nil
	})
	if err == nil && changed {
		c.log().Info("sale state cancelled", "eventId", eventID, "showId", showID, "eventCancelled", cancelEvent, "shows", queued)
	}
	return changed, err
}

// lockSaleEvent locks the event's sale_event row FOR UPDATE (inserting it at version 0 when commerce has not
// seen the event yet) and returns its sale state. The insert never waits: ON CONFLICT DO NOTHING does not
// lock the existing row; the SELECT … FOR UPDATE waits for holds in flight (lock_timeout).
func lockSaleEvent(ctx context.Context, tx pgx.Tx, eventID string) (stopped, cancelled bool, err error) {
	if _, err = tx.Exec(ctx, `INSERT INTO commerce.sale_event (id, version) VALUES ($1, 0) ON CONFLICT (id) DO NOTHING`, eventID); err != nil {
		return false, false, err
	}
	err = tx.QueryRow(ctx, `SELECT sale_stopped, cancelled FROM commerce.sale_event WHERE id = $1 FOR UPDATE`, eventID).
		Scan(&stopped, &cancelled)
	return stopped, cancelled, err
}

// tx runs fn in one transaction with lock_timeout LockTimeout.
func (c *Commands) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, LockTimeout); err != nil {
			return err
		}
		return fn(tx)
	})
}

func validIDs(ids ...string) error {
	for _, id := range ids {
		if _, err := uuid.Parse(id); err != nil {
			return fmt.Errorf("%w: %q", ErrInvalidID, id)
		}
	}
	return nil
}

// RegisterJobs registers the orders.cancel_show handler.
//
// Shadow mode (SALE_STATE_SOURCE=catalog): the job is a logged no-op. The orders of a cancelled show are
// closed by the existing consumer of catalog's cancel facts (orders.ConsumeCancellations), which still
// reads the catalog outbox; closing them here too could not even work yet: an order is closed under
// catalog.LockForSale, which reads the catalog rows, and catalog records the cancel only after this
// command committed. Task 10 moves the per-order close here (the projection's lock) and retires the
// consumer, so an order is never closed twice.
func RegisterJobs(r *jobs.Runner, log *slog.Logger) {
	r.Handle(QueueCancelShow, cancelShowJob(log), time.Minute, 10)
}

func cancelShowJob(log *slog.Logger) jobs.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(ctx context.Context, payload json.RawMessage) error {
		var p struct {
			ShowID  string `json:"showId"`
			EventID string `json:"eventId"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			log.Error("orders.cancel_show: bad payload", "err", err.Error())
			return nil
		}
		log.Info("orders.cancel_show (shadow): orders are closed by the catalog cancel consumer", "showId", p.ShowID, "eventId", p.EventID)
		return nil
	}
}
