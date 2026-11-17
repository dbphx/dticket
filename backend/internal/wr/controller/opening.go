package controller

// Spec 06 §6.2: the opening job (opening.ts). Seals the pre-queue, shuffles it fairly with a stored seed,
// writes the numbers to PG (synchronously) and then Redis, and moves the queue to ACTIVE. Every step can
// be re-run.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// OpeningHooks are test seams: a hook that returns an error simulates a crash at that point (W7).
type OpeningHooks struct {
	// AfterSeal runs right after the seal Lua (or reading openSeal on a rerun).
	AfterSeal func(ctx context.Context) error
	// AfterLot runs after lot `lot` (0-based) is in PG and Redis.
	AfterLot func(ctx context.Context, lot int) error
	// BeforeActive runs after cleanup (pre:snap, openSeal gone), before OPENING → ACTIVE.
	BeforeActive func(ctx context.Context) error
	// AfterFinish runs after Redis went ACTIVE (FinishOpening), before the PG OPENING → ACTIVE write.
	AfterFinish func(ctx context.Context) error
}

// OpeningStore is the Redis surface the opening job uses (*store.Store).
type OpeningStore interface {
	AcquireOpenLock(ctx context.Context, token string, ttl time.Duration) (bool, error)
	RenewOpenLock(ctx context.Context, id string, ttlMs int64) (bool, error)
	ReleaseOpenLock(ctx context.Context, id string) error
	ReadCfg(ctx context.Context) (*store.WrCfg, error)
	ReadOpenSeal(ctx context.Context) (*store.OpenSeal, error)
	ResumeSeal(ctx context.Context, leaderID string, base, size int64) (bool, error)
	SealPrequeue(ctx context.Context, leaderID string) (*store.Seal, error)
	Counters(ctx context.Context) (store.Counters, error)
	PreCount(ctx context.Context) (int64, error)
	SetCeiling(ctx context.Context, leaderID string, value int64) (int64, error)
	ReserveOverflow(ctx context.Context, leaderID string, n int64) (int64, error)
	ScanPreSnap(ctx context.Context) ([]string, error)
	EntryStatuses(ctx context.Context, cids []string) ([]*store.EntryStatus, error)
	AssignOpen(ctx context.Context, leaderID string, rows []store.AssignOpenRow) (int64, []string, error)
	UnlinkKeys(ctx context.Context, leaderID string, keys []string) (int64, error)
	FinishOpening(ctx context.Context, leaderID string) (bool, error)
}

// OpeningRepo is the PG surface the opening job uses (*pg.Repo).
type OpeningRepo interface {
	LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error)
	SessionByID(ctx context.Context, id string) (*pg.SessionRow, error)
	OpenBatch(ctx context.Context, sessionID string) (*pg.OpenBatchRow, error)
	ReserveOpenBatch(ctx context.Context, b pg.OpenBatchRow) (pg.OpenBatchRow, error)
	MarkOpenBatchAssigned(ctx context.Context, sessionID string, batchNo int) error
	UpdateSessionState(ctx context.Context, id string, state core.SessionState, from []core.SessionState) (bool, error)
	RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error
	SeqsInRange(ctx context.Context, sessionID string, from, to int64) ([]pg.SeqTicket, error)
	AssignOpenSeqs(ctx context.Context, sessionID string, rows []pg.SeqAssign, at time.Time) (map[string]struct{}, error)
	RevertTickets(ctx context.Context, sessionID string, rows []pg.TicketRevert, at time.Time) error
	Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error
}

// OpeningDeps are the WrOpeningJob dependencies.
type OpeningDeps struct {
	Store OpeningStore
	Repo  OpeningRepo
	// Qid "" = "main".
	Qid    string
	Logger *slog.Logger
	Hooks  OpeningHooks
	// Seed is the 32-byte seed source for a new batch (nil = crypto random). A stored batch's seed always wins.
	Seed func() []byte
	// Clock nil = time.Now.
	Clock func() time.Time
	// LockTTL 0 = 10 s; LockRenew 0 = 2 s.
	LockTTL   time.Duration
	LockRenew time.Duration
}

