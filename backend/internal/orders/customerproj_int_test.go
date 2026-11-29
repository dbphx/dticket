//go:build int

package orders

import (
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
)

// projection env: the default show with the gate OFF, the module on a ProjectionSource whose fallback is
// e.profiles (identity's ProfileService over the same database).
func projectionEnv(t *testing.T) (*env, *ProjectionSource) {
	t.Helper()
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	src := &ProjectionSource{Pool: e.pool, Profiles: e.profiles}
	e.useSource(src)
	return e, src
}

func (e *env) useSource(src CustomerSource) {
	e.h = api.NewServer(api.Deps{Orders: New(e.svc, e.auth, e.guard).WithCustomerSource(src)})
}

// tokenCV mints a buyer token with the cv claim (0 = no claim, as tokens minted before it existed).
func (e *env) tokenCV(t *testing.T, cid string, cv int64) buyerT {
	t.Helper()
	now := time.Now().Unix()
	c := jwt.MapClaims{"phone_verified": true, "blocked": false, "iss": "mock-identity", "aud": "dticket", "sub": cid, "iat": now, "exp": now + 900}
	if cv > 0 {
		c["cv"] = cv
	}
	return buyerT{cid: cid, auth: "Bearer " + e.identity.sign(t, c)}
}

// newCustomer inserts a phone-verified customer at state version v (the customer row is identity's: what
// GetBuyerProfile answers).
func (e *env) newCustomer(t *testing.T, v int64) string {
	t.Helper()
	cid := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name, state_version)
      VALUES ($1::uuid, $1::text || '@test.local', '+84' || $1::text, now(), 'Khách thử', $2)`, cid, v)
	require.NoError(t, err)
	return cid
}

type projRow struct {
	status   string
	verified bool
	name     *string
	version  int64
}

func (e *env) projRow(t *testing.T, cid string) (projRow, bool) {
	t.Helper()
	var r projRow
	err := e.pool.QueryRow(bg, `SELECT status, phone_verified, full_name, version FROM commerce.customer_proj WHERE customer_id = $1`, cid).
		Scan(&r.status, &r.verified, &r.name, &r.version)
	if err != nil {
		return projRow{}, false
	}
	return r, true
}

func (e *env) setProj(t *testing.T, cid, status string, verified bool, version int64) {
	t.Helper()
	applied, err := ApplyCustomerState(bg, e.pool, &eventsv1.CustomerState{CustomerId: cid, Status: status, PhoneVerified: verified,
		FullName: "Tên cũ", Email: "cu@example.com", Phone: "+84900000000", Version: version})
	require.NoError(t, err)
	require.True(t, applied)
}

func created(t *testing.T, r *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, 201, r.Code, r.Body.String())
}

// No projection row yet (the state event has not arrived): one GetBuyerProfile, counted, its answer stored
// in the projection; the next read is local. identity unreachable on a fallback: 503, no order, no hold.
func TestProjectionMissFallsBackToGRPC(t *testing.T) {
	e, src := projectionEnv(t)
	cid := e.newCustomer(t, 1)
	_, ok := e.projRow(t, cid)
	require.False(t, ok)

	before := ProjectionFallbacks()
	created(t, e.create(e.tokenCV(t, cid, 0), "k1", gaBody(e.show, 1)))
	require.Equal(t, before+1, ProjectionFallbacks(), "dticket_customer_proj_fallback_total +1")
	row, ok := e.projRow(t, cid)
	require.True(t, ok, "the fallback answer is upserted into the projection")
	require.Equal(t, projRow{status: "active", verified: true, name: row.name, version: 1}, row)
	require.Equal(t, "Khách thử", *row.name)
	var email string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT buyer_email FROM orders WHERE customer_id = $1`, cid).Scan(&email))
	require.Equal(t, cid+"@test.local", email, "the buyer snapshot comes from the fallback answer")

	// now a projection hit: no gRPC
	_, st, err := src.Get(bg, cid, 1)
	require.NoError(t, err)
	require.Equal(t, CustomerStatus{Status: "active", PhoneVerified: true}, st)
	require.Equal(t, before+1, ProjectionFallbacks())

	// an unknown customer: identity says NOT_FOUND → PHONE_NOT_VERIFIED as before, nothing stored
	ghost := uuid.NewString()
	r := e.create(e.tokenCV(t, ghost, 0), "k2", gaBody(e.show, 1))
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, "PHONE_NOT_VERIFIED", errOf(t, r).Error.Code)
	_, ok = e.projRow(t, ghost)
	require.False(t, ok)

	// identity unreachable: fail closed, within the deadline
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	dead := ln.Addr().String()
	require.NoError(t, ln.Close())
	e.useSource(&ProjectionSource{Pool: e.pool, Profiles: dialProfiles(t, dead)})
	other := e.newCustomer(t, 1)
	t0 := time.Now()
	r = e.create(e.tokenCV(t, other, 0), "k3", gaBody(e.show, 1))
	require.Less(t, time.Since(t0), 2*time.Second)
	require.Equal(t, 503, r.Code, r.Body.String())
	require.Equal(t, "SERVICE_UNAVAILABLE", errOf(t, r).Error.Code)
	require.Equal(t, "1", r.Header().Get("Retry-After"))
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, other))
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, other))
}

