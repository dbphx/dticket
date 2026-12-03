//go:build int

package httpapi

// Shared setup for the HTTP int tests (port of apps/queue/test/http/helpers.ts + the controller/redis/pg
// test helpers it builds on): real Redis + PG (testkit), an in-process mock identity, and the server built
// as cmd/queue builds it. The spy* wrappers stand in for vitest's vi.spyOn.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/dticket/backend/internal/blocklist"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/identity/identitytest"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/keys"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

var bg = context.Background()

func i64(v int64) *int64 { return &v }

// ---------- mock identity (tools/mock-identity /dev/token) ----------

type mockIdentity struct {
	srv  *httptest.Server
	priv ed25519.PrivateKey
	kid  string
}

func startMockIdentity(t *testing.T) *mockIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	m := &mockIdentity{priv: priv, kid: "mock-1"}
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": m.kid, "alg": "EdDSA", "use": "sig",
	}}})
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(jwks)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

type tokenOpts struct {
	customerID       string
	phoneVerified    *bool
	blocked          bool
	accountCreatedAt *int64
}

func (m *mockIdentity) token(t *testing.T, o tokenOpts) (cid, auth string) {
	t.Helper()
	cid = o.customerID
	if cid == "" {
		cid = uuid.NewString()
	}
	pv := true
	if o.phoneVerified != nil {
		pv = *o.phoneVerified
	}
	now := time.Now().Unix()
	claims := jwt.MapClaims{
		"phone_verified": pv, "blocked": o.blocked, "iss": "mock-identity", "aud": "dticket", "sub": cid,
		"iat": now, "exp": now + 900,
	}
	if o.accountCreatedAt != nil {
		claims["account_created_at"] = *o.accountCreatedAt
	}
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tk.Header["kid"] = m.kid
	s, err := tk.SignedString(m.priv)
	require.NoError(t, err)
	return cid, "Bearer " + s
}

// ---------- env ----------

type env struct {
	rdb    *redis.Client
	st     *store.Store
	k      core.Keys
	pool   *pgxpool.Pool
	repo   *pg.Repo
	ring   core.TicketKeyring
	signer *keys.AdmissionSigner
	idp    *mockIdentity
}

func startEnv(t *testing.T) *env {
	t.Helper()
	rdb, err := platform.NewRedis(testkit.StartRedis(t), platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	// the queue's search_path (its tables first); the outbox rollback's cursor table from its ops script
	purl := testkit.StartPG(t)
	testkit.ApplyOps(t, purl, "grant-commerce-outbox-to-wr.sql")
	pool, err := platform.NewPGPool(bg, testkit.WaitingRoomURL(t, purl), 25, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	k1, k2 := make([]byte, 32), make([]byte, 32)
	_, _ = rand.Read(k1)
	_, _ = rand.Read(k2)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := keys.NewAdmissionSigner([]keys.AdmissionKey{{Kid: "wra-1", PrivateJWK: keys.JWK{
		Kty: "OKP", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)),
		D: base64.RawURLEncoding.EncodeToString(priv.Seed()),
	}}}, "wra-1")
	require.NoError(t, err)
	return &env{
		rdb: rdb, st: store.New(rdb, "main"), k: core.NewKeys("main"), pool: pool, repo: pg.NewRepo(pool),
		ring: core.TicketKeyring{ActiveKid: "wrt-1", Keys: map[string][]byte{"wrt-1": k1, "wrt-old": k2},
			Compromised: map[string]bool{"wrt-old": true}},
		signer: signer, idp: startMockIdentity(t),
	}
}

