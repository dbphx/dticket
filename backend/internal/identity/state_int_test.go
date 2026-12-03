//go:build int

// External test package: it drives identity through its exported surface (HTTP routes, Admin, gRPC).
package identity_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

var ctx = context.Background()

type stateEnv struct {
	pool *pgxpool.Pool
	rdb  *redis.Client
	h    http.Handler
	purl string // the owner's URL (search_path public)
}

func startStateEnv(t *testing.T) *stateEnv {
	t.Helper()
	var rurl, purl string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rurl = testkit.StartRedis(t) }()
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	wg.Wait()
	if rurl == "" || purl == "" {
		t.FailNow()
	}
	rdb, err := platform.NewRedis(rurl, platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	iurl, err := platform.WithSearchPath(purl, identity.Schema) // identity's pool: its own schema (00022)
	require.NoError(t, err)
	pool, err := platform.NewPGPool(ctx, iurl, 30, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	signer, err := identity.GenerateSigner("idk-1", "dticket-identity", "web")
	require.NoError(t, err)
	log := slog.New(slog.DiscardHandler)
	m := identity.New(identity.Options{Pool: pool, Redis: rdb, Signer: signer, Pepper: "test-pepper", Dev: true, OtpMode: "log", Log: log})
	m.WithAuth(api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: "dticket-identity", Audience: "web", Keys: m.Keys, Log: log}).Middleware)
	r := chi.NewRouter()
	m.Mount(r)
	return &stateEnv{pool: pool, rdb: rdb, h: r, purl: purl}
}

func (e *stateEnv) do(t *testing.T, method, path string, body any, bearer string) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "state-test")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	require.Less(t, rec.Code, 300, "%s %s → %d %s", method, path, rec.Code, rec.Body.String())
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

// login signs in by OTP over SMS: the access token and the customer id.
func (e *stateEnv) login(t *testing.T, phone string) (token, cid string) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(ctx).Err()) // the per-destination OTP limits of earlier logins
	e.do(t, "POST", "/v1/auth/otp/request", map[string]any{"channel": "sms", "destination": phone, "purpose": "login"}, "")
	last := e.do(t, "GET", "/dev/otp/last?destination="+strings.ReplaceAll(phone, "+", "%2B"), nil, "")
	v := e.do(t, "POST", "/v1/auth/otp/verify", map[string]any{"challengeId": last["challengeId"], "code": last["code"]}, "")
	return v["accessToken"].(string), v["customer"].(map[string]any)["id"].(string)
}

// states are the customer's identity.customer.state outbox rows in seq order.
func (e *stateEnv) states(t *testing.T, cid string) []*eventsv1.CustomerState {
	t.Helper()
	rows, err := e.pool.Query(ctx, `SELECT payload::text, aggregate FROM outbox WHERE type = 'identity.customer.state' AND key = $1 ORDER BY seq`, cid)
	require.NoError(t, err)
	defer rows.Close()
	var out []*eventsv1.CustomerState
	for rows.Next() {
		var raw, agg string
		require.NoError(t, rows.Scan(&raw, &agg))
		require.Equal(t, "customer", agg)
		st := &eventsv1.CustomerState{}
		require.NoError(t, protojson.Unmarshal([]byte(raw), st), raw)
		out = append(out, st)
	}
	require.NoError(t, rows.Err())
	return out
}

func (e *stateEnv) version(t *testing.T, cid string) int64 {
	t.Helper()
	var v int64
	err := e.pool.QueryRow(ctx, `SELECT state_version FROM customer WHERE id = $1`, cid).Scan(&v)
	if err != nil {
		return 0 // not created yet
	}
	return v
}

// cv is the access token's cv claim (0 when absent).
func cv(t *testing.T, token string) int64 {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var c struct {
		CV int64 `json:"cv"`
	}
	require.NoError(t, json.Unmarshal(raw, &c))
	return c.CV
}

