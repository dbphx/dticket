package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Spec 06 §9.1 (recovery.ts): recovery after Redis lost data or failed over. PG is the durable truth; Redis
// is rebuilt from it in three steps, in order. RECOVERING exists only in Redis: PG keeps the state the queue
// was in, and that is the state we return to. EntryRestorer (below) is the per-customer restore the http
// role calls.

// ticketStatus: the ticket writer may hold ADMITTED for a number whose admission is gone: that number is
// used up.
func ticketStatus(s core.EntryStatus) core.EntryStatus {
	if s == core.EntryAdmitted {
		return core.EntryUsedUp
	}
	return s
}

// RestorerStore is the Redis surface EntryRestorer needs (*store.Store).
type RestorerStore interface {
	RestoreEntry(ctx context.Context, cid string, e store.Entry) error
	GetEntry(ctx context.Context, cid string) (*store.Entry, error)
}

// RestorerRepo is the PG surface EntryRestorer needs (*pg.Repo).
type RestorerRepo interface {
	Ticket(ctx context.Context, sessionID, cid string) (*pg.TicketRow, error)
	IsRevoked(ctx context.Context, sessionID, cid string) (bool, error)
	ActiveAdmissionFor(ctx context.Context, sessionID, cid string, now time.Time) (*pg.AdmissionRow, error)
}

// EntryRestorer serves join branch 4 and `GET /me`: `e:{cid}` is missing but the customer holds a ticket.
// It restores the record from waiting_room_ticket only when the ticket's seq matches the row of the
// *current* session; a ticket from an older session finds no row and the caller treats the customer as
// new (Review#2).
type EntryRestorer struct {
	store RestorerStore
	repo  RestorerRepo
	clock func() int64
}

// NewEntryRestorer: clock nil = wall clock (ms).
func NewEntryRestorer(s RestorerStore, r RestorerRepo, clock func() int64) *EntryRestorer {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &EntryRestorer{store: s, repo: r, clock: clock}
}

// RestoreEntryFromPG returns the restored entry, or nil when PG has no matching row.
func (x *EntryRestorer) RestoreEntryFromPG(ctx context.Context, sessionID, cid string, ticketSeq *int64) (*store.Entry, error) {
	row, err := x.repo.Ticket(ctx, sessionID, cid)
	if err != nil || row == nil {
		return nil, err
	}
	if ticketSeq != nil && (row.Seq == nil || *row.Seq != *ticketSeq) {
		return nil, nil
	}
	entry := store.Entry{Seq: row.Seq, Status: ticketStatus(row.Status), FirstTryAt: row.FirstTryAtClock}
	revoked, err := x.repo.IsRevoked(ctx, sessionID, cid)
	if err != nil {
		return nil, err
	}
	if revoked {
		entry.Status = core.EntryRevoked
		return &entry, nil
	}
	// a live admission comes back as such: the customer must not be handed a second one
	adm, err := x.repo.ActiveAdmissionFor(ctx, sessionID, cid, time.UnixMilli(x.clock()))
	if err != nil {
		return nil, err
	}
	if adm != nil {
		seq, jti, exp, tok := adm.Seq, adm.JTI, adm.ExpiresAt.UnixMilli(), adm.Token
		entry.Seq, entry.Status, entry.Jti, entry.AdmExp, entry.AdmJwt = &seq, core.EntryAdmitted, &jti, &exp, &tok
		entry.HoldsUsed = int64(adm.HoldsUsed)
	}
	if err := x.store.RestoreEntry(ctx, cid, entry); err != nil {
		return nil, err
	}
	e, err := x.store.GetEntry(ctx, cid)
	if err != nil {
		return nil, err
	}
	if e != nil {
		return e, nil
	}
	return &entry, nil
}

