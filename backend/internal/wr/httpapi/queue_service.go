package httpapi

// Spec 06 §7.2–7.5: join, redeem, me, leave (queue.service.ts). Route handlers only adapt HTTP to these.

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/keys"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

const (
	PollAfterMs  = 3000
	joinLimit    = 5 // per account per minute (§7.2 step 1)
	joinWindowS  = 60
	maxTicketLen = 2048
	// strandedAfterMs: a reservation without a committed JWT older than this is stranded (its request died).
	strandedAfterMs = 5_000
	commitAttempts  = 3
)

var commitBackoff = []time.Duration{50 * time.Millisecond, 150 * time.Millisecond}

// inFlightBusy: WR_BUSY for a reservation still in flight: retry in 0.5–1 s.
func inFlightBusy() *ApiError {
	return wrError(core.ErrBusy, map[string]any{"retryAfterMs": 500 + rand.IntN(501)}, withRetryAfter(1))
}

// EntryView is the me body (without serverTime).
type EntryView struct {
	Ticket    string
	Status    core.EntryStatus
	Seq       *int64
	Admission *string
}

// RedeemResult is a committed admission.
type RedeemResult struct {
	Admission   string
	ExpiresAtMs int64
}

// settled is settle()'s answer: the admission PG holds (res), or what happened to the reservation instead.
type settledKind int

const (
	settledAdmission settledKind = iota
	settledRolledBack
	settledInFlight
	// settledUsedUp: PG's admission for the seq is spent (released after purchase, or expired).
	settledUsedUp
)

type settled struct {
	kind settledKind
	res  RedeemResult
}

func stateError(state core.WrState) *ApiError {
	switch state {
	case core.StateOff:
		return wrError(core.ErrOff, nil)
	case core.StateDraining:
		return wrError(core.ErrClosed, nil)
	}
	return recovering() // RECOVERING, or anything unexpected: never claim OFF when unsure
}

// QueueService is queue.service.ts, bound to one queue: d.Store, d.Restorer and d.Qid are that queue's.
type QueueService struct {
	d     Deps
	log   *slog.Logger
	k     core.Keys
	flags *FlagRecorder
}

// challengeScore is the session flag score at which redeem requires Turnstile (GO-API-124 F7); 0 = off, the
// default (config enables it: dev with the mock verifier, or a page that renders the widget).
func (s *QueueService) challengeScore() int { return max(0, s.d.FlagChallengeScore) }

// challenge: why the customer must pass Turnstile at redeem — flagged (flag score at the challenge score,
// GO-API-124 F7: fail closed) or only unverified (its join skipped Turnstile: may fail open while the breaker is
// open). One Redis round trip; an error never challenges.
func (s *QueueService) challenge(ctx context.Context, cfg *store.WrCfg, cid string) (flagged, unverified bool) {
	score, unv := s.flags.Challenge(ctx, s.k, cfg.SessionID, cid)
	return s.challengeScore() > 0 && score >= s.challengeScore(), unv
}

func newQueueService(d Deps, flags *FlagRecorder, log *slog.Logger) *QueueService {
	return &QueueService{d: d, log: log, k: core.NewKeys(d.Qid), flags: flags}
}

// RequireCfg (§7 preamble): cfg unreadable (Redis error or lost) → 503 WR_RECOVERING, never WR_OFF.
func (s *QueueService) RequireCfg(ctx context.Context) (*store.WrCfg, error) {
	cfg, err := s.d.Store.ReadCfg(ctx)
	if err != nil {
		s.log.Warn("cfg read failed", "err", err.Error())
		return nil, recovering()
	}
	if cfg == nil {
		return nil, recovering()
	}
	return cfg, nil
}

// validTicket (ruling 5): signature + kid not compromised (VerifyTicket), cid, epoch, qid. Anything else → nil.
func (s *QueueService) validTicket(raw any, cid string, cfg *store.WrCfg) *core.TicketPayload {
	str, ok := raw.(string)
	if !ok || len(str) == 0 || len(str) > maxTicketLen {
		return nil
	}
	p, err := core.VerifyTicket(str, s.d.Ring)
	if err != nil {
		return nil
	}
	if p.Cid == cid && p.Ep == cfg.Epoch && p.Qid == s.d.Qid {
		return &p
	}
	return nil
}

func (s *QueueService) signTicketFor(cfg *store.WrCfg, cid string, seq *int64) (string, error) {
	return core.SignTicket(core.TicketPayload{
		V: 1, Kid: s.d.Ring.ActiveKid, Qid: s.d.Qid, Ep: cfg.Epoch, Cid: cid, Seq: seq, Iat: time.Now().Unix(),
	}, s.d.Ring)
}