const (
	openLot          = 5_000
	openLockTTL      = 10 * time.Second
	openLockRenew    = 2 * time.Second
	lockReleaseGrace = 2 * time.Second
)

// WrOpeningJob is the §6.2 opening job.
type WrOpeningJob struct {
	store     OpeningStore
	repo      OpeningRepo
	qid       string
	k         core.Keys
	log       *slog.Logger
	hooks     OpeningHooks
	seed      func() []byte
	clock     func() time.Time
	lockTTL   time.Duration
	lockRenew time.Duration
}

var _ OpeningJob = (*WrOpeningJob)(nil)

func NewOpeningJob(d OpeningDeps) *WrOpeningJob {
	j := &WrOpeningJob{store: d.Store, repo: d.Repo, qid: d.Qid, log: d.Logger, hooks: d.Hooks, seed: d.Seed,
		clock: d.Clock, lockTTL: d.LockTTL, lockRenew: d.LockRenew}
	if j.qid == "" {
		j.qid = "main"
	}
	j.k = core.NewKeys(j.qid)
	if j.log == nil {
		j.log = slog.Default().With("component", "opening")
	}
	if j.seed == nil {
		j.seed = func() []byte {
			b := make([]byte, 32)
			_, _ = rand.Read(b) // never fails (crypto/rand)
			return b
		}
	}
	if j.clock == nil {
		j.clock = time.Now
	}
	if j.lockTTL <= 0 {
		j.lockTTL = openLockTTL
	}
	if j.lockRenew <= 0 {
		j.lockRenew = openLockRenew
	}
	return j
}

// Run holds `openLock` (PX 10 s, renewed every 2 s) for the whole run, under a per-run token, so a
// concurrent run's cleanup can never release this run's lock. Returns at once if anyone holds it. Stops
// quietly (nil) when ctx is done, on losing the lock and on losing leadership; the job is re-run by
// whichever instance leads next. Any other error is returned to the controller.
func (j *WrOpeningJob) Run(ctx context.Context, jc JobCtx) error {
	if ctx.Err() != nil {
		return nil
	}
	id := jc.LeaderID
	token := id + ":" + uuid.NewString()
	ok, err := j.store.AcquireOpenLock(ctx, token, j.lockTTL)
	if err != nil {
		return quietIfDone(ctx, err)
	}
	if !ok {
		j.log.Info("opening: openLock held by another instance")
		return nil
	}
	var lockLost atomic.Bool
	renewCtx, stopRenew := context.WithCancel(ctx)
	var renewWG sync.WaitGroup
	renewWG.Add(1)
	go func() {
		defer renewWG.Done()
		tk := time.NewTicker(j.lockRenew)
		defer tk.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-tk.C:
				ok, err := j.store.RenewOpenLock(renewCtx, token, j.lockTTL.Milliseconds())
				switch {
				case err != nil && renewCtx.Err() == nil:
					j.log.Warn("opening: openLock renew failed", "err", err)
				case err == nil && !ok:
					lockLost.Store(true)
				}
			}
		}
	}()
	defer func() {
		stopRenew()
		renewWG.Wait()
		// the run's ctx may be cancelled already: the release must still reach Redis
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseGrace)
		defer cancel()
		_ = j.store.ReleaseOpenLock(rctx, token)
	}()
	stopped := func() bool { return ctx.Err() != nil || lockLost.Load() }

	err = j.open(ctx, id, stopped)
	if errors.Is(err, store.ErrNotLeader) {
		j.log.Warn("opening: lost leadership, stopping", "err", err)
		return nil
	}
	return quietIfDone(ctx, err)
}

// quietIfDone: once ctx is done the job was aborted (Stop / lost leadership); the I/O error that the
// cancellation caused is not a failure (TS: an aborted run returns without throwing).
func quietIfDone(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return nil
	}
	return err
}

