package httpapi

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// G6 / I1: a Lua call that committed but whose reply was lost (or answered 503) leaves Redis ahead of PG.
// The "already done" reply of the retry must still persist the entry, or a Redis loss forgets it.

type fakeStore struct {
	Store     // nil: any method a test does not set panics
	join      func(cid string, seq *int64) (store.JoinOutcome, error)
	leave     func(cid string) (bool, error)
	redeem    func(cid string, seq int64, jti string) (store.RedeemOutcome, error)
	entry     func(cid string) (*store.Entry, error)
	rollback  func(cid, jti string) (bool, error)
	settleAdm func(cid, oldJti, jti string) (bool, error)
}

func (f *fakeStore) Join(_ context.Context, cid string, seq *int64) (store.JoinOutcome, error) {
	return f.join(cid, seq)
}
func (f *fakeStore) Leave(_ context.Context, cid string) (bool, error) { return f.leave(cid) }
func (f *fakeStore) Redeem(_ context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error) {
	return f.redeem(cid, seq, jti)
}
func (f *fakeStore) GetEntry(_ context.Context, cid string) (*store.Entry, error) {
	return f.entry(cid)
}
func (f *fakeStore) RollbackAdmission(_ context.Context, cid, jti string) (bool, error) {
	return f.rollback(cid, jti)
}
func (f *fakeStore) SettleAdmission(_ context.Context, cid, oldJti, jti string, _ int64, _ string) (bool, error) {
	return f.settleAdm(cid, oldJti, jti)
}
func (f *fakeStore) CidRevoked(context.Context, string) (bool, error) { return false, nil }

type fakeRepo struct {
	Repo
	adm *pg.AdmissionRow
}

func (r *fakeRepo) AdmissionForSeq(context.Context, string, string, int64) (*pg.AdmissionRow, error) {
	return r.adm, nil
}

type fakeWriter struct {
	mu   sync.Mutex
	rows []pg.TicketRow
}

func (w *fakeWriter) Enqueue(_ string, row pg.TicketRow) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rows = append(w.rows, row)
	return nil
}
func (w *fakeWriter) Start()                     {}
func (w *fakeWriter) Stop(context.Context) error { return nil }
func (w *fakeWriter) LagMs() int64               { return 0 }

// rateLimitOK answers the join rate-limit MULTI without a Redis server (INCR → 1).
type rateLimitOK struct{}

func (rateLimitOK) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (rateLimitOK) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (rateLimitOK) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			switch v := c.(type) {
			case *redis.IntCmd:
				v.SetVal(1)
			case *redis.DurationCmd:
				v.SetVal(time.Minute)
			}
		}
		return nil
	}
}

func healService(t *testing.T, st *fakeStore, repo *fakeRepo, w *fakeWriter) *QueueService {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	rdb.AddHook(rateLimitOK{})
	t.Cleanup(func() { _ = rdb.Close() })
	ring := core.TicketKeyring{ActiveKid: "t1", Keys: map[string][]byte{"t1": make([]byte, 32)}}
	if repo == nil {
		repo = &fakeRepo{}
	}
	d := Deps{
		Redis: rdb, Store: st, Repo: repo, Writer: w, Ring: ring, Qid: "main",
		Adapters: adapters.Adapters{Customers: adapters.MockCustomerDirectory{}, Turnstile: adapters.MockTurnstileVerifier{}},
	}
	return newQueueService(d, nil, slog.New(slog.DiscardHandler))
}

var healCfg = &store.WrCfg{State: core.StatePrequeue, SessionID: "s1", Epoch: 1}

func healCaller() Caller {
	return Caller{Cid: "c1", Claims: map[string]any{"phone_verified": true}}
}

func TestJoinExistingEnqueuesTheEntry(t *testing.T) {
	w := &fakeWriter{}
	st := &fakeStore{join: func(string, *int64) (store.JoinOutcome, error) {
		return store.JoinOutcome{Kind: store.JoinExisting, Entry: &store.Entry{Status: core.EntryPre}}, nil
	}}
	r, err := healService(t, st, nil, w).Join(context.Background(), healCfg, healCaller(), map[string]any{"turnstileToken": "pass"})
	require.NoError(t, err)
	require.Equal(t, core.EntryPre, r.Status)
	require.Len(t, w.rows, 1)
	require.Equal(t, "c1", w.rows[0].CustomerID)
	require.Equal(t, core.EntryPre, w.rows[0].Status)
}

// WAITING (OPEN states): the lost first run handed out a seq; the retry's EXISTING must persist it.
func TestJoinExistingWaitingEnqueuesTheSeq(t *testing.T) {
	w := &fakeWriter{}
	seq := int64(42)
	st := &fakeStore{join: func(string, *int64) (store.JoinOutcome, error) {
		return store.JoinOutcome{Kind: store.JoinExisting, Entry: &store.Entry{Status: core.EntryWaiting, Seq: &seq}}, nil
	}}
	cfg := *healCfg
	cfg.State = core.StateActive
	_, err := healService(t, st, nil, w).Join(context.Background(), &cfg, healCaller(), map[string]any{"turnstileToken": "pass"})
	require.NoError(t, err)
	require.Len(t, w.rows, 1)
	require.Equal(t, core.EntryWaiting, w.rows[0].Status)
	require.Equal(t, int64(42), *w.rows[0].Seq)
}