// ---------- POST /wr/v1/join (§7.2) ----------

// JoinResult is the join body (without serverTime).
type JoinResult struct {
	EntryView
	PollAfterMs int
}

func (s *QueueService) Join(ctx context.Context, cfg *store.WrCfg, who Caller, body map[string]any) (JoinResult, error) {
	var unverified bool
	r, err := s.joinOnce(ctx, cfg, who, body, &unverified)
	if err != nil {
		return r, err
	}
	s.flag(func() { s.flags.OnJoin(s.k, cfg, who, nowMs()) })
	if unverified {
		// GO-API-132: let in while the breaker was open; the marker is written already, the flag row follows
		s.flag(func() { s.flags.OnUnverified(cfg, who) })
	}
	return r, nil
}

func (s *QueueService) joinOnce(ctx context.Context, cfg *store.WrCfg, who Caller, body map[string]any, unverified *bool) (JoinResult, error) {
	var zero JoinResult
	if err := s.rateLimitJoin(ctx, who.Cid); err != nil {
		return zero, err
	}
	// step 2 up front from cfg (cheap, and before the identity/turnstile calls); the Lua re-checks it
	if cfg.State == core.StateOff || cfg.State == core.StateDraining || cfg.State == core.StateRecovering {
		return zero, stateError(cfg.State)
	}

	c, err := s.d.Adapters.Customers.Get(ctx, who.Cid, who.Claims)
	if err != nil {
		return zero, err
	}
	if cfg.RequirePhoneVerified && !c.PhoneVerified {
		return zero, wrError(core.ErrPhoneNotVerified, nil)
	}
	if c.Blocked {
		return zero, wrError(core.ErrAccountBlocked, nil)
	}
	if err := s.checkBlocked(ctx, who.Cid); err != nil {
		return zero, err
	}

	t := s.validTicket(body["existingTicket"], who.Cid, cfg)
	if t == nil {
		out := s.turnstile(ctx, asString(body["turnstileToken"]), "wr-join", strOr(who.IP, ""), true)
		if err := botCheckError(out, nil); err != nil {
			return zero, err
		}
		if out == turnstileFailOpen {
			// review I2: the marker is written before the join is answered; no marker, no join
			if err := s.flags.MarkUnverified(ctx, s.k, cfg.SessionID, who.Cid); err != nil {
				s.log.Warn("turnstile: unverified marker not written; join refused", "err", err.Error())
				return zero, recovering()
			}
			*unverified = true
		}
	}

	// A pre-queue ticket (seq null) cannot reach Lua branch 4, so restore it here when e:{cid} is gone.
	if t != nil && t.Seq == nil {
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return zero, err
		}
		if e == nil {
			if _, err := s.restore(ctx, cfg, who.Cid, nil); err != nil {
				return zero, err
			}
		}
	}

	var ticketSeq *int64
	if t != nil {
		ticketSeq = t.Seq
	}
	out, err := s.d.Store.Join(ctx, who.Cid, ticketSeq)
	if err != nil {
		return zero, err
	}
	if out.Kind == store.JoinNeedPGRestore {
		if t == nil {
			return zero, recovering() // branch 4 needs a ticket; cannot happen
		}
		restored, err := s.restore(ctx, cfg, who.Cid, t.Seq)
		if err != nil {
			return zero, err
		}
		if restored != nil && restored.Status == core.EntryRevoked {
			return zero, wrError(core.ErrRevoked, nil)
		}
		// restored: e exists now, so join answers from it; not restored: the customer is new
		var again *int64
		if restored != nil {
			again = t.Seq
		}
		if out, err = s.d.Store.Join(ctx, who.Cid, again); err != nil {
			return zero, err
		}
	}

	// reserved by a redeem whose JWT is not committed: settle it from PG; never hand out a null token
	if out.Kind == store.JoinAdmitted && out.Entry.AdmJwt == nil {
		p, err := s.d.Store.PendingAdmission(ctx, who.Cid)
		if err != nil {
			return zero, err
		}
		r := settled{kind: settledInFlight}
		if p != nil {
			if r, err = s.settle(ctx, cfg, who, *p); err != nil {
				return zero, err
			}
		}
		switch r.kind {
		case settledInFlight:
			return zero, inFlightBusy()
		case settledUsedUp:
			// M-5: the number is spent; this join re-queues the customer with a fresh seq (branch 5)
			if out, err = s.d.Store.Join(ctx, who.Cid, nil); err != nil {
				return zero, err
			}
		case settledAdmission:
			tk, err := s.signTicketFor(cfg, who.Cid, out.Entry.Seq)
			if err != nil {
				return zero, err
			}
			adm := r.res.Admission
			return JoinResult{EntryView{tk, core.EntryAdmitted, out.Entry.Seq, &adm}, PollAfterMs}, nil
		case settledRolledBack:
			// stranded reservation rolled back: the customer is WAITING on the same number again
			if out, err = s.d.Store.Join(ctx, who.Cid, out.Entry.Seq); err != nil {
				return zero, err
			}
		}
		if out.Kind == store.JoinAdmitted && out.Entry.AdmJwt == nil {
			return zero, inFlightBusy()
		}
	}

	switch out.Kind {
	case store.JoinState:
		return zero, stateError(out.State)
	case store.JoinRevoked:
		return zero, wrError(core.ErrRevoked, nil)
	case store.JoinCeilingReached, store.JoinNeedPGRestore: // NEED_PG_RESTORE: a concurrent writer removed e:{cid} again
		return zero, recovering()
	case store.JoinNew, store.JoinExisting:
		// EXISTING too (G6): a join.lua run that committed but whose reply was lost (go-redis retry, or a
		// 503 the client retried) answers EXISTING now, and its row never reached PG. The upsert is
		// idempotent and the writer coalesces per cid, so a reload join costs at most one extra row.
		if err := s.enqueue(cfg, who, *out.Entry); err != nil {
			return zero, err
		}
	}
	e := out.Entry
	tk, err := s.signTicketFor(cfg, who.Cid, e.Seq)
	if err != nil {
		return zero, err
	}
	var adm *string
	if out.Kind == store.JoinAdmitted {
		adm = e.AdmJwt
	}
	return JoinResult{EntryView{tk, e.Status, e.Seq, adm}, PollAfterMs}, nil
}

