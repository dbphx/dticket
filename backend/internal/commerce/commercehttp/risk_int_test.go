//go:build int

package commercehttp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/identity/identitytest"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

var bg = context.Background()

const staff = "00000000-0000-4000-8000-0000000000a1"

type resp struct {
	code int
	body map[string]any
	raw  string
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

type env struct {
	h          http.Handler
	pool       *pgxpool.Pool
	categoryID string
	venueID    string
}

func startEnv(t *testing.T) *env {
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 8, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e := &env{pool: pool, categoryID: uuid.NewString(), venueID: uuid.NewString()}
	e.exec(t, `INSERT INTO category (id, name) VALUES ($1, 'Âm nhạc')`, e.categoryID)
	e.exec(t, `INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà thi đấu', '79')`, e.venueID)
	return e
}

func (e *env) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.pool.Exec(bg, sql, args...)
	require.NoError(t, err)
}

func (e *env) scalar(t *testing.T, sql string, args ...any) any {
	t.Helper()
	var v any
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&v))
	return v
}

// call sends JSON (body any) or a raw string with content type ct; staff "" = no X-Dev-Staff.
func (e *env) call(method, path string, body any, staffID, ct string) resp {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = strings.NewReader(string(j))
		if ct == "" {
			ct = "application/json"
		}
	}
	req := httptest.NewRequest(method, path, rd)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if staffID != "" {
		req.Header.Set("X-Dev-Staff", staffID)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func (e *env) api(method, path string, body any) resp { return e.call(method, path, body, staff, "") }

// The risk-flag backoffice is commerce's (plan services-split Task 11, moved from catalogadmin): same routes,
// same answers.
func TestAdminRiskFlags(t *testing.T) {
	e := startEnv(t)
	// "Chặn khách" goes through identity's CustomerAdminService over gRPC (caller commerce)
	rs := risk.NewService(risk.Options{Pool: e.pool, Customers: risk.GRPCBlocker{
		Client: identityv1.NewCustomerAdminServiceClient(identitytest.Start(t, e.pool.Config().ConnString(), nil, "commerce"))}})
	r := chi.NewRouter()
	New(e.pool, adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).WithRisk(rs).Mount(r)
	e.h = r

	var eventID, showID string
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ('risk-ev', 'Đêm nhạc', $1, 'BTC', 'ON_SALE') RETURNING id::text`, e.categoryID).Scan(&eventID))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`, eventID, e.venueID).Scan(&showID))
	// commerce's projection of the show (a risk flag needs a show commerce knows)
	e.exec(t, `INSERT INTO sale_event (id, status, version) VALUES ($1, 'ON_SALE', 1)`, eventID)
	e.exec(t, `INSERT INTO sale_show (id, event_id, status, starts_at) VALUES ($1, $2, 'SCHEDULED', now() + interval '30 days')`, showID, eventID)
	cid := uuid.NewString()
	e.exec(t, `INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name)
      VALUES ($1::uuid, $1::text || '@test.local', '+84' || $1::text, now(), 'Khách thử')`, cid)
	_, err := rs.Record(bg, cid, showID, nil, []risk.Hit{
		{Rule: risk.SuperhumanCheckout, Score: 40, Details: map[string]any{"gapMs": 120}},
		{Rule: risk.TypeSweep, Score: 20, Details: map[string]any{"types": 3, "qty": 1}},
		{Rule: risk.TurnstileLowScore, Score: 20, Details: map[string]any{"reason": "missing", "mode": "enforce"}},
	})
	require.NoError(t, err)

	// auth and filters
	require.Equal(t, 401, e.call("GET", "/v1/admin/risk-flags", nil, "", "").code)
	require.Equal(t, 400, e.api("GET", "/v1/admin/risk-flags?status=NOPE", nil).code)
	require.Equal(t, 400, e.api("GET", "/v1/admin/risk-flags?showId=x", nil).code)

	res := e.api("GET", "/v1/admin/risk-flags?showId="+showID+"&status=OPEN", nil)
	require.Equal(t, 200, res.code, res.raw)
	require.EqualValues(t, 80, res.body["blockScore"])
	items := res.body["items"].([]any)
	require.Len(t, items, 3)
	first := items[0].(map[string]any)
	require.EqualValues(t, 80, first["customerScore"])
	require.Equal(t, true, first["blocked"])
	require.Equal(t, cid, first["customerId"])
	ids := map[string]string{}
	for _, it := range items {
		m := it.(map[string]any)
		ids[m["rule"].(string)] = m["id"].(string)
	}

	// dismiss: JSON only, plain text reason, then 409 on a decided flag
	require.Equal(t, 415, e.call("POST", "/v1/admin/risk-flags/"+ids["TYPE_SWEEP"]+"/dismiss", "x", staff, "text/plain").code)
	bad := e.api("POST", "/v1/admin/risk-flags/"+ids["TYPE_SWEEP"]+"/dismiss", map[string]any{"reason": "<b>x</b>\u0000"})
	require.Equal(t, 400, bad.code, bad.raw)
	bad = e.api("POST", "/v1/admin/risk-flags/"+ids["TYPE_SWEEP"]+"/dismiss", map[string]any{"why": "x"})
	require.Equal(t, 400, bad.code, bad.raw)
	d := e.api("POST", "/v1/admin/risk-flags/"+ids["TYPE_SWEEP"]+"/dismiss", map[string]any{"reason": "người thật"})
	require.Equal(t, 200, d.code, d.raw)
	require.Equal(t, "DISMISSED", d.body["status"])
	require.EqualValues(t, 60, d.body["customerScore"])
	require.Equal(t, false, d.body["blocked"])
	again := e.api("POST", "/v1/admin/risk-flags/"+ids["TYPE_SWEEP"]+"/dismiss", nil)
	require.Equal(t, 409, again.code, again.raw)
	require.Equal(t, "RISK_FLAG_NOT_OPEN", again.errCode())
	nf := e.api("POST", "/v1/admin/risk-flags/"+uuid.NewString()+"/dismiss", nil)
	require.Equal(t, 404, nf.code)
	require.Equal(t, "RISK_FLAG_NOT_FOUND", nf.errCode())
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'RISK_FLAG_DISMISS' AND target = $1 AND actor = $2`,
		ids["TYPE_SWEEP"], staff))

	// action: blocks the customer through identity (its own CUSTOMER_BLOCK in identity.audit_log, commerce's here)
	a := e.api("POST", "/v1/admin/risk-flags/"+ids["SUPERHUMAN_CHECKOUT"]+"/action", map[string]any{"reason": "bot"})
	require.Equal(t, 200, a.code, a.raw)
	require.Equal(t, "ACTIONED", a.body["status"])
	require.Equal(t, "locked", a.body["customerStatus"])
	require.Equal(t, "locked", e.scalar(t, `SELECT status FROM identity.customer WHERE id = $1`, cid))
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'CUSTOMER_BLOCK' AND target = $1`, cid))
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM identity.audit_log WHERE action = 'CUSTOMER_BLOCK' AND target = $1 AND actor = $2`, cid, staff))

	// status filter
	res = e.api("GET", "/v1/admin/risk-flags?status=OPEN", nil)
	require.Equal(t, 200, res.code)
	require.Len(t, res.body["items"].([]any), 1)
}