// A projection row older than the token (v3 while the token was minted at cv 4: the buyer changed something
// the event has not delivered yet) is not trusted: identity answers and the row moves to v4. At the token's
// version the row is used as it is.
func TestStaleProjectionUsesTokenVersion(t *testing.T) {
	e, src := projectionEnv(t)
	cid := e.newCustomer(t, 4)            // identity: phone verified, version 4
	e.setProj(t, cid, "active", false, 3) // the projection still says: not verified, version 3

	// cv 3: the row is current for this token → PHONE_NOT_VERIFIED from the projection, no fallback
	before := ProjectionFallbacks()
	_, st, err := src.Get(bg, cid, 3)
	require.NoError(t, err)
	require.False(t, st.PhoneVerified)
	require.Equal(t, before, ProjectionFallbacks())

	// cv 4: stale → GetBuyerProfile → verified, order created, projection at v4
	created(t, e.create(e.tokenCV(t, cid, 4), "k1", gaBody(e.show, 1)))
	require.Equal(t, before+1, ProjectionFallbacks())
	row, ok := e.projRow(t, cid)
	require.True(t, ok)
	require.EqualValues(t, 4, row.version)
	require.True(t, row.verified)
	require.Equal(t, "Khách thử", *row.name)

	// a late event of the older version changes nothing (version guard)
	applied, err := ApplyCustomerState(bg, e.pool, &eventsv1.CustomerState{CustomerId: cid, Status: "active", Version: 3})
	require.NoError(t, err)
	require.False(t, applied)
}

// A block in the projection refuses the order (ACCOUNT_BLOCKED, not PHONE_NOT_VERIFIED), from the local row:
// no fallback, nothing held.
func TestBlockedInProjectionRefuses(t *testing.T) {
	e, _ := projectionEnv(t)
	cid := e.newCustomer(t, 2)
	e.setProj(t, cid, "locked", true, 2)
	before := ProjectionFallbacks()
	for _, cv := range []int64{0, 2} { // old tokens without cv, and a token at the row's version
		r := e.create(e.tokenCV(t, cid, cv), uuid.NewString(), gaBody(e.show, 1))
		require.Equal(t, 403, r.Code, r.Body.String())
		require.Equal(t, "ACCOUNT_BLOCKED", errOf(t, r).Error.Code)
	}
	require.Equal(t, before, ProjectionFallbacks())
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, cid))
}

// An unverified phone in the projection refuses the order (PHONE_NOT_VERIFIED) from the local row, even
// though the token's phone_verified claim says true.
func TestPhoneNotVerifiedFromProjection(t *testing.T) {
	e, _ := projectionEnv(t)
	cid := e.newCustomer(t, 2)
	e.setProj(t, cid, "active", false, 2)
	before := ProjectionFallbacks()
	r := e.create(e.tokenCV(t, cid, 2), "k1", gaBody(e.show, 1))
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, "PHONE_NOT_VERIFIED", errOf(t, r).Error.Code)
	require.Equal(t, before, ProjectionFallbacks())
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, cid))
}