// rateLimitJoin: INCR + EXPIRE NX + PTTL in one MULTI: a fixed 60 s window from the account's first join.
func (s *QueueService) rateLimitJoin(ctx context.Context, cid string) error {
	key := s.k.RlJoin(cid)
	var incr *redis.IntCmd
	var pttl *redis.DurationCmd
	_, err := s.d.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		incr = p.Incr(ctx, key)
		p.ExpireNX(ctx, key, joinWindowS*time.Second)
		pttl = p.PTTL(ctx, key)
		return nil
	})
	if err != nil {
		return err
	}
	if incr.Val() > joinLimit {
		ms := pttl.Val()
		if ms > 0 {
			ms /= time.Millisecond
		} else {
			ms = 0 // -1 / -2: no TTL
		}
		if auditlog.Enabled() {
			auditlog.Limit(ctx, "wr.join_limit", "REFUSED", string(core.ErrRateLimited), map[string]string{"limit": strconv.Itoa(joinLimit),
				"windowS": strconv.Itoa(joinWindowS), "count": strconv.FormatInt(incr.Val(), 10)})
		}
		return wrError(core.ErrRateLimited, nil, withRetryAfter(max(1, int(math.Ceil(float64(ms)/1000)))))
	}
	return nil
}

// ---------- POST /wr/v1/redeem (§7.3) ----------

// checkBlocked: the admin block (blocklist: marker + PG locked set) holds at once on join, redeem and /me,
// whatever the (15 min) access token still says and whether or not a session revocation was written
// (round 4 I2, round 5 m2). A lookup that cannot answer fails closed (503).
func (s *QueueService) checkBlocked(ctx context.Context, cid string) error {
	if s.d.Blocked == nil {
		return nil
	}
	blocked, err := s.d.Blocked(ctx, cid)
	if err != nil {
		s.log.Warn("block lookup failed", "err", err.Error())
		return recovering()
	}
	if blocked {
		return wrError(core.ErrAccountBlocked, nil)
	}
	return nil
}

