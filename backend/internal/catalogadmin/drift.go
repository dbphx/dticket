package catalogadmin

// The projection drift check (plan services-split Task 12 fix round 1, catalog.projection.drift): catalog compares
// each live event's state_version with the version commerce has applied (SaleControlService.GetAppliedVersions)
// and re-pushes the committed snapshot of every event commerce is behind on (a push that answered
// "propagation: pending" and whose Kafka copy has not landed yet, or a lost one). What is still behind after
// that is dticket_projection_drift and an alert=P1 log; a run that cannot read commerce's versions is
// dticket_projection_drift_check_failures_total and an alert=P1 log too (the drift is unknown). Events changed within DriftSettle are left out (their
// push or relay may be in flight); ENDED events are left out (nothing is sold any more).
//
// Sale state (final review I1). A stop / resume / cancel commits in commerce first and in catalog after
// (salestate.go); a command bumps no version, so a catalog transaction that never ran (catalog crashed between
// the two) is invisible to the version check. GetAppliedVersions therefore also answers commerce's sale state
// (sale_stopped, cancelled, cancelled shows) and the check compares it with catalog's rows. Every mismatch is
// an alert=P1 log (public pages and the waiting room followed catalog's wrong state meanwhile). Commerce is the
// authority (it sells), so catalog converges to it (convergeSaleState): under the event's saleLock (no
// command in flight) it re-reads commerce and records the stop / resume / event cancel / show cancel that
// commerce committed, with the same rows, fact event, audit (actor = the nil uuid, "reconciled") and snapshot
// as the admin route, then pushes the snapshot. The opposite direction (catalog cancelled or stopped what
// commerce did not) cannot come from the command-first routes, and making commerce cancel would refund
// orders, so it is never automatic: it stays dticket_projection_sale_state_drift and the P1 for a human.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/prometheus/client_golang/prometheus"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/platform/metrics"
)

const (
	// DriftPeriod is how often catalog.projection.drift runs (one instance at a time: the runner's lease).
	DriftPeriod = 60 * time.Second
	// DriftSettle is how long an event change may be in flight before it counts.
	DriftSettle = 30 * time.Second
	// driftBatch is the events per GetAppliedVersions call (the RPC's limit).
	driftBatch = 200
	// driftReadTimeout bounds one GetAppliedVersions call (plan: reads 2 s).
	driftReadTimeout = 2 * time.Second
)

var (
	driftOnce      sync.Once
	driftGauge     prometheus.Gauge
	driftFailures  prometheus.Counter
	saleDriftGauge prometheus.Gauge
)

func registerDrift() {
	driftOnce.Do(func() {
		driftGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "dticket_projection_drift",
			Help: "Live events whose committed snapshot commerce has not applied, after the drift check's re-push (catalog.projection.drift)."})
		driftFailures = prometheus.NewCounter(prometheus.CounterOpts{Name: "dticket_projection_drift_check_failures_total",
			Help: "Drift check runs that could not read commerce's applied versions (the drift is unknown; alert P1)."})
		saleDriftGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "dticket_projection_sale_state_drift",
			Help: "Live events whose sale state (stopped, cancelled, cancelled shows) differs between commerce and catalog after the drift check's convergence (alert P1)."})
		metrics.Registry().MustRegister(driftGauge, driftFailures, saleDriftGauge)
	})
}

func driftMetric() prometheus.Gauge {
	registerDrift()
	return driftGauge
}

// driftCheckFailures is dticket_projection_drift_check_failures_total.
func driftCheckFailures() prometheus.Counter {
	registerDrift()
	return driftFailures
}

// saleStateDrift is dticket_projection_sale_state_drift.
func saleStateDrift() prometheus.Gauge {
	registerDrift()
	return saleDriftGauge
}

// DriftReport is one run of CheckDrift: the events commerce was behind on, and those still behind after the
// re-push; the events whose sale state differed, and those that still differ after the convergence.
type DriftReport struct {
	Behind, StillBehind       []string
	SaleState, SaleStateStill []string
}

