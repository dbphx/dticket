//go:build int

package controller

// Helpers shared by the opening / recovery job tests (opening.int.test.ts, recovery.int.test.ts and the
// test/redis/helpers.ts bits they use).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// L is the leader id the job tests run under (the harness controller uses the same id).
const L = "ctl-A"

func jc() JobCtx { return JobCtx{LeaderID: L} }

// jobStore is *store.Store with one-shot hooks on the methods the TS tests vi.spyOn.
type jobStore struct {
	*store.Store
	mu         sync.Mutex
	assignOpen func(orig func() (int64, []string, error)) (int64, []string, error)
	finishOpen func(orig func() (bool, error)) (bool, error)
	setCeiling func(orig func() (int64, error)) (int64, error)
}

func (e *env) jobStore() *jobStore { return &jobStore{Store: e.st} }

func (s *jobStore) AssignOpen(ctx context.Context, leaderID string, rows []store.AssignOpenRow) (int64, []string, error) {
	s.mu.Lock()
	h := s.assignOpen
	s.assignOpen = nil
	s.mu.Unlock()
	orig := func() (int64, []string, error) { return s.Store.AssignOpen(ctx, leaderID, rows) }
	if h != nil {
		return h(orig)
	}
	return orig()
}

func (s *jobStore) FinishOpening(ctx context.Context, leaderID string) (bool, error) {
	s.mu.Lock()
	h := s.finishOpen
	s.finishOpen = nil
	s.mu.Unlock()
	orig := func() (bool, error) { return s.Store.FinishOpening(ctx, leaderID) }
	if h != nil {
		return h(orig)
	}
	return orig()
}

func (s *jobStore) SetCeiling(ctx context.Context, leaderID string, v int64) (int64, error) {
	s.mu.Lock()
	h := s.setCeiling
	s.setCeiling = nil
	s.mu.Unlock()
	orig := func() (int64, error) { return s.Store.SetCeiling(ctx, leaderID, v) }
	if h != nil {
		return h(orig)
	}
	return orig()
}

// opening builds a WrOpeningJob on the real store and repo.
func (e *env) opening(mods ...func(*OpeningDeps)) *WrOpeningJob {
	d := OpeningDeps{Store: e.st, Repo: e.repo, Logger: discardLogger()}
	if e.qid != core.MainQid {
		d.Qid = e.qid
	}
	for _, m := range mods {
		m(&d)
	}
	return NewOpeningJob(d)
}

type jobSet struct {
	sink     *adapters.RedisEventSink
	opening  *WrOpeningJob
	recovery *WrRecoveryJob
}

// jobs is the TS jobs(): a fresh sink, opening and recovery job.
func (e *env) jobs(mods ...func(*RecoveryDeps)) jobSet {
	sink := &adapters.RedisEventSink{}
	op := e.opening()
	d := RecoveryDeps{Store: e.st, Repo: e.repo, Opening: op, Sink: sink, Logger: discardLogger()}
	if e.qid != core.MainQid {
		d.Qid = e.qid
	}
	for _, m := range mods {
		m(&d)
	}
	return jobSet{sink: sink, opening: op, recovery: NewRecoveryJob(d)}
}

func hooks(h OpeningHooks) func(*OpeningDeps) { return func(d *OpeningDeps) { d.Hooks = h } }

func uuids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = uuid.NewString()
	}
	return out
}

// fixedUUIDs: deterministic UUID-shaped ids, so a statistical test cannot flake (fixed cids + fixed seed).
func fixedUUIDs(n int, tag string) []string {
	out := make([]string, n)
	for i := range out {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", tag, i)))
		h := hex.EncodeToString(sum[:])
		out[i] = h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
	}
	return out
}

// joinAll joins every cid through join.lua, up to 64 at a time.
func (e *env) joinAll(t *testing.T, cids []string) {
	t.Helper()
	sem := make(chan struct{}, 64)
	var wg sync.WaitGroup
	errs := make(chan error, len(cids))
	for _, c := range cids {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := e.st.Join(bg, c, nil); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func (e *env) join(t *testing.T, cid string, ticketSeq *int64) store.JoinOutcome {
	t.Helper()
	r, err := e.st.Join(bg, cid, ticketSeq)
	require.NoError(t, err)
	return r
}

// seqOf is the seq of a join outcome that carries one.
func seqOf(t *testing.T, r store.JoinOutcome) int64 {
	t.Helper()
	require.NotNil(t, r.Entry, "no entry in %+v", r)
	require.NotNil(t, r.Entry.Seq, "no seq in %+v", r)
	return *r.Entry.Seq
}

func (e *env) entry(t *testing.T, cid string) *store.Entry {
	t.Helper()
	en, err := e.st.GetEntry(bg, cid)
	require.NoError(t, err)
	return en
}

func (e *env) acquire(t *testing.T, id string) {
	t.Helper()
	ok, err := e.st.AcquireLeader(bg, id, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
}

// prequeue: PG session in PREQUEUE, Redis cfg for it, leader L, the cids in the pre-queue (joined through join.lua).
func (e *env) prequeue(t *testing.T, cids []string, issued int64) string {
	t.Helper()
	sid := e.insertSession(t, sessOver{State: "PREQUEUE"})
	c := defaultCfg()
	c.State, c.SessionID = core.StatePrequeue, sid
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, store.CfgToHash(c)).Err())
	require.NoError(t, e.repo.RaiseCeiling(bg, sid, 1_000_000)) // PG first (§5.5)
	e.setCeiling(t, 1_000_000)
	e.setIssued(t, issued)
	e.acquire(t, L)
	e.joinAll(t, cids)
	return sid
}

// seedRedis: cfg of sid in state at gen, leader L.
func (e *env) seedRedis(t *testing.T, sid string, state core.WrState, gen int64) {
	t.Helper()
	c := defaultCfg()
	c.State, c.SessionID, c.Gen = state, sid, gen
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, store.CfgToHash(c)).Err())
	e.acquire(t, L)
}