func (s *QueueService) Redeem(ctx context.Context, cfg *store.WrCfg, who Caller, body map[string]any) (RedeemResult, error) {
	if err := s.checkBlocked(ctx, who.Cid); err != nil {
		return RedeemResult{}, err
	}
	t := s.validTicket(body["ticket"], who.Cid, cfg)
	if t == nil {
		return RedeemResult{}, wrError(core.ErrTicketInvalid, nil)
	}
	// strict: every redeem passes Turnstile, fail closed (503 when siteverify cannot answer; the page retries).
	// GO-API-124 F7: a customer whose flag score reached the challenge score must pass it too, fail closed.
	// GO-API-132: so must one whose join skipped Turnstile (TURNSTILE_UNVERIFIED); that one alone may fail open,
	// only while the breaker is open. Unsolved: 403 BOT_CHECK_FAILED ({reason: FLAGGED} unless strict).
	ip := strOr(who.IP, "")
	if cfg.TurnstileMode == "strict" {
		if err := botCheckError(s.turnstile(ctx, asString(body["turnstileToken"]), "wr-redeem", ip, false), nil); err != nil {
			return RedeemResult{}, err
		}
	} else if flagged, unverified := s.challenge(ctx, cfg, who.Cid); flagged || unverified {
		out := s.turnstile(ctx, asString(body["turnstileToken"]), "wr-redeem-flagged", ip, !flagged)
		if err := botCheckError(out, map[string]any{"reason": "FLAGGED"}); err != nil {
			return RedeemResult{}, err
		}
	}
	r, err := s.redeemOnce(ctx, cfg, who, *t, false)
	if err != nil {
		return r, err
	}
	if t.Seq != nil {
		seq := *t.Seq
		s.flag(func() { s.flags.OnRedeem(s.k, cfg, who, seq, nowMs()) })
	}
	return r, nil
}

func (s *QueueService) redeemOnce(ctx context.Context, cfg *store.WrCfg, who Caller, t core.TicketPayload, healed bool) (RedeemResult, error) {
	var zero RedeemResult
	jti, err := uuid.NewV7()
	if err != nil {
		return zero, err
	}
	// seq 0 is never issued: a pre-queue ticket after opening gets WR_TICKET_STALE with the right one
	seq := int64(0)
	if t.Seq != nil {
		seq = *t.Seq
	}
	out, err := s.d.Store.Redeem(ctx, who.Cid, seq, jti.String())
	if err != nil {
		return zero, err
	}
	auditlog.With(ctx, auditlog.KeyAdmissionJTI, out.Jti) // "" (an admission that already exists): nothing
	if out.Kind == store.RedeemReserved && s.d.AfterReserve != nil {
		s.d.AfterReserve(who.Cid, out.Jti)
	}
	// §9.1: a newly set firstTryAt (or the USED_UP flip) must reach PG whatever the outcome, or a Redis loss
	// would restart the customer's redeem window. RESERVED: issueAdmission enqueues the entry once, after
	// the commit (a full writer then cannot strand the fresh reservation).
	metaChanged := out.FirstTryAt != nil || out.UsedUp
	if metaChanged && out.Kind != store.RedeemReserved {
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return zero, err
		}
		if e != nil {
			if err := s.enqueue(cfg, who, *e); err != nil {
				return zero, err
			}
		}
	}
	switch out.Kind {
	case store.RedeemAdmittedExisting:
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return zero, err
		}
		if e != nil && e.AdmJwt != nil && *e.AdmJwt == out.AdmJwt && e.AdmExp != nil && *e.AdmExp != 0 {
			return RedeemResult{out.AdmJwt, *e.AdmExp}, nil
		}
		exp, err := jwtExpMs(out.AdmJwt)
		if err != nil {
			return zero, err
		}
		return RedeemResult{out.AdmJwt, exp}, nil
	case store.RedeemPending:
		r, err := s.settle(ctx, cfg, who, store.PendingAdmission{Jti: out.Jti, Seq: out.Seq, ReservedAt: out.ReservedAt})
		if err != nil {
			return zero, err
		}
		switch r.kind {
		case settledInFlight:
			return zero, inFlightBusy()
		case settledUsedUp:
			return zero, wrError(core.ErrTicketExpired, map[string]any{"reason": "USED_UP"})
		case settledAdmission:
			return r.res, nil
		}
		// stranded reservation undone (firstTryAt kept): redeem again, once. The firstTryAt it set may have
		// been in a lost reply (I1), so persist the rolled-back entry first (§9.1).
		if e, err := s.d.Store.GetEntry(ctx, who.Cid); err != nil {
			return zero, err
		} else if e != nil && e.FirstTryAt != nil {
			if err := s.enqueue(cfg, who, *e); err != nil {
				return zero, err
			}
		}
		if healed {
			return zero, inFlightBusy()
		}
		return s.redeemOnce(ctx, cfg, who, t, true)
	case store.RedeemReserved:
		return s.issueAdmission(ctx, cfg, who, seq, out.Jti, out.Exp, metaChanged)
	case store.RedeemError:
		return zero, s.redeemError(ctx, cfg, who, out)
	}
	return zero, errors.New("redeem: unexpected outcome " + string(out.Kind))
}