func (j *WrOpeningJob) open(ctx context.Context, id string, stopped func() bool) error {
	t0 := j.clock()
	session, err := j.repo.LiveSession(ctx, j.qid)
	if err != nil || session == nil {
		return err
	}
	cfg, err := j.store.ReadCfg(ctx)
	if err != nil {
		return err
	}
	// the controller seeds cfg for the live session before it triggers us
	if cfg == nil || cfg.SessionID != session.ID {
		return nil
	}
	if cfg.State != core.StatePrequeue && cfg.State != core.StateOpening {
		return nil
	}
	sid := session.ID

	// 1. seal (state OPENING, block reserved, pre → pre:snap, openSeal) — or, on a rerun, read openSeal.
	// OPENING + no openSeal + a RESERVED batch in PG = Redis lost the snapshot: resume that batch (its free
	// numbers) instead of sealing a fresh block above everyone who joined during OPENING.
	if cfg.State == core.StateOpening {
		seal, err := j.store.ReadOpenSeal(ctx)
		if err != nil {
			return err
		}
		if seal == nil {
			latest, err := j.repo.OpenBatch(ctx, sid)
			if err != nil {
				return err
			}
			if latest != nil && latest.Status == "RESERVED" {
				ok, err := j.store.ResumeSeal(ctx, id, latest.BaseSeq-1, int64(latest.Size))
				if err != nil {
					return err
				}
				if ok {
					j.log.Warn("opening: resuming a reserved batch after Redis data loss", "batchNo", latest.BatchNo)
				}
			}
		}
	}
	// S3: the seal moves issued by SCARD(pre) at once, so raise the ceiling first (PG, then Redis): joins
	// right after the seal must not hit the ceiling (503 WR_RECOVERING) before ensureCeiling below runs
	if cfg.State == core.StatePrequeue {
		if err := j.ceilingBeforeSeal(ctx, id, session); err != nil {
			return err
		}
	}
	if _, err := j.store.SealPrequeue(ctx, id); err != nil { // nil (NOOP) when openSeal exists
		return err
	}
	seal, err := j.store.ReadOpenSeal(ctx)
	if err != nil {
		return err
	}
	if seal == nil {
		return errors.New("opening: OPENING without openSeal after seal")
	}
	if err := runHook(ctx, j.hooks.AfterSeal); err != nil {
		return err
	}
	if stopped() {
		return nil
	}

	// 2. reserve the batch; the stored row (base, size, seed) wins over what this run would pick
	batch, superseded, err := j.reserve(ctx, sid, seal)
	if err != nil {
		return err
	}
	// CAS: an admin `end` meanwhile wins; the controller then brings Redis to OFF (endIfPgEnded)
	ok, err := j.repo.UpdateSessionState(ctx, sid, core.SessionOpening, []core.SessionState{core.SessionPrequeue, core.SessionOpening})
	if err != nil {
		return err
	}
	if !ok {
		j.log.Warn("opening: PG state changed by someone else; stopping", "sessionId", sid)
		return nil
	}
	if err := j.ensureCeiling(ctx, id, session); err != nil {
		return err
	}

	// 3 + 4. shuffle and persist (PG first, then Redis), lot by lot
	var res assignResult
	if batch != nil && batch.Status == "RESERVED" {
		r, err := j.assign(ctx, id, session, batch, seal, stopped)
		if err != nil {
			return err
		}
		if r == nil || stopped() {
			return nil // stopped between lots
		}
		res = *r
		if err := j.repo.MarkOpenBatchAssigned(ctx, sid, batch.BatchNo); err != nil {
			return err
		}
	}
	if superseded != nil {
		if err := j.repo.MarkOpenBatchAssigned(ctx, sid, superseded.BatchNo); err != nil {
			return err
		}
	}

	// 5. cleanup, then OPENING → ACTIVE (+gen)
	if stopped() {
		return nil
	}
	if _, err := j.store.UnlinkKeys(ctx, id, []string{j.k.PreSnap, j.k.OpenSeal}); err != nil {
		return err
	}
	if err := runHook(ctx, j.hooks.BeforeActive); err != nil {
		return err
	}
	if stopped() {
		return nil
	}
	// narrow the window: do not flip Redis to ACTIVE for a session an admin already ended
	if s, err := j.repo.SessionByID(ctx, sid); err != nil {
		return err
	} else if s == nil || s.State != core.SessionOpening {
		j.log.Warn("opening: PG state is no longer OPENING; not moving to ACTIVE", "sessionId", sid)
		return nil
	}
	if ok, err := j.store.FinishOpening(ctx, id); err != nil {
		return err
	} else if !ok {
		j.log.Warn("opening: state is no longer OPENING; not moving to ACTIVE")
		return nil
	}
	// Point of no return: Redis is ACTIVE. The PG write, the WR_OPENING audit and the log line must not be
	// lost to a leadership/stop cancel of ctx, so they run detached with their own deadline.
	fctx, cancel := afterPointOfNoReturn(ctx)
	defer cancel()
	if err := runHook(ctx, j.hooks.AfterFinish); err != nil {
		return err
	}
	// a crash here leaves Redis ACTIVE / PG OPENING: the controller's reconcilePgState catches PG up
	ok, err = j.repo.UpdateSessionState(fctx, sid, core.SessionActive, []core.SessionState{core.SessionOpening})
	if err != nil {
		return err
	}
	if !ok {
		// the controller may have caught PG up already (reconcile): the opening still succeeded, audit it
		s, err := j.repo.SessionByID(fctx, sid)
		if err != nil {
			return err
		}
		if s == nil || s.State != core.SessionActive {
			// Redis already says ACTIVE; PG (the admin's ENDED) wins and the next tick converges Redis to it
			j.log.Warn("opening: PG state changed during finish; Redis converges on the next tick", "sessionId", sid)
			return nil
		}
	}
	details := map[string]any{
		"seed": nil, "size": 0, "baseSeq": nil, "batchNo": nil,
		"assigned": res.assigned, "dropped": res.dropped, "resumed": seal.Resume, "overflow": res.overflow,
		"durationMs": j.clock().Sub(t0).Milliseconds(),
	}
	if batch != nil {
		details["seed"], details["size"] = hex.EncodeToString(batch.Seed), batch.Size
		details["baseSeq"], details["batchNo"] = batch.BaseSeq, batch.BatchNo
	}
	if err := j.repo.Audit(fctx, SystemActor, "WR_OPENING", sid, details, nil); err != nil {
		return err
	}
	j.log.Info("opening done", mapAttrs(details)...)
	return nil
}