// catalogSale is catalog's sale state of an event, for the comparison with commerce's.
type catalogSale struct {
	status         string
	stopped        bool
	cancelledShows []string
}

// saleStateDiffers reports whether commerce's sale state a differs from catalog's c. An event cancel in
// commerce cancels every show there while catalog's event cancel leaves its shows' rows: the shows are compared
// only while neither side cancelled the event, and stopped only then too.
func saleStateDiffers(c catalogSale, a *commercev1.AppliedVersion) bool {
	catCancelled := c.status == "CANCELLED"
	if a.GetCancelled() != catCancelled {
		return true
	}
	if catCancelled {
		return false
	}
	if a.GetSaleStopped() != c.stopped {
		return true
	}
	return !slices.Equal(sortedCopy(a.GetCancelledShowIds()), sortedCopy(c.cancelledShows))
}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	slices.Sort(out)
	return out
}

// RegisterDrift runs CheckDrift every DriftPeriod on r (periodic task catalog.projection.drift).
func (m *Module) RegisterDrift(r *jobs.Runner) {
	r.Every("catalog.projection.drift", DriftPeriod, func(ctx context.Context) error {
		_, err := m.CheckDrift(ctx)
		return err
	})
}

// CheckDrift compares the live events' state_version with commerce's applied version, re-pushes each lagging
// event's committed snapshot (the admin routes' push), and exports what is still behind. Without commerce's
// SaleControlService it does nothing.
func (m *Module) CheckDrift(ctx context.Context) (DriftReport, error) {
	var rep DriftReport
	if m.control == nil {
		return rep, nil
	}
	after := "00000000-0000-0000-0000-000000000000"
	for {
		rows, err := m.repo.pool.Query(ctx, `SELECT e.id::text, e.state_version, e.status::text, e.sale_stopped_at IS NOT NULL,
            coalesce((SELECT array_agg(s.id::text) FROM show s WHERE s.event_id = e.id AND s.status = 'CANCELLED'), '{}')
          FROM event e
          WHERE e.status <> 'ENDED' AND e.updated_at < now() - make_interval(secs => $1::double precision) AND e.id > $2::uuid
          ORDER BY e.id LIMIT $3`, DriftSettle.Seconds(), after, driftBatch)
		if err != nil {
			return rep, err
		}
		want := map[string]int64{}
		sale := map[string]catalogSale{}
		var ids []string
		var id string
		var v int64
		for rows.Next() {
			var c catalogSale
			if err := rows.Scan(&id, &v, &c.status, &c.stopped, &c.cancelledShows); err != nil {
				rows.Close()
				return rep, err
			}
			want[id] = v
			sale[id] = c
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rep, err
		}
		if len(ids) == 0 {
			break
		}
		cctx, cancel := context.WithTimeout(ctx, driftReadTimeout)
		res, err := m.control.GetAppliedVersions(cctx, &commercev1.GetAppliedVersionsRequest{EventIds: ids})
		cancel()
		if err != nil {
			// the drift is unknown: as bad as drift (a lost push would go unnoticed), so it pages too
			driftCheckFailures().Inc()
			m.log.Error("projection drift: commerce's applied versions unreadable, drift unknown", "alert", "P1",
				"err", err.Error())
			return rep, err
		}
		applied := map[string]int64{}
		for _, a := range res.GetVersions() {
			applied[a.GetEventId()] = a.GetVersion()
			if c, ok := sale[a.GetEventId()]; ok && saleStateDiffers(c, a) {
				rep.SaleState = append(rep.SaleState, a.GetEventId())
			}
		}
		for _, id := range ids {
			if applied[id] < want[id] {
				rep.Behind = append(rep.Behind, id)
			}
		}
		after = ids[len(ids)-1]
		if len(ids) < driftBatch {
			break
		}
	}
	if len(rep.SaleState) > 0 {
		m.log.Error("projection drift: sale state differs between commerce and catalog (commerce is the authority, catalog converges)",
			"alert", "P1", "events", rep.SaleState[:min(len(rep.SaleState), 20)], "count", len(rep.SaleState))
	}
	for _, id := range rep.SaleState {
		if err := m.convergeSaleState(ctx, id); err != nil {
			m.log.Error("projection drift: sale state not converged", "alert", "P1", "eventId", id, "err", err.Error())
			rep.SaleStateStill = append(rep.SaleStateStill, id)
		}
	}
	saleStateDrift().Set(float64(len(rep.SaleStateStill)))
	for _, id := range rep.Behind {
		if slices.Contains(rep.SaleState, id) && !slices.Contains(rep.SaleStateStill, id) {
			continue // converged: its snapshot was pushed already
		}
		if err := m.pushOne(context.WithoutCancel(ctx), id); err != nil {
			m.log.Warn("projection drift: re-push failed", "eventId", id, "err", err.Error())
			rep.StillBehind = append(rep.StillBehind, id)
		}
	}
	driftMetric().Set(float64(len(rep.StillBehind)))
	if len(rep.Behind) > 0 {
		m.log.Warn("projection drift: commerce was behind, snapshots re-pushed", "behind", len(rep.Behind),
			"stillBehind", len(rep.StillBehind))
	}
	if len(rep.StillBehind) > 0 {
		m.log.Error("projection drift: commerce has not applied these events' snapshots", "alert", "P1",
			"events", rep.StillBehind[:min(len(rep.StillBehind), 20)], "count", len(rep.StillBehind))
	}
	return rep, nil
}

