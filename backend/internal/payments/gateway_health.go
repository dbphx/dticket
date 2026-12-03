package payments

// Gateway-level alerts (GO-API-127 review round 1). One attempt's PAYMENT_UNCONFIRMED is a ticket, not a page:
// during an outage of a gateway's merchant API every abandoned checkout becomes one. The page comes from these
// two incidents instead, at most one OPEN of each per provider (index payment_incident_gateway_open):
//   - GATEWAY_API_DOWN: gatewayDownAfter gateway failures in a row in this process (query, refund, refund
//     query). The first success in any process closes it.
//   - GATEWAY_NO_WORKER: a payment.query job of this gateway was handed back for handbackAlertAfter because
//     the process that took it lacks the gateway. The first worker that has the gateway closes it.
// Both log ERROR alert=P1 when opened and WARN when closed.

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const (
	// gatewayDownAfter: gateway failures in a row (one process) that open GATEWAY_API_DOWN.
	gatewayDownAfter = 5
	// gatewayDownRetryEvery: while failures go on, the open is tried again every this many failures (another
	// process's success may have closed it while this process still fails).
	gatewayDownRetryEvery = 10
	// gatewayCloseCheck: a process with no failure of its own still tries to close an open GATEWAY_API_DOWN
	// (opened by another process) at most this often, so a success costs no write most of the time.
	gatewayCloseCheck = time.Minute
	// handbackAlertAfter: a job handed back this long (no running worker has its gateway) raises an alert.
	handbackAlertAfter = 30 * time.Minute
)

// JobHandbacks is dticket_payment_job_handbacks_total{op}: jobs handed back by a process that lacks the
// gateway, labelled "<PROVIDER>.<query|refund>".
var JobHandbacks CounterVec

// gatewayHealth is this process's count of gateway failures in a row, per provider.
type gatewayHealth struct {
	mu        sync.Mutex
	fails     map[Method]int
	lastClose map[Method]time.Time
}

func newGatewayHealth() *gatewayHealth {
	return &gatewayHealth{fails: map[Method]int{}, lastClose: map[Method]time.Time{}}
}

// fail counts one failure and returns the failures in a row.
func (h *gatewayHealth) fail(m Method) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fails[m]++
	return h.fails[m]
}

// ok resets the count; true when an open incident should be looked for (this process failed before, or the
// last look is older than gatewayCloseCheck).
func (h *gatewayHealth) ok(m Method, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	failed := h.fails[m] > 0
	h.fails[m] = 0
	if !failed && now.Sub(h.lastClose[m]) < gatewayCloseCheck {
		return false
	}
	h.lastClose[m] = now
	return true
}

// gatewayFailed counts a failed gateway call (metric, failures in a row) and opens GATEWAY_API_DOWN at the
// threshold. A response that does not verify is also logged at ERROR.
func (s *Service) gatewayFailed(ctx context.Context, m Method, op string, err error) {
	GatewayErrors.Add(string(m)+"."+op, 1)
	if isBadSignature(err) {
		s.log.Error("payments: gateway response signature does not verify", "provider", m, "op", op, "err", err.Error())
	}
	n := s.health.fail(m)
	if n >= gatewayDownAfter && (n-gatewayDownAfter)%gatewayDownRetryEvery == 0 {
		s.openGatewayIncident(ctx, "GATEWAY_API_DOWN", m, map[string]any{"failuresInARow": n, "lastOp": op,
			"lastError": truncate(err.Error(), 500)})
	}
}

// gatewayOK records a gateway answer: the failures in a row reset and an open GATEWAY_API_DOWN closes.
func (s *Service) gatewayOK(ctx context.Context, m Method) {
	if s.health.ok(m, s.now()) {
		s.closeGatewayIncident(ctx, "GATEWAY_API_DOWN", m, "the gateway answered")
	}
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

// closeGatewayIncident resolves the OPEN typ incident of provider m, if any.
func (s *Service) closeGatewayIncident(ctx context.Context, typ string, m Method, why string) {
	tag, err := s.pool.Exec(ctx, `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
        details = details || jsonb_build_object('resolution', jsonb_build_object('reason', $3::text, 'resolvedBy', 'system'))
      WHERE type = $1 AND status = 'OPEN' AND details->>'provider' = $2`, typ, string(m), why)
	if err != nil {
		s.log.Error("payments: gateway incident not closed", "type", typ, "provider", m, "err", err.Error())
		return
	}
	if tag.RowsAffected() > 0 {
		s.log.Warn("payments: gateway incident resolved", "type", typ, "provider", m, "reason", why)
	}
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
