//go:build int

package controller

// Shared setup for controller int tests (apps/queue/test/controller/helpers.ts): real Redis + PG
// (testkit), a fake clock, fake jobs, and spy wrappers around the store / repo standing in for vi.spyOn.

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

var bg = context.Background()

// t0 (status_builder_test.go) is 2026-12-01T10:00:00+07:00, the TS T0.
const minute = int64(60_000)

var errPgDown = errors.New("pg down")

func ip(v int) *int { return &v }

// ---------- env ----------

type env struct {
	// qid: the queue under test ("main" unless startEnvQid)
	qid  string
	rdb  *redis.Client
	pool *pgxpool.Pool
	st   *store.Store
	k    core.Keys
	repo *pg.Repo
	// the controller's view: spies that pass through unless a test arms them
	sst *spyStore
	srp *spyRepo
	// log: call order across both spies (vi mock.invocationCallOrder)
	log *callLog
}

type callLog struct {
	mu    sync.Mutex
	names []string
}

func (l *callLog) add(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.names = append(l.names, name)
}

func (l *callLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.names = nil
}

// idx is the position of the first call of name, -1 when never called.
func (l *callLog) idx(name string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, n := range l.names {
		if n == name {
			return i
		}
	}
	return -1
}

// startEnv starts one Redis + one Postgres shared by the subtests of a top-level test (TS beforeAll).
func startEnv(t *testing.T) *env {
	t.Helper()
	return startEnvQid(t, core.MainQid)
}

// startEnvQid is startEnv for queue qid (an event queue: its sessions, store, controller and jobs).
func startEnvQid(t *testing.T, qid string) *env {
	t.Helper()
	var rurl, purl string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rurl = testkit.StartRedis(t) }()
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	// the queue's search_path (its tables first); the outbox rollback's cursor table from its ops script
	testkit.ApplyOps(t, purl, "grant-commerce-outbox-to-wr.sql")
	purl = testkit.WaitingRoomURL(t, purl)
	rdb, err := platform.NewRedis(rurl, platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	pool, err := platform.NewPGPool(bg, purl, 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	st := store.New(rdb, qid)
	repo := pg.NewRepo(pool)
	log := &callLog{}
	return &env{qid: qid, rdb: rdb, pool: pool, st: st, k: st.K, repo: repo,
		sst: &spyStore{Store: st, log: log}, srp: &spyRepo{Repo: repo, log: log}, log: log}
}

// run is one TS `it`: the beforeEach reset (restoreAllMocks + empty Redis with a boot key + empty tables).
func (e *env) run(t *testing.T, name string, fn func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		e.reset(t)
		fn(t)
	})
}

// reset is the TS reset(e): restoreAllMocks + empty Redis (with a boot key, so recovery is not needed) and
// empty tables.
func (e *env) reset(t *testing.T) {
	t.Helper()
	e.sst.reset()
	e.srp.reset()
	e.log.reset()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	require.NoError(t, e.rdb.Set(bg, e.k.Boot, "test-boot", 0).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
      waiting_room_serving_log, waiting_room_open_batch, waiting_room_flag, audit_log,
      outbox, commerce.outbox, waiting_room_outbox_cursor, waiting_room_session CASCADE`)
	require.NoError(t, err)
}

type sessOver struct {
	State                string
	PrequeueAt, OpensAt  *int64
	ClosesAt             *int64
	Rate                 int
	Burst, MaxActive     *int
	AutoBrake            *bool
	HardPause            bool
	MessageVi, MessageEn *string
	Epoch                int
}

func (e *env) insertSession(t *testing.T, o sessOver) string {
	t.Helper()
	id := uuid.NewString()
	opens := t0
	if o.OpensAt != nil {
		opens = *o.OpensAt
	}
	pre := opens - 15*minute
	if o.PrequeueAt != nil {
		pre = *o.PrequeueAt
	}
	var closes *time.Time
	if o.ClosesAt != nil {
		c := time.UnixMilli(*o.ClosesAt)
		closes = &c
	}
	state, rate, epoch, auto := o.State, o.Rate, o.Epoch, true
	if state == "" {
		state = "ACTIVE"
	}
	if rate == 0 {
		rate = 70
	}
	if epoch == 0 {
		epoch = 7
	}
	if o.AutoBrake != nil {
		auto = *o.AutoBrake
	}
	var eventID any
	if e.qid != core.MainQid {
		eventID = e.qid
	}
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session
       (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
        auto_brake, hard_pause, message_vi, message_en, created_by, event_id)
     VALUES ($1,$15,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$16::uuid)`,
		id, epoch, state, time.UnixMilli(pre), time.UnixMilli(opens), closes, rate, o.Burst, o.MaxActive,
		auto, o.HardPause, o.MessageVi, o.MessageEn, uuid.NewString(), e.qid, eventID)
	require.NoError(t, err)
	return id
}

