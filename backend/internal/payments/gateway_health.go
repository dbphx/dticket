package payments

// Gateway-level alerts (GO-API-127 review rounds 1–2). One attempt's PAYMENT_UNCONFIRMED is a ticket, not a
// page: during an outage of a gateway's merchant API every abandoned checkout becomes one. The page comes from
// these two incidents instead, at most one OPEN of each per provider (index payment_incident_gateway_open):
//   - GATEWAY_API_DOWN, decided from the calls of every pod together (table payment_gateway_health, DB time,
//     minute buckets). OPEN: in the last 5 minutes, at least 5 failed calls and no successful one. CLOSE: in the
//     last 5 minutes, at least one successful call and no failed one. So it neither stays shut because each pod
//     sees few failures, nor flaps because one pod got an answer while the others still fail.
//   - GATEWAY_NO_WORKER: a job of this gateway was handed back for handbackAlertAfter because the process that
//     took it lacks the gateway. CLOSE: no attempt and no refund of the gateway is still handed back.
// Both log ERROR alert=P1 when opened and WARN when closed. payments.gateway_alerts (every minute) closes them
// and prunes old rows; a call that gets an answer may close GATEWAY_API_DOWN too (at most once a minute per
// process). This bookkeeping never fails a payment job: its errors are only logged.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/dticket/backend/internal/jobs"
)

const (
	// gatewayDownAfter: failed calls (all pods, last gatewayWindow, no success) that open GATEWAY_API_DOWN.
	gatewayDownAfter = 5
	// gatewayWindow: the window of the open / close rules (minute buckets: 5 to 6 minutes of calls).
	gatewayWindow = 5 * time.Minute
	// gatewayShards: rows per provider and minute, picked at random per call (no single hot row).
	gatewayShards = 8
	// gatewayCloseCheck: a process tries to close GATEWAY_API_DOWN after a successful call at most this often.
	gatewayCloseCheck = time.Minute
	// gatewayKeep: payment_gateway_health rows older than this are deleted.
	gatewayKeep = time.Hour
	// handbackAlertAfter: a job handed back this long (no running worker has its gateway) raises an alert.
	handbackAlertAfter = 30 * time.Minute
	// GatewayAlertsJob is the periodic task that closes gateway incidents and prunes payment_gateway_health.
	GatewayAlertsJob = "payments.gateway_alerts"
)

// JobHandbacks is dticket_payment_job_handbacks_total{op}: jobs handed back by a process that lacks the
// gateway, labelled "<PROVIDER>.<query|refund>".
var JobHandbacks CounterVec

// windowSQL selects a provider's ($1) buckets of the last gatewayWindow.
const windowSQL = `provider = $1 AND bucket >= date_trunc('minute', now() - make_interval(secs => 300))`

// gatewayHealth throttles this process's close attempts after successful calls.
type gatewayHealth struct {
	mu        sync.Mutex
	lastClose map[Method]time.Time
}

func newGatewayHealth() *gatewayHealth { return &gatewayHealth{lastClose: map[Method]time.Time{}} }

// closeDue: true at most once per gatewayCloseCheck per provider.
func (h *gatewayHealth) closeDue(m Method, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Sub(h.lastClose[m]) < gatewayCloseCheck {
		return false
	}
	h.lastClose[m] = now
	return true
}