func TestLeaveNoOpOnAbandonedEnqueuesTheEntry(t *testing.T) {
	w := &fakeWriter{}
	st := &fakeStore{
		leave: func(string) (bool, error) { return false, nil },
		entry: func(string) (*store.Entry, error) { return &store.Entry{Status: core.EntryAbandoned}, nil },
	}
	require.NoError(t, healService(t, st, nil, w).Leave(context.Background(), healCfg, healCaller()))
	require.Len(t, w.rows, 1)
	require.Equal(t, core.EntryAbandoned, w.rows[0].Status)
}

func TestLeaveNoOpOnOtherStatusEnqueuesNothing(t *testing.T) {
	w := &fakeWriter{}
	st := &fakeStore{
		leave: func(string) (bool, error) { return false, nil },
		entry: func(string) (*store.Entry, error) { return &store.Entry{Status: core.EntryUsedUp}, nil },
	}
	require.NoError(t, healService(t, st, nil, w).Leave(context.Background(), healCfg, healCaller()))
	require.Empty(t, w.rows)
}

// Redeem: the first run reserved (and set firstTryAt) but its reply was lost; the retry sees PENDING, the
// stranded reservation is rolled back and the re-redeem is refused (WR_PAUSED). The firstTryAt the lost
// reply carried must still reach PG.
func TestRedeemPendingRolledBackPersistsFirstTryAt(t *testing.T) {
	w := &fakeWriter{}
	seq, ft := int64(7), int64(1234)
	calls := 0
	st := &fakeStore{
		redeem: func(string, int64, string) (store.RedeemOutcome, error) {
			calls++
			if calls == 1 {
				return store.RedeemOutcome{Kind: store.RedeemPending, Jti: "j0", Seq: seq, ReservedAt: nowMs() - 60_000}, nil
			}
			return store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrPaused}, nil
		},
		rollback: func(string, string) (bool, error) { return true, nil },
		entry: func(string) (*store.Entry, error) {
			return &store.Entry{Status: core.EntryWaiting, Seq: &seq, FirstTryAt: &ft}, nil
		},
	}
	cfg := *healCfg
	cfg.State = core.StateActive
	_, err := healService(t, st, nil, w).redeemOnce(context.Background(), &cfg, healCaller(), core.TicketPayload{Seq: &seq}, false)
	require.Error(t, err)
	require.NotEmpty(t, w.rows)
	require.Equal(t, core.EntryWaiting, w.rows[0].Status)
	require.Equal(t, ft, *w.rows[0].FirstTryAtClock)
}

// Settle: settle_admission.lua committed, its reply was lost; the retry sees the old jti gone (false) and
// answers from Redis. The settled entry must still be persisted.
func TestSettleNotOkButAdmittedEnqueuesTheEntry(t *testing.T) {
	w := &fakeWriter{}
	seq := int64(7)
	jwt, exp := "tok", nowMs()+60_000
	st := &fakeStore{
		settleAdm: func(string, string, string) (bool, error) { return false, nil },
		entry: func(string) (*store.Entry, error) {
			return &store.Entry{Status: core.EntryAdmitted, Seq: &seq, AdmJwt: &jwt, AdmExp: &exp}, nil
		},
	}
	repo := &fakeRepo{adm: &pg.AdmissionRow{JTI: "j1", Seq: seq, Token: jwt, ExpiresAt: time.UnixMilli(exp)}}
	r, err := healService(t, st, repo, w).settle(context.Background(), healCfg, healCaller(),
		store.PendingAdmission{Jti: "j0", Seq: seq, ReservedAt: nowMs() - 60_000})
	require.NoError(t, err)
	require.Equal(t, settledAdmission, r.kind)
	require.Len(t, w.rows, 1)
	require.Equal(t, core.EntryAdmitted, w.rows[0].Status)
}

// Gap 9 / final-review Minor: the PG row carries the entry's Redis updatedAt (touch), not the queue's wall
// clock, so the controller's Redis→PG reconcile and recovery compare like with like.
func TestEnqueueStampsTheEntryUpdatedAt(t *testing.T) {
	w := &fakeWriter{}
	at := int64(1_763_640_000_123)
	st := &fakeStore{join: func(string, *int64) (store.JoinOutcome, error) {
		return store.JoinOutcome{Kind: store.JoinNew, Entry: &store.Entry{Status: core.EntryPre, UpdatedAt: at}}, nil
	}}
	_, err := healService(t, st, nil, w).Join(context.Background(), healCfg, healCaller(), map[string]any{"turnstileToken": "pass"})
	require.NoError(t, err)
	require.Len(t, w.rows, 1)
	require.Equal(t, at, w.rows[0].UpdatedAt.UnixMilli())

	// no stamp (an entry built in Go): the wall clock, as before
	w2 := &fakeWriter{}
	st.join = func(string, *int64) (store.JoinOutcome, error) {
		return store.JoinOutcome{Kind: store.JoinNew, Entry: &store.Entry{Status: core.EntryPre}}, nil
	}
	before := time.Now()
	_, err = healService(t, st, nil, w2).Join(context.Background(), healCfg, healCaller(), map[string]any{"turnstileToken": "pass"})
	require.NoError(t, err)
	require.False(t, w2.rows[0].UpdatedAt.Before(before.Truncate(time.Millisecond)))
}
