package catalogadmin

// The projection drift check (plan services-split Task 12 fix round 1, catalog.projection.drift): catalog compares
// each live event's state_version with the version commerce has applied (SaleControlService.GetAppliedVersions)
// and re-pushes the committed snapshot of every event commerce is behind on (a push that answered
// "propagation: pending" and whose Kafka copy has not landed yet, or a lost one). What is still behind after
// that is dticket_projection_drift and an alert=P1 log; a run that cannot read commerce's versions is
// dticket_projection_drift_check_failures_total and an alert=P1 log too (the drift is unknown). Events changed within DriftSettle are left out (their
// push or relay may be in flight); ENDED events are left out (nothing is sold any more).

import (
	"context"
	"sync"
	"time"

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
	driftOnce     sync.Once
	driftGauge    prometheus.Gauge
	driftFailures prometheus.Counter
)

func registerDrift() {
	driftOnce.Do(func() {
		driftGauge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "dticket_projection_drift",
			Help: "Live events whose committed snapshot commerce has not applied, after the drift check's re-push (catalog.projection.drift)."})
		driftFailures = prometheus.NewCounter(prometheus.CounterOpts{Name: "dticket_projection_drift_check_failures_total",
			Help: "Drift check runs that could not read commerce's applied versions (the drift is unknown; alert P1)."})
		metrics.Registry().MustRegister(driftGauge, driftFailures)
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

// DriftReport is one run of CheckDrift: the events commerce was behind on, and those still behind after the
// re-push.
type DriftReport struct {
	Behind, StillBehind []string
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
		rows, err := m.repo.pool.Query(ctx, `SELECT id::text, state_version FROM event
          WHERE status <> 'ENDED' AND updated_at < now() - make_interval(secs => $1::double precision) AND id > $2::uuid
          ORDER BY id LIMIT $3`, DriftSettle.Seconds(), after, driftBatch)
		if err != nil {
			return rep, err
		}
		want := map[string]int64{}
		var ids []string
		var id string
		var v int64
		for rows.Next() {
			if err := rows.Scan(&id, &v); err != nil {
				rows.Close()
				return rep, err
			}
			want[id] = v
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
	for _, id := range rep.Behind {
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