// recordCall adds one call of provider m to the shared counts (best effort).
func (s *Service) recordCall(ctx context.Context, m Method, ok bool) {
	f, k := 1, 0
	if ok {
		f, k = 0, 1
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO payment_gateway_health (provider, bucket, shard, failures, successes)
      VALUES ($1, date_trunc('minute', now()), $2, $3, $4)
      ON CONFLICT (provider, bucket, shard) DO UPDATE SET failures = payment_gateway_health.failures + EXCLUDED.failures,
        successes = payment_gateway_health.successes + EXCLUDED.successes`, string(m), rand.IntN(gatewayShards), f, k); err != nil {
		s.log.Warn("payments: gateway health not recorded", "provider", m, "err", err.Error())
	}
}

// gatewayFailed counts a failed gateway call (metric, shared counts) and opens GATEWAY_API_DOWN when the open
// rule holds. A response that does not verify is also logged at ERROR.
func (s *Service) gatewayFailed(ctx context.Context, m Method, op string, err error) {
	GatewayErrors.Add(string(m)+"."+op, 1)
	if isBadSignature(err) {
		s.log.Error("payments: gateway response signature does not verify", "provider", m, "op", op, "err", err.Error())
	}
	s.recordCall(ctx, m, false)
	var id string
	qerr := s.pool.QueryRow(ctx, `INSERT INTO payment_incident (type, details)
      SELECT 'GATEWAY_API_DOWN', jsonb_build_object('provider', $1::text, 'failures', w.f, 'windowSeconds', 300,
               'lastOp', $2::text, 'lastError', $3::text)
        FROM (SELECT coalesce(sum(failures), 0) AS f, coalesce(sum(successes), 0) AS k FROM payment_gateway_health
               WHERE `+windowSQL+`) w
       WHERE w.f >= $4 AND w.k = 0
      ON CONFLICT (type, (details->>'provider')) WHERE status = 'OPEN' AND type IN ('GATEWAY_API_DOWN', 'GATEWAY_NO_WORKER')
      DO NOTHING RETURNING id::text`, string(m), op, truncate(err.Error(), 500), gatewayDownAfter).Scan(&id)
	switch {
	case qerr == nil:
		s.log.Error("payments: gateway merchant API is failing: queries and refunds of this gateway are stuck", "alert", "P1",
			"incidentId", id, "type", "GATEWAY_API_DOWN", "provider", m)
	case !isNoRows(qerr):
		s.log.Warn("payments: GATEWAY_API_DOWN check failed", "provider", m, "err", qerr.Error())
	}
}

// gatewayOK records a gateway answer and, at most once a minute per process, closes GATEWAY_API_DOWN when the
// close rule holds.
func (s *Service) gatewayOK(ctx context.Context, m Method) {
	s.recordCall(ctx, m, true)
	if s.health.closeDue(m, s.now()) {
		s.closeAPIDown(ctx, m)
	}
}

// closeAPIDown resolves m's OPEN GATEWAY_API_DOWN when, in the last gatewayWindow, there was a successful call
// and no failed one.
func (s *Service) closeAPIDown(ctx context.Context, m Method) {
	tag, err := s.pool.Exec(ctx, `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
        details = details || jsonb_build_object('resolution', jsonb_build_object('reason', 'no failed call and at least one answer in 5 minutes', 'resolvedBy', 'system'))
      WHERE type = 'GATEWAY_API_DOWN' AND status = 'OPEN' AND details->>'provider' = $1
        AND (SELECT coalesce(sum(failures), 0) = 0 AND coalesce(sum(successes), 0) > 0 FROM payment_gateway_health WHERE `+windowSQL+`)`,
		string(m))
	if err != nil {
		s.log.Warn("payments: GATEWAY_API_DOWN close check failed", "provider", m, "err", err.Error())
		return
	}
	if tag.RowsAffected() > 0 {
		s.log.Warn("payments: gateway incident resolved", "type", "GATEWAY_API_DOWN", "provider", m)
	}
}

// closeNoWorkerIfClear resolves m's OPEN GATEWAY_NO_WORKER once no attempt and no refund of m is handed back.
func (s *Service) closeNoWorkerIfClear(ctx context.Context, m Method) {
	tag, err := s.pool.Exec(ctx, `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
        details = details || jsonb_build_object('resolution', jsonb_build_object('reason', 'nothing of this gateway is handed back', 'resolvedBy', 'system'))
      WHERE type = 'GATEWAY_NO_WORKER' AND status = 'OPEN' AND details->>'provider' = $1
        AND NOT EXISTS (SELECT 1 FROM payment_attempt a WHERE a.provider::text = $1 AND a.handback_since IS NOT NULL)
        AND NOT EXISTS (SELECT 1 FROM refund r JOIN payment_attempt a ON a.id = r.payment_attempt_id
                         WHERE r.handback_since IS NOT NULL AND a.provider::text = $1)`, string(m))
	if err != nil {
		s.log.Warn("payments: GATEWAY_NO_WORKER close check failed", "provider", m, "err", err.Error())
		return
	}
	if tag.RowsAffected() > 0 {
		s.log.Warn("payments: gateway incident resolved", "type", "GATEWAY_NO_WORKER", "provider", m)
	}
}

// GatewayTick is payments.gateway_alerts: close every OPEN gateway incident whose close rule holds, and delete
// payment_gateway_health rows older than gatewayKeep.
func (s *Service) GatewayTick(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT type, details->>'provider' FROM payment_incident
      WHERE status = 'OPEN' AND type IN ('GATEWAY_API_DOWN', 'GATEWAY_NO_WORKER')`)
	if err != nil {
		return err
	}
	type open struct{ typ, provider string }
	var list []open
	for rows.Next() {
		var o open
		if err := rows.Scan(&o.typ, &o.provider); err != nil {
			rows.Close()
			return err
		}
		list = append(list, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range list {
		if o.typ == "GATEWAY_API_DOWN" {
			s.closeAPIDown(ctx, Method(o.provider))
		} else {
			s.closeNoWorkerIfClear(ctx, Method(o.provider))
		}
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM payment_gateway_health WHERE bucket < now() - make_interval(secs => $1)`, gatewayKeep.Seconds())
	return err
}

// registerGatewayAlerts adds payments.gateway_alerts (every minute) to a runner.
func (s *Service) registerGatewayAlerts(r *jobs.Runner) {
	r.Every(GatewayAlertsJob, time.Minute, s.GatewayTick)
}

// openGatewayIncident opens typ for provider m unless one is OPEN (logged ERROR alert=P1 when opened). Errors
// are logged: an alert must not fail the job.
func (s *Service) openGatewayIncident(ctx context.Context, typ string, m Method, details map[string]any) {
	details["provider"] = string(m)
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO payment_incident (type, details) VALUES ($1, $2)
      ON CONFLICT (type, (details->>'provider')) WHERE status = 'OPEN' AND type IN ('GATEWAY_API_DOWN', 'GATEWAY_NO_WORKER')
      DO NOTHING RETURNING id::text`, typ, details).Scan(&id)
	if err != nil {
		if !isNoRows(err) {
			s.log.Error("payments: gateway incident not opened", "type", typ, "provider", m, "err", err.Error())
		}
		return
	}
	msg := "payments: gateway merchant API is failing: queries and refunds of this gateway are stuck"
	if typ == "GATEWAY_NO_WORKER" {
		msg = "payments: no running worker has this gateway: its payment queries are not done"
	}
	s.log.Error(msg, "alert", "P1", "incidentId", id, "type", typ, "provider", m)
}

// handBack marks the row (payment_attempt or refund, by id) as handed back (handback_since, first time only),
// counts it, and returns for how long it has been handed back.
func (s *Service) handBack(ctx context.Context, table, id string, m Method, op string) (time.Duration, error) {
	JobHandbacks.Add(string(m)+"."+op, 1)
	var age time.Duration
	err := s.pool.QueryRow(ctx, `UPDATE `+table+` SET handback_since = coalesce(handback_since, now()) WHERE id = $1
      RETURNING now() - handback_since`, id).Scan(&age)
	if err != nil {
		return 0, fmt.Errorf("%s %s: hand back: %w", table, id, err)
	}
	s.log.Warn(op+": gateway not enabled in this process, job left to another worker", "id", id, "provider", m,
		"handedBackFor", age.Round(time.Second).String(), "retryIn", missingGatewayRetry.String())
	return age, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