// jwtExpMs is decodeJwt(token).exp × 1000 (0 when absent).
func jwtExpMs(token string) (int64, error) {
	c := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, c); err != nil {
		return 0, err
	}
	if exp, ok := c["exp"].(float64); ok {
		return int64(exp) * 1000, nil
	}
	return 0, nil
}

// settle (review fix 1(b)/2): a reservation whose JWT never reached Redis. PG is the truth:
//   - a row for (session, customer, seq) exists → the entry takes its jti/exp/token and the token is returned;
//   - no row and the reservation is older than 5 s → its request died: roll it back (firstTryAt stays);
//   - no row, younger → still in flight.
//
// Never marks anything revoked or released in PG.
func (s *QueueService) settle(ctx context.Context, cfg *store.WrCfg, who Caller, p store.PendingAdmission) (settled, error) {
	row, err := s.d.Repo.AdmissionForSeq(ctx, cfg.SessionID, who.Cid, p.Seq)
	if err != nil {
		s.log.Warn("settle: PG lookup failed", "err", err.Error())
		return settled{}, recovering()
	}
	if row == nil {
		if nowMs()-p.ReservedAt < strandedAfterMs {
			return settled{kind: settledInFlight}, nil
		}
		if _, err := s.d.Store.RollbackAdmission(ctx, who.Cid, p.Jti); err != nil {
			return settled{}, err
		}
		s.log.Warn("settle: stranded reservation rolled back", "cid", who.Cid, "jti", p.Jti)
		return settled{kind: settledRolledBack}, nil
	}
	if row.RevokedAt != nil {
		return settled{}, s.revoked(ctx, who, p.Jti)
	}
	expMs := row.ExpiresAt.UnixMilli()
	if row.ReleasedAt != nil || expMs <= nowMs() {
		// M-2: spent (bought, or ran out): the number is used up and the jti never goes back into `active`.
		// S1: an entry revoked meanwhile stays REVOKED; the writer gets the status actually applied.
		applied, err := s.d.Store.ReleaseReservation(ctx, who.Cid, p.Jti, core.EntryUsedUp)
		if err != nil {
			return settled{}, err
		}
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return settled{}, err
		}
		if e != nil {
			ee := *e
			if applied != "" && e.Status != applied {
				ee.Status = applied
			}
			if err := s.enqueue(cfg, who, ee); err != nil {
				return settled{}, err
			}
		}
		if applied == core.EntryRevoked || (e != nil && e.Status == core.EntryRevoked) {
			return settled{}, wrError(core.ErrRevoked, nil)
		}
		return settled{kind: settledUsedUp}, nil
	}
	ok, err := s.d.Store.SettleAdmission(ctx, who.Cid, p.Jti, row.JTI, expMs, row.Token)
	if err != nil {
		return settled{}, err
	}
	if !ok {
		// someone else moved the entry on: answer from what it holds now
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return settled{}, err
		}
		rv := e != nil && e.Status == core.EntryRevoked
		if !rv {
			if rv, err = s.d.Store.CidRevoked(ctx, who.Cid); err != nil {
				return settled{}, err
			}
		}
		if rv {
			return settled{}, s.revoked(ctx, who, p.Jti)
		}
		if e != nil && e.Status == core.EntryAdmitted && e.AdmJwt != nil && e.AdmExp != nil && *e.AdmExp != 0 {
			// a settle that committed behind a lost reply never enqueued (I1): persist it now
			if err := s.enqueue(cfg, who, *e); err != nil {
				return settled{}, err
			}
			return settled{kind: settledAdmission, res: RedeemResult{*e.AdmJwt, *e.AdmExp}}, nil
		}
		return settled{}, recovering()
	}
	s.log.Warn("settle: admission settled from PG", "cid", who.Cid, "reserved", p.Jti, "jti", row.JTI)
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return settled{}, err
	}
	if e != nil {
		if err := s.enqueue(cfg, who, *e); err != nil {
			return settled{}, err
		}
	}
	return settled{kind: settledAdmission, res: RedeemResult{row.Token, expMs}}, nil
}

// revoked (M-4): a revoked reservation must not hold a maxActive slot. Returns the error to answer with.
func (s *QueueService) revoked(ctx context.Context, who Caller, jti string) error {
	if _, err := s.d.Store.ReleaseReservation(ctx, who.Cid, jti, core.EntryRevoked); err != nil {
		s.log.Warn("release of a revoked reservation failed", "err", err.Error(), "jti", jti)
	}
	return wrError(core.ErrRevoked, nil)
}