// reset: empty Redis (with a boot key, so recovery is not needed) and empty tables.
func (e *env) reset(t *testing.T) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	require.NoError(t, e.rdb.Set(bg, e.k.Boot, "test-boot", 0).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
      waiting_room_serving_log, waiting_room_open_batch, waiting_room_flag, audit_log,
      outbox, commerce.outbox, waiting_room_outbox_cursor, waiting_room_session CASCADE`)
	require.NoError(t, err)
}

const minute = int64(60_000)

var t0 = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC).UnixMilli()

func (e *env) insertSession(t *testing.T, state string, epoch int64) string {
	t.Helper()
	id := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session
       (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
        auto_brake, hard_pause, message_vi, message_en, created_by)
     VALUES ($1,'main',$2,$3,$4,$5,NULL,70,NULL,NULL,true,false,NULL,NULL,$6)`,
		id, epoch, state, time.UnixMilli(t0-15*minute), time.UnixMilli(t0), uuid.NewString())
	require.NoError(t, err)
	return id
}

func defaultCfg() store.WrCfg {
	return store.WrCfg{
		State: core.StateActive, SessionID: "s1", Epoch: 7, Gen: 1, Version: 1,
		Rate: 70, Burst: 140, MaxActive: 21000, HoldRate: 150, HoldBudget: 6,
		AdmissionTtlS: 900, RedeemWindowS: 600, BrakeFactor: 1, AutoBrake: true,
		RequirePhoneVerified: true, TurnstileMode: "managed",
		OpensAt: 1_763_640_000_000, PrequeueAt: 1_763_639_100_000,
	}
}

// seed: PG session + Redis cfg (sessionId linked) + boot. Returns the session id.
func (e *env) seed(t *testing.T, pgState string, mods ...func(*store.WrCfg)) string {
	t.Helper()
	e.reset(t)
	if pgState == "" {
		pgState = "ACTIVE"
	}
	c := defaultCfg()
	for _, m := range mods {
		m(&c)
	}
	sid := e.insertSession(t, pgState, c.Epoch)
	c.SessionID = sid
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, store.CfgToHash(c)).Err())
	require.NoError(t, e.rdb.Set(bg, e.k.Ceiling, 1_000_000, 0).Err())
	return sid
}

func withState(s core.WrState) func(*store.WrCfg) { return func(c *store.WrCfg) { c.State = s } }

func (e *env) patchCfg(t *testing.T, kv ...any) {
	t.Helper()
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, kv...).Err())
}
func (e *env) setNum(t *testing.T, key string, n int64) {
	t.Helper()
	require.NoError(t, e.rdb.Set(bg, key, n, 0).Err())
}
func (e *env) setServing(t *testing.T, n int64)     { e.setNum(t, e.k.Serving, n) }
func (e *env) setCeiling(t *testing.T, n int64)     { e.setNum(t, e.k.Ceiling, n) }
func (e *env) setActiveClock(t *testing.T, n int64) { e.setNum(t, e.k.ActiveClock, n) }
func (e *env) addPassed(t *testing.T, activeClockMs, serving int64) {
	t.Helper()
	require.NoError(t, e.rdb.ZAdd(bg, e.k.Passed, redis.Z{Score: float64(serving), Member: fmt.Sprintf("%016d", activeClockMs)}).Err())
}
func (e *env) revokeCid(t *testing.T, cid string) {
	t.Helper()
	require.NoError(t, e.rdb.Set(bg, e.k.RvCid(cid), "1", time.Hour).Err())
}
func (e *env) putEntry(t *testing.T, cid string, en store.Entry) {
	t.Helper()
	if en.Status == "" {
		en.Status = core.EntryWaiting
	}
	require.NoError(t, e.rdb.Del(bg, e.k.Entry(cid)).Err())
	require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), store.EntryToHash(en)).Err())
	require.NoError(t, e.rdb.Expire(bg, e.k.Entry(cid), 86_400*time.Second).Err())
}
func (e *env) entry(t *testing.T, cid string) *store.Entry {
	t.Helper()
	en, err := e.st.GetEntry(bg, cid)
	require.NoError(t, err)
	return en
}
func (e *env) ticketRow(t *testing.T, sid, cid string) *pg.TicketRow {
	t.Helper()
	r, err := e.repo.Ticket(bg, sid, cid)
	require.NoError(t, err)
	return r
}
func (e *env) activeMembers(t *testing.T) []string {
	t.Helper()
	m, err := e.rdb.ZRange(bg, e.k.Active, 0, -1).Result()
	require.NoError(t, err)
	return m
}