// RecoveryStore is the Redis surface the recovery job uses (*store.Store).
type RecoveryStore interface {
	TakeFailoverEvent(ctx context.Context) (*adapters.RedisEvent, error)
	BootExists(ctx context.Context) (bool, error)
	ReadCfg(ctx context.Context) (*store.WrCfg, error)
	Counters(ctx context.Context) (store.Counters, error)
	ForceState(ctx context.Context, leaderID string, state core.WrState) (gen int64, ok bool, err error)
	ResetForSession(ctx context.Context, leaderID string, cfg store.WrCfg) (bool, error)
	WriteCfg(ctx context.Context, cfg store.WrCfg, leaderID string) (bool, error)
	RestorePassed(ctx context.Context, leaderID string, rows []store.PassedRow) error
	RestoreCounters(ctx context.Context, leaderID string, v store.RestoreCountersArgs) (oldIssued, issued int64, err error)
	SetCeiling(ctx context.Context, leaderID string, value int64) (int64, error)
	RestoreEntries(ctx context.Context, leaderID string, rows []store.RestoreTicket) (int64, error)
	RestoreAdmissions(ctx context.Context, leaderID string, rows []store.RestoreAdmission) (int64, error)
	SyncCarried(ctx context.Context, leaderID string, members map[string]int64) (added, removed int64, err error)
	RestoreRevocations(ctx context.Context, leaderID string, rows []store.RestoreRevocation) error
	SetBoot(ctx context.Context, leaderID, value string) (bool, error)
	WriteStatus(ctx context.Context, leaderID, json string) (bool, error)
	ReadGaps(ctx context.Context) ([]store.Gap, error)
}

// RecoveryRepo is the PG surface the recovery job uses (*pg.Repo).
type RecoveryRepo interface {
	LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error)
	LatestServing(ctx context.Context, sessionID string) (*pg.LatestServing, error)
	ServingLog(ctx context.Context, sessionID string, sinceClockMs int64) ([]pg.ServingPoint, error)
	RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error
	OpenBatch(ctx context.Context, sessionID string) (*pg.OpenBatchRow, error)
	MaxIssuedSeq(ctx context.Context, sessionID string) (int64, error)
	TicketsForRestore(ctx context.Context, sessionID string) iter.Seq2[[]pg.TicketRow, error]
	ActiveAdmissions(ctx context.Context, sessionID string, now time.Time) ([]pg.AdmissionRow, error)
	CarriedOrders(ctx context.Context, qid, sessionID string) ([]pg.CarriedOrder, error)
	RevokedCustomers(ctx context.Context, sessionID string) (map[string]struct{}, error)
	RevokedAdmissions(ctx context.Context, sessionID string, now time.Time) ([]pg.RevokedAdmission, error)
	Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error
}

// RecoveryDeps are the WrRecoveryJob dependencies.
type RecoveryDeps struct {
	Store RecoveryStore
	Repo  RecoveryRepo
	// Opening is re-run inline when PG says OPENING (§9.1 step 3).
	Opening OpeningJob
	// Sink: failover/reboot events (nil = a private sink).
	Sink *adapters.RedisEventSink
	// Qid "" = "main".
	Qid    string
	Logger *slog.Logger
	// Clock nil = time.Now.
	Clock func() time.Time
}

const (
	restoreLot     = 5_000
	passedWindowMs = 2 * 3_600_000 // `passed` keeps 2 h (§5.3)
)

// WrRecoveryJob is the §9.1 recovery job.
type WrRecoveryJob struct {
	store   RecoveryStore
	repo    RecoveryRepo
	opening OpeningJob
	sink    *adapters.RedisEventSink
	qid     string
	log     *slog.Logger
	clock   func() time.Time
}

var _ RecoveryJob = (*WrRecoveryJob)(nil)

func NewRecoveryJob(d RecoveryDeps) *WrRecoveryJob {
	j := &WrRecoveryJob{store: d.Store, repo: d.Repo, opening: d.Opening, sink: d.Sink, qid: d.Qid, log: d.Logger, clock: d.Clock}
	if j.sink == nil {
		j.sink = &adapters.RedisEventSink{}
	}
	if j.qid == "" {
		j.qid = "main"
	}
	if j.log == nil {
		j.log = slog.Default().With("component", "recovery")
	}
	if j.clock == nil {
		j.clock = time.Now
	}
	return j
}

func chunks[T any](xs []T) [][]T {
	var out [][]T
	for i := 0; i < len(xs); i += restoreLot {
		out = append(out, xs[i:min(i+restoreLot, len(xs))])
	}
	return out
}