// issueAdmission: sign, INSERT synchronously, then commit the JWT to Redis. Sign/insert failure → rollback + 503.
func (s *QueueService) issueAdmission(ctx context.Context, cfg *store.WrCfg, who Caller, seq int64, jti string, expMs int64, metaChanged bool) (RedeemResult, error) {
	var zero RedeemResult
	now := time.Now()
	iat := now.Unix()
	token, err := s.d.Signer.Sign(ctx, keys.AdmissionClaims{
		Sub: who.Cid, Qid: s.d.Qid, Ep: cfg.Epoch, Jti: jti, Seq: seq, Iat: iat, Nbf: iat, Exp: expMs / 1000,
		IatMs: now.UnixMilli(),
	})
	if err == nil {
		err = s.d.Repo.InsertAdmission(ctx, pg.AdmissionRow{
			JTI: jti, SessionID: cfg.SessionID, CustomerID: who.Cid, Seq: seq, KID: s.d.Signer.Kid(), Token: token,
			RedeemedAt: now, ExpiresAt: time.UnixMilli(expMs),
		})
	}
	if err != nil {
		// Ambiguous: the INSERT may have committed (lost reply), or an earlier attempt's row holds this seq
		// (23505). If PG has an admission for the seq, adopt it; otherwise undo the reservation.
		s.log.Error("redeem: admission sign/insert failed", "err", err.Error(), "jti", jti)
		r, serr := s.settle(ctx, cfg, who, store.PendingAdmission{Jti: jti, Seq: seq, ReservedAt: nowMs()})
		if serr != nil {
			var ae *ApiError
			if errors.As(serr, &ae) && ae.Code != string(core.ErrRecovering) {
				return zero, serr
			}
			r = settled{kind: settledInFlight}
		}
		if r.kind == settledUsedUp {
			return zero, wrError(core.ErrTicketExpired, map[string]any{"reason": "USED_UP"})
		}
		if r.kind == settledAdmission {
			return r.res, nil
		}
		if _, rbErr := s.d.Store.RollbackAdmission(ctx, who.Cid, jti); rbErr != nil {
			// the reservation stays; the next join/redeem settles it (stranded after 5 s)
			s.log.Error("redeem: rollback failed", "err", rbErr.Error(), "jti", jti)
		}
		// the 503 stands either way; still try to persist a firstTryAt this call set
		if metaChanged {
			s.tryEnqueueCurrent(ctx, cfg, who)
		}
		return zero, recovering()
	}
	if err := s.commitWithRetry(ctx, who, jti, token); err != nil {
		return zero, err
	}
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return zero, err
	}
	if e == nil {
		e = &store.Entry{Seq: &seq, Status: core.EntryAdmitted, Jti: &jti, AdmExp: &expMs, AdmJwt: &token}
	}
	if err := s.enqueue(cfg, who, *e); err != nil {
		return zero, err
	}
	return RedeemResult{token, expMs}, nil
}

// commitWithRetry: the PG row exists, so a failure here must not roll back: retry, then 503 (the next
// join/redeem settles the entry from PG). false from Lua = the reservation is gone (revoked meanwhile, or
// settled elsewhere).
func (s *QueueService) commitWithRetry(ctx context.Context, who Caller, jti, token string) error {
	var ok bool
	for i := 0; ; i++ {
		var err error
		ok, err = s.d.Store.CommitAdmission(ctx, who.Cid, jti, token)
		if err == nil {
			break
		}
		if i+1 >= commitAttempts {
			s.log.Error("redeem: commitAdmission failed; left for self-heal", "err", err.Error(), "jti", jti)
			return recovering()
		}
		time.Sleep(commitBackoff[min(i, len(commitBackoff)-1)])
	}
	if ok {
		return nil
	}
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return err
	}
	rv := e != nil && e.Status == core.EntryRevoked
	if !rv {
		if rv, err = s.d.Store.CidRevoked(ctx, who.Cid); err != nil {
			return err
		}
	}
	if rv {
		return s.revoked(ctx, who, jti)
	}
	if e != nil && e.Status == core.EntryAdmitted && e.Jti != nil && *e.Jti == jti && e.AdmJwt != nil && *e.AdmJwt == token {
		return nil
	}
	return recovering()
}

// checkoutFullRetryMs: the WR_BUSY CHECKOUT_FULL hint: door / effective rate ± 30 %, within 2–10 s.
func checkoutFullRetryMs(door, effRate float64, rand func() float64) int {
	base := 1000 * door / math.Max(effRate, 1)
	ms := int(base * (1 + (rand()*2-1)*0.3))
	return min(10_000, max(2_000, ms))
}

