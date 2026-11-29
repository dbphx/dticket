package catalogadmin

// Checkout risk flags (07 §8.1): the staff list and the two decisions on a flag. Rules only flag; staff
// dismiss (a human, the flag stops counting toward the hold block) or act (block the customer with the
// admin block flow). Paid orders are never touched here.
//
//	GET  /v1/admin/risk-flags?showId=&status=   newest first (≤ 500), each with its (customer, show) score
//	POST /v1/admin/risk-flags/{id}/dismiss      {reason?}  OPEN → DISMISSED (audited)
//	POST /v1/admin/risk-flags/{id}/action       {reason?}  block the customer, OPEN → ACTIONED (audited)

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/risk"
)

// WithRisk enables the risk-flag routes.
func (m *Module) WithRisk(s *risk.Service) *Module {
	m.risk = s
	return m
}

func (m *Module) mountRisk(r chi.Router) {
	if m.risk == nil {
		return
	}
	r.Get("/v1/admin/risk-flags", m.route(false, m.listRiskFlags))
	r.Post("/v1/admin/risk-flags/{id}/dismiss", m.route(true, m.dismissRiskFlag))
	r.Post("/v1/admin/risk-flags/{id}/action", m.route(true, m.actionRiskFlag))
}

var errFlagNotFound = fail(404, "RISK_FLAG_NOT_FOUND", "Risk flag not found.", nil)

func (m *Module) listRiskFlags(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	q := r.URL.Query()
	show, status := q.Get("showId"), q.Get("status")
	if show != "" && !uuidRe.MatchString(show) {
		return 0, nil, fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": []string{"showId: invalid format"}})
	}
	switch status {
	case "", risk.StatusOpen, risk.StatusDismissed, risk.StatusActioned:
	default:
		return 0, nil, fail(400, "VALIDATION_FAILED", "Invalid request.",
			map[string]any{"issues": []string{"status: must be OPEN, DISMISSED or ACTIONED"}})
	}
	items, err := m.risk.List(ctx, show, status)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]any{"items": items, "blockScore": m.risk.BlockScore()}, nil
}

// flagDecision reads {reason?} (plain text, ≤ 500) and the flag id.
func flagDecision(r *http.Request, body *in) (id, reason string, err error) {
	id = chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		return "", "", errFlagNotFound
	}
	body.only("reason")
	if s, _ := body.str("reason", false, true, 0, 500); s != nil {
		if !platform.PlainText(*s) {
			body.bad("reason", "must be plain text")
		} else {
			reason = *s
		}
	}
	return id, reason, nil
}

func (m *Module) riskErr(err error) error {
	switch {
	case errors.Is(err, risk.ErrNotFound):
		return errFlagNotFound
	case errors.Is(err, risk.ErrNotOpen):
		return fail(409, "RISK_FLAG_NOT_OPEN", "This flag was already decided.", nil)
	case errors.Is(err, risk.ErrCustomerGone):
		return fail(409, "CUSTOMER_NOT_FOUND", "The customer no longer exists.", nil)
	case errors.Is(err, risk.ErrIdentityUnavailable):
		m.log.Warn("risk flag action: identity unavailable", "err", err.Error())
		return fail(503, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
	}
	return err
}

func (m *Module) dismissRiskFlag(ctx context.Context, r *http.Request, staff string, body *in) (int, any, error) {
	id, reason, err := flagDecision(r, body)
	if err != nil || len(body.issues) > 0 {
		return 0, nil, err
	}
	v, err := m.risk.Dismiss(ctx, id, staff, reason)
	if err != nil {
		return 0, nil, m.riskErr(err)
	}
	return http.StatusOK, v, nil
}

func (m *Module) actionRiskFlag(ctx context.Context, r *http.Request, staff string, body *in) (int, any, error) {
	id, reason, err := flagDecision(r, body)
	if err != nil || len(body.issues) > 0 {
		return 0, nil, err
	}
	v, err := m.risk.Action(ctx, id, staff, reason)
	if err != nil {
		return 0, nil, m.riskErr(err)
	}
	return http.StatusOK, v, nil
}