// seqMap is cid → Redis seq (0 = none).
func (e *env) seqMap(t *testing.T, cids []string) map[string]int64 {
	t.Helper()
	p := e.rdb.Pipeline()
	for _, c := range cids {
		p.HGet(bg, e.k.Entry(c), "seq")
	}
	cmds, _ := p.Exec(bg)
	out := make(map[string]int64, len(cids))
	for i, c := range cids {
		var n int64
		if v, err := cmds[i].(interface{ Int64() (int64, error) }).Int64(); err == nil {
			n = v
		}
		out[c] = n
	}
	return out
}

// pgSeqMap is cid → PG ticket seq (0 = null) for every ticket row of sid.
func (e *env) pgSeqMap(t *testing.T, sid string) map[string]int64 {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT customer_id::text, seq FROM waiting_room_ticket WHERE session_id = $1`, sid)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var cid string
		var seq *int64
		require.NoError(t, rows.Scan(&cid, &seq))
		if seq != nil {
			out[cid] = *seq
		} else {
			out[cid] = 0
		}
	}
	require.NoError(t, rows.Err())
	return out
}

func distinct(m map[string]int64) int {
	s := map[int64]struct{}{}
	for _, v := range m {
		s[v] = struct{}{}
	}
	return len(s)
}

func (e *env) ticket(t *testing.T, sid, cid string) *pg.TicketRow {
	t.Helper()
	r, err := e.repo.Ticket(bg, sid, cid)
	require.NoError(t, err)
	return r
}

// writeTickets is the 1 s ticket writer done by hand: copy every e:{cid} into waiting_room_ticket.
func (e *env) writeTickets(t *testing.T, sid string, cids []string, at ...time.Time) {
	t.Helper()
	when := time.Now().Add(-time.Second)
	if len(at) > 0 {
		when = at[0]
	}
	ipv, dev := "10.0.0.1", "dev"
	rows := make([]pg.TicketRow, 0, len(cids))
	for _, c := range cids {
		en := e.entry(t, c)
		require.NotNil(t, en, c)
		rows = append(rows, pg.TicketRow{CustomerID: c, Seq: en.Seq, Status: en.Status, FirstTryAtClock: en.FirstTryAt,
			JoinedAt: when, UpdatedAt: when, ClientIP: &ipv, DeviceHash: &dev})
	}
	require.NoError(t, e.repo.UpsertTicketsSync(bg, sid, rows))
}

// admit is a full redeem as the HTTP layer does it: Lua reserve, PG insert, commit the JWT.
func (e *env) admit(t *testing.T, sid, cid string, seq int64) (jti, jwt string) {
	t.Helper()
	jti = uuid.NewString()
	r, err := e.st.Redeem(bg, cid, seq, jti)
	require.NoError(t, err)
	require.Equal(t, store.RedeemReserved, r.Kind, "redeem: %+v", r)
	jwt = fmt.Sprintf("jwt-%d-%s", seq, jti)
	require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{JTI: jti, SessionID: sid, CustomerID: cid, Seq: seq, KID: "k1",
		Token: jwt, RedeemedAt: time.Now(), ExpiresAt: time.UnixMilli(r.Exp), HoldsUsed: 2}))
	ok, err := e.st.CommitAdmission(bg, cid, jti, jwt)
	require.NoError(t, err)
	require.True(t, ok)
	return jti, jwt
}

func (e *env) flushAll(t *testing.T) {
	t.Helper()
	require.NoError(t, e.rdb.FlushAll(bg).Err())
	e.acquire(t, L)
}

func (e *env) gaps(t *testing.T) []store.Gap {
	t.Helper()
	g, err := e.st.ReadGaps(bg)
	require.NoError(t, err)
	return g
}

// auditDetails: details of every audit row with this action (and target, when given), oldest first.
func (e *env) auditDetails(t *testing.T, action, target string) []map[string]any {
	t.Helper()
	q, args := `SELECT details FROM audit_log WHERE action = $1`, []any{action}
	if target != "" {
		q += ` AND target = $2`
		args = append(args, target)
	}
	rows, err := e.pool.Query(bg, q+` ORDER BY created_at`, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		m := map[string]any{}
		require.NoError(t, json.Unmarshal(raw, &m))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

func (e *env) endInPg(t *testing.T, sid string) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED', updated_at = clock_timestamp() WHERE id = $1`, sid)
	require.NoError(t, err)
}

func (e *env) pgCeiling(t *testing.T, sid string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, e.pool.QueryRow(bg, `SELECT issued_ceiling FROM waiting_room_session WHERE id = $1`, sid).Scan(&n))
	return n
}

func (e *env) liveSession(t *testing.T) *pg.SessionRow {
	t.Helper()
	s, err := e.repo.LiveSession(bg, e.qid)
	require.NoError(t, err)
	return s
}

func (e *env) num(t *testing.T, key string) int64 {
	t.Helper()
	n, err := e.rdb.Get(bg, key).Int64()
	require.NoError(t, err)
	return n
}

func minMax(xs []int64) (int64, int64) {
	lo, hi := xs[0], xs[0]
	for _, x := range xs {
		lo, hi = min(lo, x), max(hi, x)
	}
	return lo, hi
}