func (s *QueueService) redeemError(ctx context.Context, cfg *store.WrCfg, who Caller, out store.RedeemOutcome) error {
	details := out.Details
	switch out.Code {
	case core.ErrTicketStale:
		var seq *int64
		if v, ok := details["seq"].(float64); ok {
			n := int64(v)
			seq = &n
		}
		tk, err := s.signTicketFor(cfg, who.Cid, seq)
		if err != nil {
			return err
		}
		return wrError(core.ErrTicketStale, map[string]any{"ticket": tk}, withSetCookie(ticketCookie(tk)))
	case core.ErrBusy:
		// GO-API-124 F2: valve 1's refusal names the door (live refused buyers, redeem.lua): the wait is about
		// door / effective rate. The old stats estimate was ≈ 0 by construction: every hint was 500 ms.
		door := 0.0
		if v, ok := details["door"].(float64); ok {
			door = v
		}
		ms := core.RetryAfterMs(door, cfg.Rate*cfg.BrakeFactor, rand.Float64)
		d := map[string]any{"retryAfterMs": ms}
		// why the turn waits: CHECKOUT_FULL (maxActive buyers are on the checkout already), QUEUE_AHEAD (the free
		// places are kept for lower called numbers still coming, GO-API-142) or RATE (valve 1)
		if reason, ok := details["reason"].(string); ok {
			d["reason"] = reason
			if reason == "CHECKOUT_FULL" || reason == "QUEUE_AHEAD" {
				if n, ok := details["maxActive"].(float64); ok {
					d["maxActive"] = int64(n)
				}
				// a place frees only when a buyer finishes or times out: about door / rate away, between
				// 2 and 10 s (review round 1, item 6)
				ms = checkoutFullRetryMs(door, cfg.Rate*cfg.BrakeFactor, rand.Float64)
				d["retryAfterMs"] = ms
			}
		}
		return wrError(core.ErrBusy, d, withRetryAfter(max(1, int(math.Ceil(float64(ms)/1000)))))
	case core.ErrTicketExpired:
		if reason, ok := details["reason"].(string); ok {
			return wrError(core.ErrTicketExpired, map[string]any{"reason": reason})
		}
		e, err := s.d.Store.GetEntry(ctx, who.Cid)
		if err != nil {
			return err
		}
		reason := "NO_ENTRY"
		if e != nil {
			reason = string(e.Status)
			if e.Status == core.EntryExpired {
				if err := s.enqueue(cfg, who, *e); err != nil {
					return err
				}
			}
		}
		return wrError(core.ErrTicketExpired, map[string]any{"reason": reason})
	}
	return wrError(out.Code, detailsOf(details))
}

// detailsOf keeps a nil map absent (never `"details": null`).
func detailsOf(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}

// ---------- GET /wr/v1/me (§7.4) ----------

// Me: tickets are the dt_wrt cookie and the X-Queue-Ticket header (nil = absent).
func (s *QueueService) Me(ctx context.Context, cfg *store.WrCfg, who Caller, tickets []any) (EntryView, error) {
	var zero EntryView
	if err := s.checkBlocked(ctx, who.Cid); err != nil {
		return zero, err
	}
	// revoked is final for the session (§4.3): no ticket, no admission
	rv, err := s.d.Store.CidRevoked(ctx, who.Cid)
	if err != nil {
		return zero, err
	}
	if rv {
		return zero, wrError(core.ErrRevoked, nil)
	}
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return zero, err
	}
	if e == nil {
		var seq *int64
		for _, x := range tickets {
			if t := s.validTicket(x, who.Cid, cfg); t != nil {
				seq = t.Seq
				break
			}
		}
		if e, err = s.restore(ctx, cfg, who.Cid, seq); err != nil {
			return zero, err
		}
	}
	if e == nil {
		return zero, wrError(core.ErrTicketExpired, map[string]any{"reason": "NO_ENTRY"}, withStatus(404))
	}
	if e.Status == core.EntryRevoked {
		return zero, wrError(core.ErrRevoked, nil)
	}
	live := e.Status == core.EntryAdmitted && e.AdmExp != nil && *e.AdmExp > nowMs()
	tk, err := s.signTicketFor(cfg, who.Cid, e.Seq)
	if err != nil {
		return zero, err
	}
	status := e.Status
	if e.Status == core.EntryAdmitted && !live {
		status = core.EntryUsedUp
	}
	var adm *string
	if live {
		adm = e.AdmJwt
	}
	return EntryView{tk, status, e.Seq, adm}, nil
}

// ---------- DELETE /wr/v1/me (§7.5) ----------

