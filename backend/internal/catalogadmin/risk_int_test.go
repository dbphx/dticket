//go:build int

package catalogadmin

import (
	"log/slog"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/identity/identitytest"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/wr/adapters"
)

func TestAdminRiskFlags(t *testing.T) {
	e := startEnv(t)
	// "Chặn khách" goes through identity's CustomerAdminService over gRPC (caller commerce)
	rs := risk.NewService(risk.Options{Pool: e.pool, Customers: risk.GRPCBlocker{
		Client: identityv1.NewCustomerAdminServiceClient(identitytest.Start(t, e.pool.Config().ConnString(), nil, "commerce"))}})
	r := chi.NewRouter()
	New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).WithRisk(rs).Mount(r)
	e.h = r

	var eventID, showID string
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ('risk-ev', 'Đêm nhạc', $1, 'BTC', 'ON_SALE') RETURNING id::text`, e.categoryID).Scan(&eventID))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`, eventID, e.venueID).Scan(&showID))
	cid := uuid.NewString()
	e.exec(`INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name)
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
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'RISK_FLAG_DISMISS' AND target = $1 AND actor = $2`,
		ids["TYPE_SWEEP"], staff))

	// action: blocks the customer through identity (its own CUSTOMER_BLOCK in identity.audit_log, commerce's here)
	a := e.api("POST", "/v1/admin/risk-flags/"+ids["SUPERHUMAN_CHECKOUT"]+"/action", map[string]any{"reason": "bot"})
	require.Equal(t, 200, a.code, a.raw)
	require.Equal(t, "ACTIONED", a.body["status"])
	require.Equal(t, "locked", a.body["customerStatus"])
	require.Equal(t, "locked", e.scalar(`SELECT status FROM identity.customer WHERE id = $1`, cid))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CUSTOMER_BLOCK' AND target = $1`, cid))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM identity.audit_log WHERE action = 'CUSTOMER_BLOCK' AND target = $1 AND actor = $2`, cid, staff))

	// status filter
	res = e.api("GET", "/v1/admin/risk-flags?status=OPEN", nil)
	require.Equal(t, 200, res.code)
	require.Len(t, res.body["items"].([]any), 1)
}