// errSaleStateAhead: catalog's sale state is ahead of commerce's (a cancel or stop commerce never committed).
// Not converged automatically (see the file comment).
var errSaleStateAhead = errors.New("catalog's sale state is ahead of commerce's: not converged automatically (making commerce cancel would refund orders)")

// reconcileActor is the audit actor of a convergence (no staff did it).
const reconcileActor = "00000000-0000-0000-0000-000000000000"

// reconcileReason is the cancel_reason of an event cancel catalog records from commerce.
const reconcileReason = "Đồng bộ từ commerce (catalog.projection.drift)"

// convergeSaleState records in catalog the sale state commerce committed for eventID. It runs under the
// event's saleLock, as the admin routes' commands do, so no command is between its two transactions, and it
// re-reads commerce's state under that lock. Then it pushes the event's snapshot.
func (m *Module) convergeSaleState(ctx context.Context, eventID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*saleCommandTimeout)
	defer cancel()
	release, err := m.repo.saleLock(ctx, eventID)
	if err != nil {
		return err
	}
	defer release()
	rctx, rcancel := context.WithTimeout(ctx, driftReadTimeout)
	res, err := m.control.GetAppliedVersions(rctx, &commercev1.GetAppliedVersionsRequest{EventIds: []string{eventID}})
	rcancel()
	if err != nil {
		return err
	}
	if len(res.GetVersions()) != 1 {
		return errors.New("commerce has no row of the event")
	}
	a := res.GetVersions()[0]
	var changed bool
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		changed = false
		status, err := lockEvent(ctx, t, eventID)
		if err != nil {
			return err
		}
		var c catalogSale
		c.status = status
		if err := t.QueryRow(ctx, `SELECT sale_stopped_at IS NOT NULL,
             coalesce((SELECT array_agg(s.id::text) FROM show s WHERE s.event_id = e.id AND s.status = 'CANCELLED'), '{}')
           FROM event e WHERE e.id = $1`, eventID).Scan(&c.stopped, &c.cancelledShows); err != nil {
			return err
		}
		if !saleStateDiffers(c, a) || status == "ENDED" {
			return nil // converged meanwhile (an admin repeated the action)
		}
		did := func(action string, details map[string]any) error {
			changed = true
			details["reconciledFrom"] = "commerce"
			return audit(ctx, t, reconcileActor, action, eventID, details)
		}
		switch {
		case a.GetCancelled() && status != "CANCELLED":
			if _, err := t.Exec(ctx, `UPDATE event SET status = 'CANCELLED', cancelled_at = now(), cancel_reason = $2,
               updated_at = now() WHERE id = $1`, eventID, reconcileReason); err != nil {
				return err
			}
			if err := outbox(ctx, t, "event", eventID, "catalog.event.cancelled", map[string]any{"eventId": eventID, "reason": reconcileReason}); err != nil {
				return err
			}
			if err := did("CATALOG_EVENT_CANCEL", map[string]any{"from": status, "to": "CANCELLED", "reason": reconcileReason}); err != nil {
				return err
			}
		case !a.GetCancelled() && status == "CANCELLED":
			return errSaleStateAhead
		default:
			catShows := map[string]bool{}
			for _, s := range c.cancelledShows {
				catShows[s] = true
			}
			comShows := map[string]bool{}
			for _, s := range a.GetCancelledShowIds() {
				comShows[s] = true
			}
			for s := range catShows {
				if !comShows[s] {
					return errSaleStateAhead
				}
			}
			for _, s := range sortedCopy(a.GetCancelledShowIds()) {
				if catShows[s] {
					continue
				}
				tag, err := t.Exec(ctx, `UPDATE show SET status = 'CANCELLED', updated_at = now()
                 WHERE id = $1 AND event_id = $2 AND status = 'SCHEDULED'`, s, eventID)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					continue // not a scheduled show of this event in catalog: nothing to record
				}
				if err := outbox(ctx, t, "show", eventID, "catalog.show.cancelled", map[string]any{"showId": s, "eventId": eventID, "reason": reconcileReason}); err != nil {
					return err
				}
				changed = true
				if err := audit(ctx, t, reconcileActor, "CATALOG_SHOW_CANCEL", s, map[string]any{"reason": reconcileReason, "reconciledFrom": "commerce"}); err != nil {
					return err
				}
			}
			if changed {
				if err := syncEventDates(ctx, t, eventID); err != nil {
					return err
				}
			}
			switch {
			case a.GetSaleStopped() && !c.stopped:
				if status != "ON_SALE" {
					return errSaleStateAhead
				}
				if _, err := t.Exec(ctx, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now(), updated_at = now() WHERE id = $1`, eventID); err != nil {
					return err
				}
				if err := outbox(ctx, t, "event", eventID, "catalog.event.sale_stopped", map[string]any{"eventId": eventID}); err != nil {
					return err
				}
				if err := did("CATALOG_EVENT_STOP_SALE", map[string]any{"from": status, "to": "SOLD_OUT"}); err != nil {
					return err
				}
			case !a.GetSaleStopped() && c.stopped:
				if status != "SOLD_OUT" {
					return errSaleStateAhead
				}
				if _, err := t.Exec(ctx, `UPDATE event SET status = 'ON_SALE', sale_stopped_at = NULL, updated_at = now() WHERE id = $1`, eventID); err != nil {
					return err
				}
				if err := outbox(ctx, t, "event", eventID, "catalog.event.sale_resumed", map[string]any{"eventId": eventID}); err != nil {
					return err
				}
				if err := did("CATALOG_EVENT_RESUME_SALE", map[string]any{"from": status, "to": "ON_SALE"}); err != nil {
					return err
				}
			}
		}
		if !changed {
			return nil
		}
		return emitState(ctx, t, eventID)
	})
	if err != nil {
		return err
	}
	if changed {
		m.log.Warn("projection drift: catalog converged to commerce's sale state", "eventId", eventID,
			"saleStopped", a.GetSaleStopped(), "cancelled", a.GetCancelled())
		if err := m.pushOne(ctx, eventID); err != nil {
			m.log.Warn("projection drift: snapshot push after convergence failed (Kafka applies it)", "eventId", eventID, "err", err.Error())
		}
	}
	return nil
}