// targetState maps the PG state to the Redis state recovery returns to.
func (j *WrRecoveryJob) targetState(s core.SessionState) core.WrState {
	if s == core.SessionRecovering {
		// PG never holds RECOVERING (ruling: Redis only); if a legacy row does, do not call numbers blindly
		j.log.Error("recovery: PG session state is RECOVERING; returning to PAUSED")
		return core.StatePaused
	}
	return core.ToWrState(s)
}

// NeededLive is the TS `needed()` without an argument: it reads the live session itself. PG unreachable =
// cannot recover now (false).
func (j *WrRecoveryJob) NeededLive(ctx context.Context) (bool, error) {
	session, err := j.repo.LiveSession(ctx, j.qid)
	if err != nil {
		j.log.Warn("recovery.needed: PG unreachable; cannot recover now", "err", err)
		return false, nil
	}
	return j.Needed(ctx, session)
}

// Needed is §9.1 detection, only while a session is live (session nil = none): `boot` missing, a
// failover/reboot event not handled yet, Redis `issued` below the latest serving log row, or Redis left in
// RECOVERING (a run that was aborted, possibly on another instance).
func (j *WrRecoveryJob) Needed(ctx context.Context, session *pg.SessionRow) (bool, error) {
	if session == nil {
		return false, nil
	}
	// failover/reboot reported to queue-http (POST /internal/redis-events) reaches us through Redis
	ev, err := j.store.TakeFailoverEvent(ctx)
	if err != nil {
		return false, err
	}
	if ev != nil {
		j.sink.OnEvent(*ev)
	}
	boot, err := j.store.BootExists(ctx)
	if err != nil || !boot {
		return err == nil, err
	}
	if j.sink.Pending() {
		return true, nil
	}
	cfg, err := j.store.ReadCfg(ctx)
	if err != nil {
		return false, err
	}
	if cfg != nil && cfg.State == core.StateRecovering {
		return true, nil
	}
	last, err := j.repo.LatestServing(ctx, session.ID)
	if err != nil {
		j.log.Warn("recovery.needed: serving log unreadable", "err", err)
		return false, nil
	}
	if last == nil {
		return false, nil
	}
	c, err := j.store.Counters(ctx)
	if err != nil {
		return false, err
	}
	return c.Issued < last.Issued, nil
}

// Run recovers Redis from PG. Stops quietly (nil) when ctx is done and on losing leadership; a rerun (the
// next leader, or Needed seeing RECOVERING) picks it up. Any other error is returned to the controller.
func (j *WrRecoveryJob) Run(ctx context.Context, reason RecoveryReason, jc JobCtx) error {
	err := j.recover(ctx, reason, jc)
	if errors.Is(err, store.ErrNotLeader) {
		j.log.Warn("recovery: lost leadership, stopping", "err", err)
		return nil
	}
	return quietIfDone(ctx, err)
}