func (e *env) pgSessionState(t *testing.T, id string) string {
	t.Helper()
	var s string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT state FROM waiting_room_session WHERE id = $1`, id).Scan(&s))
	return s
}

func (e *env) pgHardPause(t *testing.T, id string) bool {
	t.Helper()
	var b bool
	require.NoError(t, e.pool.QueryRow(bg, `SELECT hard_pause FROM waiting_room_session WHERE id = $1`, id).Scan(&b))
	return b
}

func (e *env) cfg(t *testing.T) store.WrCfg {
	t.Helper()
	c, err := e.st.ReadCfg(bg)
	require.NoError(t, err)
	require.NotNil(t, c)
	return *c
}

func (e *env) get(t *testing.T, key string) *string {
	t.Helper()
	v, err := e.rdb.Get(bg, key).Result()
	if errors.Is(err, redis.Nil) {
		return nil
	}
	require.NoError(t, err)
	return &v
}

func (e *env) setNum(t *testing.T, key string, n int64) {
	t.Helper()
	require.NoError(t, e.rdb.Set(bg, key, n, 0).Err())
}
func (e *env) setIssued(t *testing.T, n int64)  { e.setNum(t, e.k.Issued, n) }
func (e *env) setServing(t *testing.T, n int64) { e.setNum(t, e.k.Serving, n) }
func (e *env) setCeiling(t *testing.T, n int64) { e.setNum(t, e.k.Ceiling, n) }

// patchCfg HSETs raw cfg fields: pairs of field, value (TS h.patchCfg).
func (e *env) patchCfg(t *testing.T, kv ...any) {
	t.Helper()
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, kv...).Err())
}

// putEntry writes an e:{cid} hash; an empty Status defaults to WAITING.
func (e *env) putEntry(t *testing.T, cid string, en store.Entry) {
	t.Helper()
	if en.Status == "" {
		en.Status = core.EntryWaiting
	}
	require.NoError(t, e.rdb.Del(bg, e.k.Entry(cid)).Err())
	require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), store.EntryToHash(en)).Err())
}

func (e *env) redisSec(t *testing.T) int64 {
	t.Helper()
	tm, err := e.rdb.Time(bg).Result()
	require.NoError(t, err)
	return tm.Unix()
}

func (e *env) auditCount(t *testing.T, action string) int {
	t.Helper()
	var n int
	q := `SELECT count(*)::int FROM audit_log`
	args := []any{}
	if action != "" {
		q += ` WHERE action = $1`
		args = append(args, action)
	}
	require.NoError(t, e.pool.QueryRow(bg, q, args...).Scan(&n))
	return n
}

// ---------- spies (vi.spyOn) ----------

// failSet counts armed failures per method: n > 0 = the next n calls fail, n < 0 = every call fails.
type failSet struct {
	mu    sync.Mutex
	fails map[string]int
	calls []string
}

func (f *failSet) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails, f.calls = map[string]int{}, nil
}

func (f *failSet) fail(n int, names ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, name := range names {
		f.fails[name] = n
	}
}

func (f *failSet) hit(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	if n := f.fails[name]; n != 0 {
		if n > 0 {
			f.fails[name] = n - 1
		}
		return errPgDown
	}
	return nil
}

func (f *failSet) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

type spyRepo struct {
	*pg.Repo
	failSet
	argMu       sync.Mutex
	syncArgs    [][]pg.HoldsUsed
	ceilingArgs [][2]any
	log         *callLog
}

func (s *spyRepo) reset() {
	s.failSet.reset()
	s.argMu.Lock()
	s.syncArgs, s.ceilingArgs = nil, nil
	s.argMu.Unlock()
}

func (s *spyRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	if err := s.hit("LiveSession"); err != nil {
		return nil, err
	}
	return s.Repo.LiveSession(ctx, qid)
}
func (s *spyRepo) AppendServingLog(ctx context.Context, x pg.ServingLogRow) error {
	if err := s.hit("AppendServingLog"); err != nil {
		return err
	}
	return s.Repo.AppendServingLog(ctx, x)
}
func (s *spyRepo) RaiseCeiling(ctx context.Context, sid string, n int64) error {
	s.argMu.Lock()
	s.ceilingArgs = append(s.ceilingArgs, [2]any{sid, n})
	s.argMu.Unlock()
	s.log.add("repo.RaiseCeiling")
	if err := s.hit("RaiseCeiling"); err != nil {
		return err
	}
	return s.Repo.RaiseCeiling(ctx, sid, n)
}
func (s *spyRepo) UpdateSessionState(ctx context.Context, id string, st core.SessionState, from []core.SessionState) (bool, error) {
	if err := s.hit("UpdateSessionState"); err != nil {
		return false, err
	}
	return s.Repo.UpdateSessionState(ctx, id, st, from)
}
func (s *spyRepo) SyncHoldsUsed(ctx context.Context, rows []pg.HoldsUsed) error {
	s.argMu.Lock()
	s.syncArgs = append(s.syncArgs, rows)
	s.argMu.Unlock()
	if err := s.hit("SyncHoldsUsed"); err != nil {
		return err
	}
	return s.Repo.SyncHoldsUsed(ctx, rows)
}
func (s *spyRepo) Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error {
	if err := s.hit("Audit"); err != nil {
		return err
	}
	return s.Repo.Audit(ctx, actor, action, target, details, c)
}
func (s *spyRepo) LatestServing(ctx context.Context, sid string) (*pg.LatestServing, error) {
	if err := s.hit("LatestServing"); err != nil {
		return nil, err
	}
	return s.Repo.LatestServing(ctx, sid)
}
func (s *spyRepo) PersistAutoHardPause(ctx context.Context, id string, pausedAt time.Time, reason string) (bool, error) {
	if err := s.hit("PersistAutoHardPause"); err != nil {
		return false, err
	}
	return s.Repo.PersistAutoHardPause(ctx, id, pausedAt, reason)
}
func (s *spyRepo) ProbeWrite(ctx context.Context, id string) error {
	if err := s.hit("ProbeWrite"); err != nil {
		return err
	}
	return s.Repo.ProbeWrite(ctx, id)
}
func (s *spyRepo) AutoResume(ctx context.Context, id string, at time.Time, unpersisted bool, actor string,
	details func(cur *pg.SessionRow) map[string]any) (*pg.SessionRow, error) {
	if err := s.hit("AutoResume"); err != nil {
		return nil, err
	}
	return s.Repo.AutoResume(ctx, id, at, unpersisted, actor, details)
}
func (s *spyRepo) ActiveAdmissionHolds(ctx context.Context, sid string, now time.Time) ([]pg.AdmissionHold, error) {
	if err := s.hit("ActiveAdmissionHolds"); err != nil {
		return nil, err
	}
	return s.Repo.ActiveAdmissionHolds(ctx, sid, now)
}
func (s *spyRepo) CarriedOrders(ctx context.Context, qid, sessionID string) ([]pg.CarriedOrder, error) {
	if err := s.hit("CarriedOrders"); err != nil {
		return nil, err
	}
	return s.Repo.CarriedOrders(ctx, qid, sessionID)
}
func (s *spyRepo) MarkReleasedAndAdvance(ctx context.Context, ended, released []string, consumer string, cur *pg.OutboxCursor) error {
	if err := s.hit("MarkReleasedAndAdvance"); err != nil {
		return err
	}
	return s.Repo.MarkReleasedAndAdvance(ctx, ended, released, consumer, cur)
}

// spyStore: hooks run around the real call; a hook gets the original and decides.
type spyStore struct {
	*store.Store
	failSet
	hookMu        sync.Mutex
	countersHook  func(orig func() (store.Counters, error)) (store.Counters, error)
	countersHookN int
	readCfgHook   func(orig func() (*store.WrCfg, error)) (*store.WrCfg, error)
	readCfgHookN  int
	ceilingArgs   [][2]any
	log           *callLog
}

func (s *spyStore) reset() {
	s.failSet.reset()
	s.hookMu.Lock()
	s.countersHook, s.readCfgHook, s.ceilingArgs = nil, nil, nil
	s.hookMu.Unlock()
}

// onCounters arms a hook for the next n calls (n < 0: every call).
func (s *spyStore) onCounters(n int, h func(orig func() (store.Counters, error)) (store.Counters, error)) {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.countersHook, s.countersHookN = h, n
}

func (s *spyStore) onReadCfg(n int, h func(orig func() (*store.WrCfg, error)) (*store.WrCfg, error)) {
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	s.readCfgHook, s.readCfgHookN = h, n
}

func (s *spyStore) Counters(ctx context.Context) (store.Counters, error) {
	s.hookMu.Lock()
	h := s.countersHook
	if h != nil {
		if s.countersHookN > 0 {
			s.countersHookN--
			if s.countersHookN == 0 {
				s.countersHook = nil
			}
		}
	}
	s.hookMu.Unlock()
	if err := s.hit("Counters"); err != nil {
		return store.Counters{}, err
	}
	orig := func() (store.Counters, error) { return s.Store.Counters(ctx) }
	if h != nil {
		return h(orig)
	}
	return orig()
}

func (s *spyStore) ReadCfg(ctx context.Context) (*store.WrCfg, error) {
	s.hookMu.Lock()
	h := s.readCfgHook
	if h != nil {
		if s.readCfgHookN > 0 {
			s.readCfgHookN--
			if s.readCfgHookN == 0 {
				s.readCfgHook = nil
			}
		}
	}
	s.hookMu.Unlock()
	orig := func() (*store.WrCfg, error) { return s.Store.ReadCfg(ctx) }
	if h != nil {
		return h(orig)
	}
	return orig()
}

func (s *spyStore) SetCeiling(ctx context.Context, leaderID string, v int64) (int64, error) {
	s.hookMu.Lock()
	s.ceilingArgs = append(s.ceilingArgs, [2]any{leaderID, v})
	s.hookMu.Unlock()
	s.log.add("store.SetCeiling")
	if err := s.hit("SetCeiling"); err != nil {
		return 0, err
	}
	return s.Store.SetCeiling(ctx, leaderID, v)
}

func (s *spyStore) ClearCarried(ctx context.Context, leaderID string) (int64, error) {
	s.log.add("store.ClearCarried")
	if err := s.hit("ClearCarried"); err != nil {
		return 0, err
	}
	return s.Store.ClearCarried(ctx, leaderID)
}

// ---------- fakes ----------

type fakeOpening struct {
	mu      sync.Mutex
	calls   int
	ctx     context.Context
	jc      JobCtx
	pending chan error
}

func (f *fakeOpening) Run(ctx context.Context, jc JobCtx) error {
	ch := make(chan error, 1)
	f.mu.Lock()
	f.calls++
	f.ctx, f.jc, f.pending = ctx, jc, ch
	f.mu.Unlock()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeOpening) settle(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pending != nil {
		f.pending <- err
		f.pending = nil
	}
}

func (f *fakeOpening) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeOpening) last() (context.Context, JobCtx) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctx, f.jc
}

type fakeRecovery struct {
	need atomic.Bool
	mu   sync.Mutex
	runs []RecoveryReason
	ctx  context.Context
	jc   JobCtx
}

func (f *fakeRecovery) Needed(context.Context, *pg.SessionRow) (bool, error) {
	return f.need.Load(), nil
}

func (f *fakeRecovery) Run(ctx context.Context, reason RecoveryReason, jc JobCtx) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, reason)
	f.ctx, f.jc = ctx, jc
	return nil
}

func (f *fakeRecovery) snapshot() ([]RecoveryReason, context.Context, JobCtx) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]RecoveryReason(nil), f.runs...), f.ctx, f.jc
}

type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() time.Time { return time.UnixMilli(c.ms.Load()) }
func (c *fakeClock) set(ms int64)   { c.ms.Store(ms) }
func (c *fakeClock) add(ms int64)   { c.ms.Add(ms) }
func (c *fakeClock) t() int64       { return c.ms.Load() }

// captureHandler is captureLogger: every record's level and message.
type captureHandler struct {
	mu    sync.Mutex
	lines []logLine
}

type logLine struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.Any(); return true })
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, logLine{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) has(level slog.Level, re string) bool {
	rx := regexp.MustCompile(re)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.lines {
		if l.level == level && rx.MatchString(l.msg) {
			return true
		}
	}
	return false
}

// ---------- harness ----------

type harness struct {
	c        *Controller
	clock    *fakeClock
	opening  *fakeOpening
	recovery *fakeRecovery
	metrics  *adapters.DevMetrics
	logs     *captureHandler
}

// makeController builds a controller on the env's spies at fake time `at` (TS makeController).
func (e *env) makeController(t *testing.T, at int64, mods ...func(*Deps)) *harness {
	t.Helper()
	hn := &harness{clock: &fakeClock{}, opening: &fakeOpening{}, recovery: &fakeRecovery{},
		metrics: &adapters.DevMetrics{}, logs: &captureHandler{}}
	hn.clock.set(at)
	d := Deps{
		Store: e.sst, Repo: e.srp, Metrics: hn.metrics, Opening: hn.opening, Recovery: hn.recovery,
		Clock: hn.clock.now, ID: "ctl-A", Logger: slog.New(hn.logs),
	}
	if e.qid != core.MainQid {
		d.Qid = e.qid
	}
	for _, m := range mods {
		m(&d)
	}
	hn.c = New(d)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(bg, 5*time.Second)
		defer cancel()
		_ = hn.c.Stop(ctx)
	})
	return hn
}

func (hn *harness) tick(t *testing.T) TickReport {
	t.Helper()
	r, err := hn.c.TickOnce(bg)
	require.NoError(t, err)
	return r
}

// ticks: one tick per simulated second.
func (hn *harness) ticks(t *testing.T, n int) TickReport {
	t.Helper()
	var last TickReport
	for range n {
		hn.clock.add(1_000)
		last = hn.tick(t)
	}
	return last
}

func until(t *testing.T, timeout time.Duration, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > timeout {
			t.Fatalf("condition not met within %s", timeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(start)
}

func wallClock() time.Time { return time.Now() }

func discardLogger() *slog.Logger { return slog.New(&captureHandler{}) }