// Every customer write path emits exactly one identity.customer.state in its transaction, with the version
// it bumped to (+1) and the row as it is after the write; a token minted after the write carries that
// version as cv.
func TestEveryCustomerWriteEmitsState(t *testing.T) {
	e := startStateEnv(t)
	admin := &identity.Admin{Pool: e.pool, Redis: e.rdb}

	// a buyer signed in by OTP, no password yet (the later paths write to it)
	token, cid := e.login(t, "+84912000001")
	devID := uuid.NewString()

	type path struct {
		name  string
		cid   string
		write func(t *testing.T) (token string) // the token minted by the write, if any
		check func(t *testing.T, st *eventsv1.CustomerState)
	}
	paths := []path{
		{name: "OTP upsert (new customer)", cid: "", write: nil},
		{name: "/dev/token (new customer)", cid: devID, write: func(t *testing.T) string {
			return e.do(t, "POST", "/dev/token", map[string]any{"customerId": devID, "phoneVerified": true}, "")["accessToken"].(string)
		}, check: func(t *testing.T, st *eventsv1.CustomerState) {
			require.Equal(t, "Dev buyer", st.GetFullName())
			require.True(t, st.GetPhoneVerified())
			require.Equal(t, identity.DevPhone(devID), st.GetPhone())
		}},
		{name: "PATCH /v1/me", cid: cid, write: func(t *testing.T) string {
			e.do(t, "PATCH", "/v1/me", map[string]any{"fullName": "Lê Minh", "email": "lien.he@example.com"}, token)
			return ""
		}, check: func(t *testing.T, st *eventsv1.CustomerState) {
			require.Equal(t, "Lê Minh", st.GetFullName())
			require.Equal(t, "lien.he@example.com", st.GetEmail(), "the ticket address: the contact e-mail")
		}},
		{name: "PUT /v1/me/password", cid: cid, write: func(t *testing.T) string {
			e.do(t, "PUT", "/v1/me/password", map[string]any{"newPassword": "matkhau123"}, token)
			return ""
		}},
		{name: "PUT /v1/me/account", cid: uuid.Nil.String(), write: nil}, // filled below (a buyer without a password)
		{name: "block", cid: cid, write: func(t *testing.T) string {
			_, err := admin.Block(ctx, cid, "test", uuid.NewString())
			require.NoError(t, err)
			return ""
		}, check: func(t *testing.T, st *eventsv1.CustomerState) { require.Equal(t, "locked", st.GetStatus()) }},
		{name: "unblock", cid: cid, write: func(t *testing.T) string {
			_, err := admin.Unblock(ctx, cid, "", "test", uuid.NewString())
			require.NoError(t, err)
			return ""
		}, check: func(t *testing.T, st *eventsv1.CustomerState) { require.Equal(t, "active", st.GetStatus()) }},
	}
	// PUT /v1/me/account needs a customer without username / password
	accToken, accID := e.login(t, "+84912000002")
	paths[4] = path{name: "PUT /v1/me/account", cid: accID, write: func(t *testing.T) string {
		e.do(t, "PUT", "/v1/me/account", map[string]any{"username": "minh.le", "password": "matkhau123", "fullName": "Lê Minh"}, accToken)
		return ""
	}, check: func(t *testing.T, st *eventsv1.CustomerState) { require.Equal(t, "Lê Minh", st.GetFullName()) }}

	// the OTP path was the login above: its customer was created with state version 1 and one event, and
	// the login's token carries cv 1
	st := e.states(t, cid)
	require.Len(t, st, 1, "OTP upsert of a new customer")
	require.EqualValues(t, 1, st[0].GetVersion())
	require.Equal(t, "+84912000001", st[0].GetPhone())
	require.True(t, st[0].GetPhoneVerified())
	require.Equal(t, "active", st[0].GetStatus())
	require.EqualValues(t, 1, cv(t, token))
	require.EqualValues(t, 1, e.version(t, cid))
	// a later login that changes nothing of the state writes no event; its token carries the current version
	again, _ := e.login(t, "+84912000001")
	require.Len(t, e.states(t, cid), 1, "a login of a verified customer is not a state change")
	require.EqualValues(t, 1, cv(t, again))

	for _, p := range paths[1:] {
		t.Run(p.name, func(t *testing.T) {
			before := e.version(t, p.cid)
			n := len(e.states(t, p.cid))
			minted := p.write(t)
			after := e.version(t, p.cid)
			require.Equal(t, before+1, after, "version +1")
			got := e.states(t, p.cid)
			require.Len(t, got, n+1, "exactly one state row")
			last := got[len(got)-1]
			require.Equal(t, p.cid, last.GetCustomerId())
			require.Equal(t, after, last.GetVersion())
			cur, err := identity.LoadState(ctx, e.pool, p.cid)
			require.NoError(t, err)
			require.True(t, protoEqual(cur, last), "the event is the row after the write: %v vs %v", cur, last)
			if minted != "" {
				require.Equal(t, after, cv(t, minted), "the token minted by the write carries its version")
			}
			if p.check != nil {
				p.check(t, last)
			}
		})
	}

	// the backfill writes one row per customer at its current version (no bump)
	vBefore := e.version(t, cid)
	n, err := identity.BackfillState(ctx, e.pool, 2, nil)
	require.NoError(t, err)
	var customers int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM customer`).Scan(&customers))
	require.Equal(t, customers, n)
	require.Equal(t, vBefore, e.version(t, cid))
	all := e.states(t, cid)
	require.Equal(t, vBefore, all[len(all)-1].GetVersion())
}

func protoEqual(a, b *eventsv1.CustomerState) bool {
	x, _ := protojson.Marshal(a)
	y, _ := protojson.Marshal(b)
	return string(x) == string(y)
}

// Concurrent writes of one customer: its state rows, in outbox seq order (the order the relay publishes and
// the projection applies), carry the versions 1, 2, …, N without gap or inversion, and the last one is the
// row as it ended.
func TestStateOrderPerCustomer(t *testing.T) {
	e := startStateEnv(t)
	token, cid := e.login(t, "+84912000003")
	const writers = 24
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			e.do(t, "PATCH", "/v1/me", map[string]any{"fullName": fmt.Sprintf("Người mua %02d", i)}, token)
		}()
	}
	close(start)
	wg.Wait()
	got := e.states(t, cid)
	require.Len(t, got, writers+1)
	for i, st := range got {
		require.EqualValues(t, i+1, st.GetVersion(), "seq order = version order")
	}
	cur, err := identity.LoadState(ctx, e.pool, cid)
	require.NoError(t, err)
	require.True(t, protoEqual(cur, got[len(got)-1]), "the last state is the final row")
	require.EqualValues(t, writers+1, cur.GetVersion())
}