func (j *WrRecoveryJob) recover(ctx context.Context, reason RecoveryReason, jc JobCtx) error {
	t0 := j.clock()
	id := jc.LeaderID
	aborted := func() bool { return ctx.Err() != nil }
	mark := j.sink.Mark()
	session, err := j.repo.LiveSession(ctx, j.qid)
	if err != nil || session == nil || aborted() {
		return err
	}
	sid := session.ID
	j.log.Warn("recovery started", "reason", reason, "sessionId", sid, "pgState", session.State)

	// 1. RECOVERING (+gen). cfg lost → seed it whole from the session, with a gen clients have never seen
	// (seconds since epoch). cfg of another session → its keys go first (they carry no epoch).
	cfg, err := j.store.ReadCfg(ctx)
	if err != nil {
		return err
	}
	if cfg != nil && cfg.SessionID == sid {
		if _, _, err := j.store.ForceState(ctx, id, core.StateRecovering); err != nil {
			return err
		}
	} else {
		st, gen, bf := core.StateRecovering, j.clock().Unix(), 1.0
		seed := CfgFromSession(session, CfgOverrides{State: &st, Gen: &gen, BrakeFactor: &bf})
		var ok bool
		if cfg != nil {
			ok, err = j.store.ResetForSession(ctx, id, seed)
		} else {
			ok, err = j.store.WriteCfg(ctx, seed, id)
		}
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("seed cfg: %w", store.ErrNotLeader)
		}
	}
	if aborted() {
		return nil
	}

	// 2a. serving, activeClock, passed (last 2 h) from waiting_room_serving_log
	last, err := j.repo.LatestServing(ctx, sid)
	if err != nil {
		return err
	}
	if last != nil {
		pts, err := j.repo.ServingLog(ctx, sid, last.ActiveClockMs-passedWindowMs)
		if err != nil {
			return err
		}
		for _, lot := range chunks(pts) {
			if aborted() {
				return nil
			}
			rows := make([]store.PassedRow, len(lot))
			for i, p := range lot {
				rows[i] = store.PassedRow{ActiveClockMs: p.ActiveClockMs, Serving: p.Serving}
			}
			if err := j.store.RestorePassed(ctx, id, rows); err != nil {
				return err
			}
		}
	}

	// 2b. issued := max(issued, issued_ceiling) (§5.5), ceiling raised (PG first), gap recorded
	before, err := j.store.Counters(ctx)
	if err != nil {
		return err
	}
	ceiling := max(before.Issued, session.IssuedCeiling) + ceilingBlock
	if err := j.repo.RaiseCeiling(ctx, sid, ceiling); err != nil {
		return err
	}
	// highest number anybody may hold: serving log, tickets/admissions in PG, and the whole latest opening
	// block (a resumed opening hands its free numbers out after this step; they must not be inside the gap,
	// or N would jump over those customers)
	batch, err := j.repo.OpenBatch(ctx, sid)
	if err != nil {
		return err
	}
	maxSeq, err := j.repo.MaxIssuedSeq(ctx, sid)
	if err != nil {
		return err
	}
	known := maxSeq
	args := store.RestoreCountersArgs{CeilingFloor: session.IssuedCeiling}
	if last != nil {
		known = max(known, last.Issued)
		args.Serving, args.ActiveClock = last.Serving, last.ActiveClockMs
	}
	if batch != nil {
		known = max(known, batch.BaseSeq+int64(batch.Size)-1)
	}
	args.KnownIssued = known
	if _, _, err := j.store.RestoreCounters(ctx, id, args); err != nil {
		return err
	}
	if _, err := j.store.SetCeiling(ctx, id, ceiling); err != nil {
		return err
	}
	if aborted() {
		return nil
	}

	// 2c. e:{cid} and `pre` from waiting_room_ticket (PG wins only if newer or Redis has none)
	var restoredEntries, entriesWritten int64
	for lot, err := range j.repo.TicketsForRestore(ctx, sid) {
		if err != nil {
			return err
		}
		if aborted() {
			return nil
		}
		rows := make([]store.RestoreTicket, len(lot))
		for i, t := range lot {
			rows[i] = store.RestoreTicket{Cid: t.CustomerID, UpdatedAtMs: t.UpdatedAt.UnixMilli(), Seq: t.Seq,
				Status: ticketStatus(t.Status), FirstTryAt: t.FirstTryAtClock}
		}
		n, err := j.store.RestoreEntries(ctx, id, rows)
		if err != nil {
			return err
		}
		entriesWritten += n
		restoredEntries += int64(len(lot))
	}

	// 2d. live admissions (written to PG before the JWT left, so nobody is admitted twice)
	now := j.clock()
	admissions, err := j.repo.ActiveAdmissions(ctx, sid, now)
	if err != nil {
		return err
	}
	for _, lot := range chunks(admissions) {
		if aborted() {
			return nil
		}
		rows := make([]store.RestoreAdmission, len(lot))
		for i, a := range lot {
			rows[i] = store.RestoreAdmission{Cid: a.CustomerID, Jti: a.JTI, Seq: a.Seq, AdmExp: a.ExpiresAt.UnixMilli(),
				AdmJwt: a.Token, HoldsUsed: int64(a.HoldsUsed)}
		}
		if _, err := j.store.RestoreAdmissions(ctx, id, rows); err != nil {
			return err
		}
	}

	// 2d'. carried buyers (spec 06 §6), so the queue does not admit over maxActive between ForceState below and
	// the next tick's sync. Best effort: the tick syncs them again anyway.
	if carried, err := j.repo.CarriedOrders(ctx, j.qid, sid); err != nil {
		j.log.Warn("recovery: carried orders unreadable; the next tick syncs them", "err", err)
	} else if err := syncCarriedRows(ctx, j.store, id, carried, j.log); err != nil {
		return err
	}

	// 2e. revocations: waiting_room_revocation and admission.revoked_at
	cids, err := j.repo.RevokedCustomers(ctx, sid)
	if err != nil {
		return err
	}
	revoked := make([]store.RestoreRevocation, 0, len(cids))
	for _, cid := range slices.Sorted(maps.Keys(cids)) {
		revoked = append(revoked, store.RestoreRevocation{Kind: "cid", ID: cid, TtlMs: store.RvcTTLMs})
	}
	radm, err := j.repo.RevokedAdmissions(ctx, sid, now)
	if err != nil {
		return err
	}
	// a revoked admission restores rv:{jti} only: a customer revocation always has its waiting_room_revocation
	// row (Repo.Revoke writes both in one tx), while an admission the buyer gave back (POST /wr/v1/release)
	// is revoked alone and must not bar the customer from joining again
	for _, a := range radm {
		revoked = append(revoked,
			store.RestoreRevocation{Kind: "jti", ID: a.JTI, TtlMs: a.ExpiresAt.Sub(now).Milliseconds()})
	}
	for _, lot := range chunks(revoked) {
		if aborted() {
			return nil
		}
		if err := j.store.RestoreRevocations(ctx, id, lot); err != nil {
			return err
		}
	}

	// 3. new boot; OPENING → re-run the opening job (same result as before); back to the PG state (+gen)
	if ok, err := j.store.SetBoot(ctx, id, ""); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("setBoot: %w", store.ErrNotLeader)
	}
	pgState := session.State
	if pgState == core.SessionOpening {
		if _, _, err := j.store.ForceState(ctx, id, core.StateOpening); err != nil {
			return err
		}
		if err := j.opening.Run(ctx, jc); err != nil {
			return err
		}
		if aborted() {
			return nil
		}
		s, err := j.repo.LiveSession(ctx, j.qid)
		if err != nil {
			return err
		}
		if s != nil {
			pgState = s.State
		}
	}
	target := j.targetState(pgState)
	if _, _, err := j.store.ForceState(ctx, id, target); err != nil {
		return err
	}
	j.sink.Clear(mark)
	// Point of no return: Redis is back in the target state. The status snapshot, the WR_RECOVERY audit and
	// the P1 log must not be lost to a leadership/stop cancel of ctx.
	ctx, cancel := afterPointOfNoReturn(ctx)
	defer cancel()

	cfgNow, err := j.store.ReadCfg(ctx)
	if err != nil {
		return err
	}
	c, err := j.store.Counters(ctx)
	if err != nil {
		return err
	}
	if cfgNow != nil {
		b, err := json.Marshal(BuildStatus(*cfgNow, StatusCounts{Serving: c.Serving, Issued: c.Issued}, nil, j.clock().UnixMilli(), j.qid))
		if err != nil {
			return err
		}
		if _, err := j.store.WriteStatus(ctx, id, string(b)); err != nil {
			return err
		}
	}
	gaps, err := j.store.ReadGaps(ctx)
	if err != nil {
		return err
	}
	gapList := make([]map[string]int64, len(gaps))
	for i, g := range gaps {
		gapList[i] = map[string]int64{"from": g.From, "to": g.To}
	}
	details := map[string]any{
		"reason": reason, "durationMs": j.clock().Sub(t0).Milliseconds(), "restoredEntries": restoredEntries,
		"restoredAdmissions": len(admissions), "entriesWritten": entriesWritten, "revocations": len(revoked),
		"state": target, "issuedBefore": before.Issued, "issued": c.Issued, "gaps": gapList,
	}
	if err := j.repo.Audit(ctx, SystemActor, "WR_RECOVERY", sid, details, nil); err != nil {
		return err
	}
	// P1 alert: no alert sink yet (spec §10); the error-level log line is the hook.
	j.log.Error("recovery done (P1)", mapAttrs(details)...)
	return nil
}