// PostCommitWriteTimeout bounds the writes that follow a job's point of no return (FinishOpening,
// recovery's ForceState(target)); they run detached from the leadership context.
const PostCommitWriteTimeout = 3 * time.Second

func afterPointOfNoReturn(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), PostCommitWriteTimeout)
}

func runHook(ctx context.Context, h func(ctx context.Context) error) error {
	if h == nil {
		return nil
	}
	return h(ctx)
}

// reserve returns the batch for this seal. Normally batch 1 (first run) or the stored row with the same base
// (rerun). A seal with a different base means the old `pre:snap` is gone: either the job already finished its
// batch (then size is 0) or Redis lost data and recovery put the still-unnumbered customers back into `pre`.
// Reusing the old block for a different set would hand out its numbers twice, so they get a new batch on the
// fresh block; the old one is closed (its unused numbers stay a gap).
func (j *WrOpeningJob) reserve(ctx context.Context, sid string, seal *store.OpenSeal) (batch, superseded *pg.OpenBatchRow, err error) {
	latest, err := j.repo.OpenBatch(ctx, sid)
	if err != nil {
		return nil, nil, err
	}
	if latest != nil && latest.BaseSeq == seal.Base+1 {
		return latest, nil, nil
	}
	if latest != nil && latest.Status == "RESERVED" {
		superseded = latest
	}
	if latest != nil && seal.Size == 0 {
		return nil, superseded, nil
	}
	no := 1
	if latest != nil {
		no = latest.BatchNo + 1
	}
	b, err := j.repo.ReserveOpenBatch(ctx, pg.OpenBatchRow{
		SessionID: sid, BatchNo: no, BaseSeq: seal.Base + 1, Size: int(seal.Size), Seed: j.seed(), Status: "RESERVED",
	})
	if err != nil {
		return nil, nil, err
	}
	if latest != nil {
		j.log.Warn("opening: re-sealed after data loss, new batch", "batchNo", b.BatchNo, "size", seal.Size)
	}
	return &b, superseded, nil
}