func (s *QueueService) Leave(ctx context.Context, cfg *store.WrCfg, who Caller) error {
	left, err := s.d.Store.Leave(ctx, who.Cid)
	if err != nil {
		return err
	}
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return err
	}
	// no-op on an entry already ABANDONED (I1): an earlier leave.lua may have committed behind a lost reply
	// and never reached PG; persist it again (idempotent) so a Redis loss does not restore the customer.
	if e != nil && (left || e.Status == core.EntryAbandoned) {
		return s.enqueue(cfg, who, *e)
	}
	return nil
}

// ---------- POST /wr/v1/release (Task 10) ----------

// Release: the buyer leaves the checkout and gives the place back at once (the controller calls the next
// number on its next tick instead of waiting for the admission to expire). Only an ADMITTED entry with a
// committed admission is released; anything else is a no-op (idempotent). PG first (admission
// released + revoked), then Redis (release_admission.lua), then the ticket row (USED_UP). Returns whether
// an admission was released.
func (s *QueueService) Release(ctx context.Context, cfg *store.WrCfg, who Caller) (bool, error) {
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err != nil {
		return false, err
	}
	if e == nil || e.Jti == nil || *e.Jti == "" {
		return false, nil
	}
	// a retry (I1): an earlier release_admission.lua may have committed behind a lost reply, or its ticket
	// enqueue failed. The entry is USED_UP with the admission's jti still on it: persist it again
	// (idempotent) so PG does not keep the ticket ADMITTED (a Redis loss would restore the admission).
	if e.Status == core.EntryUsedUp {
		return false, s.enqueue(cfg, who, *e)
	}
	if e.Status != core.EntryAdmitted || e.AdmJwt == nil || *e.AdmJwt == "" {
		return false, nil
	}
	jti := *e.Jti
	if _, err := s.d.Repo.ReleaseAdmission(ctx, cfg.SessionID, who.Cid, jti); err != nil {
		s.log.Warn("release: PG write failed", "err", err.Error())
		return false, recovering()
	}
	ok, err := s.d.Store.ReleaseAdmission(ctx, who.Cid, jti)
	if err != nil || !ok {
		return false, err
	}
	if e, err = s.d.Store.GetEntry(ctx, who.Cid); err != nil {
		return true, err
	}
	if e != nil {
		return true, s.enqueue(cfg, who, *e)
	}
	return true, nil
}

// ---------- helpers ----------

// flag: §8.2 flagging is detached and best effort: it must never fail or slow the request.
func (s *QueueService) flag(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn("flag recorder failed", "err", r)
		}
	}()
	if s.flags != nil {
		fn()
	}
}

// restore (EntryRestorer): a PG failure means we cannot tell → 503, never "new customer". The restorer's
// own repo applies the per-query deadline; this caps the whole call (three PG reads) as a backstop.
func (s *QueueService) restore(ctx context.Context, cfg *store.WrCfg, cid string, ticketSeq *int64) (*store.Entry, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*s.d.PGTimeout)
	defer cancel()
	e, err := s.d.Restorer.RestoreEntryFromPG(ctx, cfg.SessionID, cid, ticketSeq)
	if err != nil {
		s.log.Warn("restore from PG failed", "err", err.Error())
		return nil, recovering()
	}
	return e, nil
}

// tryEnqueueCurrent: best effort (the caller is already failing): enqueue the entry as it is now.
func (s *QueueService) tryEnqueueCurrent(ctx context.Context, cfg *store.WrCfg, who Caller) {
	e, err := s.d.Store.GetEntry(ctx, who.Cid)
	if err == nil && e != nil {
		_ = s.enqueue(cfg, who, *e) // logged by enqueue
	}
}

// enqueue (ruling 8): every entry change goes to waiting_room_ticket; a full buffer → 503.
func (s *QueueService) enqueue(cfg *store.WrCfg, who Caller, e store.Entry) error {
	now := time.Now()
	// updated_at is the entry's Redis updatedAt (touch): recovery and the controller's Redis→PG reconcile
	// compare it with Redis, so both copies must use Redis TIME. An entry built in Go has none: wall clock.
	updated := now
	if e.UpdatedAt > 0 {
		updated = time.UnixMilli(e.UpdatedAt)
	}
	err := s.d.Writer.Enqueue(cfg.SessionID, pg.TicketRow{
		CustomerID: who.Cid, Seq: e.Seq, Status: e.Status, FirstTryAtClock: e.FirstTryAt,
		// joined_at is only written on INSERT (the upsert never updates it)
		JoinedAt: now, UpdatedAt: updated, ClientIP: who.IP, DeviceHash: who.DeviceHash,
	})
	if err != nil {
		s.log.Error("ticket writer enqueue failed", "err", err.Error())
		return recovering()
	}
	return nil
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}