type admRow struct {
	jti, sessionID, kid, token string
	seq                        int64
}

func (e *env) admissionRows(t *testing.T, cid string) []admRow {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT jti::text, session_id::text, kid, token, seq FROM waiting_room_admission WHERE customer_id = $1`, cid)
	require.NoError(t, err)
	defer rows.Close()
	var out []admRow
	for rows.Next() {
		var r admRow
		require.NoError(t, rows.Scan(&r.jti, &r.sessionID, &r.kid, &r.token, &r.seq))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func (e *env) pgAdmission(t *testing.T, sid, cid string, seq int64, mod func(*pg.AdmissionRow)) string {
	t.Helper()
	jti := uuid.NewString()
	a := pg.AdmissionRow{JTI: jti, SessionID: sid, CustomerID: cid, Seq: seq, KID: "wra-1", Token: "tok-" + jti,
		RedeemedAt: time.Now(), ExpiresAt: time.Now().Add(600 * time.Second)}
	if mod != nil {
		mod(&a)
	}
	require.NoError(t, e.repo.InsertAdmission(bg, a))
	return jti
}

func (e *env) upsertTicket(t *testing.T, sid, cid string, seq int64) {
	t.Helper()
	now := time.Now()
	require.NoError(t, e.repo.UpsertTicketsSync(bg, sid, []pg.TicketRow{{CustomerID: cid, Seq: &seq, Status: core.EntryWaiting, JoinedAt: now, UpdatedAt: now}}))
}

func (e *env) token(t *testing.T) (cid, auth string) { return e.idp.token(t, tokenOpts{}) }

type ticketOver struct {
	ep  *int64
	kid string
	qid string
}

func (e *env) ticketFor(t *testing.T, cid string, seq *int64, o ticketOver) string {
	t.Helper()
	ep := int64(7)
	if o.ep != nil {
		ep = *o.ep
	}
	kid, qid := "wrt-1", "main"
	if o.kid != "" {
		kid = o.kid
	}
	if o.qid != "" {
		qid = o.qid
	}
	ring := e.ring
	ring.Compromised = map[string]bool{}
	s, err := core.SignTicket(core.TicketPayload{V: 1, Kid: kid, Qid: qid, Ep: ep, Cid: cid, Seq: seq, Iat: time.Now().Unix()}, ring)
	require.NoError(t, err)
	return s
}

// ---------- spies (vi.spyOn) ----------

type spyStore struct {
	Store
	readCfg           func(context.Context) (*store.WrCfg, error)
	redeem            func(ctx context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error)
	commitAdmission   func(ctx context.Context, cid, jti, jwt string) (bool, error)
	rollbackAdmission func(ctx context.Context, cid, jti string) (bool, error)
	commitCalls       atomic.Int32
}

func (s *spyStore) ReadCfg(ctx context.Context) (*store.WrCfg, error) {
	if f := s.readCfg; f != nil {
		return f(ctx)
	}
	return s.Store.ReadCfg(ctx)
}
func (s *spyStore) Redeem(ctx context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error) {
	if f := s.redeem; f != nil {
		return f(ctx, cid, seq, jti)
	}
	return s.Store.Redeem(ctx, cid, seq, jti)
}
func (s *spyStore) CommitAdmission(ctx context.Context, cid, jti, jwt string) (bool, error) {
	s.commitCalls.Add(1)
	if f := s.commitAdmission; f != nil {
		return f(ctx, cid, jti, jwt)
	}
	return s.Store.CommitAdmission(ctx, cid, jti, jwt)
}
func (s *spyStore) RollbackAdmission(ctx context.Context, cid, jti string) (bool, error) {
	if f := s.rollbackAdmission; f != nil {
		return f(ctx, cid, jti)
	}
	return s.Store.RollbackAdmission(ctx, cid, jti)
}

type spyRepo struct {
	Repo
	insertAdmission func(ctx context.Context, a pg.AdmissionRow) error
}

func (r *spyRepo) InsertAdmission(ctx context.Context, a pg.AdmissionRow) error {
	if f := r.insertAdmission; f != nil {
		return f(ctx, a)
	}
	return r.Repo.InsertAdmission(ctx, a)
}

type spySigner struct {
	Signer
	sign func(ctx context.Context, c keys.AdmissionClaims) (string, error)
}

func (s *spySigner) Sign(ctx context.Context, c keys.AdmissionClaims) (string, error) {
	if f := s.sign; f != nil {
		return f(ctx, c)
	}
	return s.Signer.Sign(ctx, c)
}

type spyWriter struct {
	*pg.TicketWriter
	mu      sync.Mutex
	enqueue func(sid string, row pg.TicketRow) error
	calls   []pg.TicketRow
}

func (w *spyWriter) Enqueue(sid string, row pg.TicketRow) error {
	w.mu.Lock()
	f := w.enqueue
	w.calls = append(w.calls, row)
	w.mu.Unlock()
	if f != nil {
		return f(sid, row)
	}
	return w.TicketWriter.Enqueue(sid, row)
}

// firstOnly is true for the first call only (vitest mock*Once).
func firstOnly() func() bool {
	var n atomic.Int32
	return func() bool { return n.Add(1) == 1 }
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mustPub(t *testing.T, x string) ed25519.PublicKey {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(x)
	require.NoError(t, err)
	return ed25519.PublicKey(b)
}

// ---------- logs ----------

type logLine struct {
	level slog.Level
	msg   string
}

type logCapture struct {
	mu    sync.Mutex
	lines []logLine
}

func (c *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *logCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, logLine{r.Level, r.Message})
	return nil
}
func (c *logCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *logCapture) WithGroup(string) slog.Handler      { return c }
func (c *logCapture) has(level slog.Level, msg string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lines {
		if l.level == level && l.msg == msg {
			return true
		}
	}
	return false
}

// ---------- app ----------

type app struct {
	srv     *Server
	deps    Deps
	st      *spyStore
	repo    *spyRepo
	signer  *spySigner
	writer  *spyWriter
	metrics *adapters.DevMetrics
	logs    *logCapture
	closed  bool
}

// makeApp builds the server as cmd/queue does (writer interval 1 h, lag interval 1 h unless overridden).
// Closed at the end of the test (TS afterEach app.close()).
func (e *env) makeApp(t *testing.T, over func(*Deps)) *app {
	t.Helper()
	ad, err := adapters.New(map[string]string{"APP_ENV": "test", "IDENTITY_JWKS_URL": e.idp.srv.URL})
	require.NoError(t, err)
	logs := &logCapture{}
	log := slog.New(logs)
	a := &app{
		st:      &spyStore{Store: e.st},
		repo:    &spyRepo{Repo: e.repo},
		signer:  &spySigner{Signer: NewSigner(e.signer)},
		writer:  &spyWriter{TicketWriter: pg.NewTicketWriter(e.repo, log, pg.WithInterval(time.Hour))},
		metrics: ad.Metrics.(*adapters.DevMetrics),
		logs:    logs,
	}
	d := Deps{
		Redis: e.rdb, Store: a.st, Repo: a.repo, Ring: e.ring, Signer: a.signer, Adapters: ad, Writer: a.writer,
		Restorer: controller.NewEntryRestorer(e.st, NewDeadlineRepo(e.repo, 0), nil), InternalToken: "itok", NodeEnv: "test",
		// a.repo (the spy) has no restorer reads: other queues restore through e.repo, as cmd/queue does
		RestorerFor: func(_ string, st *store.Store) EntryRestorer {
			return controller.NewEntryRestorer(st, NewDeadlineRepo(e.repo, 0), nil)
		},
		InstanceID: "http-test", Qid: "main", WriterLagInterval: time.Hour, Log: log,
		AdminRepo: e.repo, AdminStore: e.st,
		Blocked: blocklist.New(blocklist.Options{Redis: e.rdb, Pool: e.pool}).Blocked,
		// identity's CustomerAdminService over real gRPC (caller waiting-room), on the same database
		Customers: admin.GRPCCustomers{Client: identityv1.NewCustomerAdminServiceClient(
			identitytest.Start(t, e.pool.Config().ConnString(), e.rdb, "waiting-room"))},
	}
	if over != nil {
		over(&d)
	}
	a.deps = d
	srv, err := NewServer(d)
	require.NoError(t, err)
	a.srv = srv
	t.Cleanup(func() { a.close(t) })
	return a
}

func (a *app) close(t *testing.T) {
	if a.closed {
		return
	}
	a.closed = true
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	require.NoError(t, a.srv.Close(ctx))
}

type resp struct {
	code   int
	header http.Header
	body   []byte
}

func (r *resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(r.body, &m), string(r.body))
	return m
}

func (r *resp) errCode(t *testing.T) string {
	t.Helper()
	e, _ := r.json(t)["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (r *resp) errDetails(t *testing.T) map[string]any {
	t.Helper()
	e, _ := r.json(t)["error"].(map[string]any)
	d, _ := e["details"].(map[string]any)
	return d
}

func (r *resp) cookie(name string) string {
	for _, c := range r.header.Values("Set-Cookie") {
		if strings.HasPrefix(c, name+"=") {
			return c
		}
	}
	return ""
}

// inject is Fastify inject: the request goes through ServeHTTP from 127.0.0.1. body: nil = none,
// string/[]byte = raw (content-type from headers), anything else = JSON.
func (a *app) inject(ctx context.Context, method, url string, body any, headers map[string]string) *resp {
	var rd io.Reader
	ct := ""
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
		ct = "application/json"
	}
	req := httptest.NewRequestWithContext(ctx, method, url, rd)
	req.RemoteAddr = "127.0.0.1:41234"
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.srv.ServeHTTP(w, req)
	return &resp{code: w.Code, header: w.Header(), body: w.Body.Bytes()}
}

func (a *app) do(method, url string, body any, headers map[string]string) *resp {
	return a.inject(bg, method, url, body, headers)
}

func authH(auth string, more ...string) map[string]string {
	h := map[string]string{"authorization": auth}
	for i := 0; i+1 < len(more); i += 2 {
		h[more[i]] = more[i+1]
	}
	return h
}

func (a *app) join(auth string, body any, more ...string) *resp {
	if body == nil {
		body = map[string]any{"turnstileToken": "pass"}
	}
	return a.do("POST", "/wr/v1/join", body, authH(auth, more...))
}

func (a *app) redeem(auth string, body any) *resp {
	return a.do("POST", "/wr/v1/redeem", body, authH(auth))
}

func (a *app) me(auth string, more ...string) *resp {
	h := map[string]string{}
	if auth != "" {
		h = authH(auth, more...)
	}
	return a.do("GET", "/wr/v1/me", nil, h)
}

type caller struct {
	cid, auth, ticket string
	seq               int64
}

// joinCalled joins and makes the customer callable (serving = seq).
func (e *env) joinCalled(t *testing.T, a *app) caller {
	t.Helper()
	cid, auth := e.token(t)
	r := a.join(auth, nil)
	require.Equal(t, 200, r.code, string(r.body))
	b := r.json(t)
	seq := int64(b["seq"].(float64))
	e.setServing(t, seq)
	return caller{cid: cid, auth: auth, ticket: b["ticket"].(string), seq: seq}
}

func until(t *testing.T, cond func() bool, d time.Duration) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatal("until: timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