// ensureCeiling is §5.5: ceiling ≥ issued + 50 000, PG first. The seal moves issued without looking at the ceiling.
func (j *WrOpeningJob) ensureCeiling(ctx context.Context, id string, session *pg.SessionRow) error {
	c, err := j.store.Counters(ctx)
	if err != nil {
		return err
	}
	return j.raiseCeiling(ctx, id, session, c, max(c.Issued+ceilingBlock, session.IssuedCeiling))
}

// ceilingBeforeSeal is §5.5 before the seal: ceiling ≥ issued + SCARD(pre) + 50 000, PG first. Joins racing
// the SCARD fit in the block.
func (j *WrOpeningJob) ceilingBeforeSeal(ctx context.Context, id string, session *pg.SessionRow) error {
	c, err := j.store.Counters(ctx)
	if err != nil {
		return err
	}
	pre, err := j.store.PreCount(ctx)
	if err != nil {
		return err
	}
	return j.raiseCeiling(ctx, id, session, c, max(c.Issued+pre+ceilingBlock, session.IssuedCeiling))
}

func (j *WrOpeningJob) raiseCeiling(ctx context.Context, id string, session *pg.SessionRow, c store.Counters, want int64) error {
	if session.IssuedCeiling < want {
		if err := j.repo.RaiseCeiling(ctx, session.ID, want); err != nil {
			return err
		}
	}
	if c.Ceiling < want {
		if _, err := j.store.SetCeiling(ctx, id, want); err != nil {
			return err
		}
	}
	return nil
}

// targets returns the target number of each shuffled customer, in shuffle order; customers at index ≥
// len(seqs) get no number (dropped). Normal: baseSeq + i, never past the block. Resume: the block's free
// numbers (block minus seqs PG holds for customers outside the snapshot, so a rerun computes the same list),
// in order; only what does not fit goes to an overflow block above issued (reserved once, stored in openSeal).
func (j *WrOpeningJob) targets(ctx context.Context, id string, session *pg.SessionRow, batch *pg.OpenBatchRow,
	seal *store.OpenSeal, snap []string) (seqs []int64, overflow int64, err error) {
	if !seal.Resume {
		n := min(len(snap), batch.Size)
		seqs = make([]int64, n)
		for i := range seqs {
			seqs[i] = batch.BaseSeq + int64(i)
		}
		return seqs, 0, nil
	}
	inSnap := make(map[string]struct{}, len(snap))
	for _, c := range snap {
		inSnap[c] = struct{}{}
	}
	last := batch.BaseSeq + int64(batch.Size) - 1
	rows, err := j.repo.SeqsInRange(ctx, session.ID, batch.BaseSeq, last)
	if err != nil {
		return nil, 0, err
	}
	taken := map[int64]struct{}{}
	for _, r := range rows {
		if _, in := inSnap[r.CustomerID]; !in {
			taken[r.Seq] = struct{}{}
		}
	}
	seqs = make([]int64, 0, len(snap))
	for s := batch.BaseSeq; s <= last && len(seqs) < len(snap); s++ {
		if _, t := taken[s]; !t {
			seqs = append(seqs, s)
		}
	}
	overflow = int64(len(snap) - len(seqs))
	if overflow > 0 {
		var ob int64
		if seal.OvBase != nil {
			ob = *seal.OvBase
		} else if ob, err = j.store.ReserveOverflow(ctx, id, overflow); err != nil {
			return nil, 0, err
		}
		for k := int64(0); k < overflow; k++ {
			seqs = append(seqs, ob+1+k)
		}
		if err := j.ensureCeiling(ctx, id, session); err != nil {
			return nil, 0, err
		}
		j.log.Warn("opening: resumed set larger than the free numbers; overflow block", "overflow", overflow, "base", ob)
	}
	return seqs, overflow, nil
}

type assignResult struct{ assigned, dropped, overflow int64 }

// assign shuffles the sealed set and persists it lot by lot. nil result = stopped between lots.
func (j *WrOpeningJob) assign(ctx context.Context, id string, session *pg.SessionRow, batch *pg.OpenBatchRow,
	seal *store.OpenSeal, stopped func() bool) (*assignResult, error) {
	sid := session.ID
	snap, err := j.store.ScanPreSnap(ctx)
	if err != nil {
		return nil, err
	}
	slices.Sort(snap) // bytewise (UTF-8), as the TS Buffer.compare
	cids := slices.Compact(snap)
	if !seal.Resume && len(cids) != batch.Size {
		j.log.Error("opening: pre:snap does not match the batch size", "snap", len(cids), "size", batch.Size)
	}
	// the permutation depends only on the sealed set and the seed, never on who left since: a rerun assigns
	// the same numbers. Customers who are no longer PRE keep their number unused (a gap).
	order, err := core.SeededShuffle(cids, batch.Seed)
	if err != nil {
		return nil, fmt.Errorf("opening: shuffle: %w", err)
	}
	seqs, overflow, err := j.targets(ctx, id, session, batch, seal, order)
	if err != nil {
		return nil, err
	}
	var res assignResult
	res.overflow = overflow
	for i, lot := 0, 0; i < len(order); i, lot = i+openLot, lot+1 {
		if stopped() {
			return nil, nil
		}
		end := min(i+openLot, len(order))
		slice := order[i:end]
		st, err := j.store.EntryStatuses(ctx, slice)
		if err != nil {
			return nil, err
		}
		var todo []pg.SeqAssign
		for k, cid := range slice {
			s := st[k]
			switch {
			case i+k >= len(seqs):
				res.dropped++ // never spill into numbers handed out during OPENING
			case s != nil && s.Status == core.EntryPre:
				todo = append(todo, pg.SeqAssign{CID: cid, Seq: seqs[i+k]})
			case s != nil && s.Seq != nil && *s.Seq == seqs[i+k]:
				res.assigned++ // done by an earlier run
			default:
				res.dropped++ // left after the seal, revoked, or entry gone
			}
		}
		// PG first; only the rows PG accepted go to Redis (a newer non-PRE PG row means the customer left)
		written, err := j.repo.AssignOpenSeqs(ctx, sid, todo, j.clock())
		if err != nil {
			return nil, err
		}
		toRedis := make([]store.AssignOpenRow, 0, len(todo))
		for _, x := range todo {
			if _, ok := written[x.CID]; ok {
				toRedis = append(toRedis, store.AssignOpenRow{Cid: x.CID, Seq: x.Seq})
			}
		}
		res.dropped += int64(len(todo) - len(toRedis))
		n, skipped, err := j.store.AssignOpen(ctx, id, toRedis)
		if err != nil {
			return nil, err
		}
		res.assigned += n
		res.dropped += int64(len(skipped))
		if len(skipped) > 0 {
			// left between the status read and the Lua: PG says WAITING, Redis ABANDONED → give PG Redis's view
			now, err := j.store.EntryStatuses(ctx, skipped)
			if err != nil {
				return nil, err
			}
			rv := make([]pg.TicketRevert, len(skipped))
			for k, cid := range skipped {
				rv[k] = pg.TicketRevert{CID: cid, Status: string(core.EntryAbandoned)}
				if now[k] != nil {
					rv[k].Status, rv[k].Seq = string(now[k].Status), now[k].Seq
				}
			}
			if err := j.repo.RevertTickets(ctx, sid, rv, j.clock()); err != nil {
				return nil, err
			}
		}
		if h := j.hooks.AfterLot; h != nil {
			if err := h(ctx, lot); err != nil {
				return nil, err
			}
		}
	}
	return &res, nil
}

// mapAttrs turns a details map into slog key/value pairs, keys sorted.
func mapAttrs(m map[string]any) []any {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]any, 0, 2*len(keys))
	for _, k := range keys {
		out = append(out, k, m[k])
	}
	return out
}
