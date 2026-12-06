// Package store is the waiting room's Redis store. The Lua scripts live in lua/; every call goes through redis.Script so a flushed script
// cache (restart, failover) falls back from EVALSHA to EVAL.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dticket/backend/internal/blocklist"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/contracts/wrredis"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

const (
	// EntryTTLS is the e:{cid} lifetime in seconds.
	EntryTTLS = 86_400
	// WriterLagStaleMs: a writerLag field not refreshed for this long belongs to an instance that stopped publishing.
	WriterLagStaleMs = 30_000
	// RvcTTLMs is the rvc:{cid} lifetime (§7.7): longer than any session's tail.
	RvcTTLMs = 86_400_000
	// failoverEventTTLS: a failover event nobody consumed goes stale after 10 min.
	failoverEventTTLS = 600
)

// ErrNotLeader is returned (wrapped, use errors.Is) when a leader-gated script reports NOT_LEADER.
var ErrNotLeader = errors.New("caller is not the leader")

func notLeader(op string) error { return fmt.Errorf("%s: %w", op, ErrNotLeader) }

// Entry is the customer entry e:{cid} (spec 06 §4.3). the api's AdmissionGuard (internal/guard, hold_budget.lua) also
// writes lastHoldAt / lastHoldJti to the same hash; they are not part of this view.
type Entry struct {
	Seq    *int64
	Status core.EntryStatus
	// FirstTryAt is the activeClock ms of the first redeem attempt for the current seq.
	FirstTryAt *int64
	Jti        *string
	// AdmExp is wall-clock ms (Redis TIME).
	AdmExp    *int64
	AdmJwt    *string
	HoldsUsed int64
	// UpdatedAt is the Redis TIME ms of the entry's last write (touch); 0 = unknown.
	UpdatedAt int64
}

type JoinKind string

const (
	JoinRevoked        JoinKind = "REVOKED"
	JoinAdmitted       JoinKind = "ADMITTED"
	JoinExisting       JoinKind = "EXISTING"
	JoinNeedPGRestore  JoinKind = "NEED_PG_RESTORE"
	JoinNew            JoinKind = "NEW"
	JoinCeilingReached JoinKind = "CEILING_REACHED"
	JoinState          JoinKind = "STATE"
)

// JoinOutcome: Entry is set for ADMITTED / EXISTING / NEW, State for STATE.
type JoinOutcome struct {
	Kind  JoinKind
	Entry *Entry
	State core.WrState
}

type RedeemKind string

const (
	RedeemAdmittedExisting RedeemKind = "ADMITTED_EXISTING"
	RedeemReserved         RedeemKind = "RESERVED"
	RedeemPending          RedeemKind = "PENDING"
	RedeemError            RedeemKind = "ERROR"
)

// RedeemOutcome carries the side effects redeem.lua reports (FirstTryAt: this call set it, activeClock
// ms; UsedUp: step 2 flipped a lapsed ADMITTED to USED_UP) next to the per-kind fields:
// ADMITTED_EXISTING → AdmJwt; RESERVED → Jti, Exp; PENDING → Jti, ReservedAt, Seq (reserved but the
// JWT was never committed); ERROR → Code, Details.
type RedeemOutcome struct {
	Kind       RedeemKind
	AdmJwt     string
	Jti        string
	Exp        int64
	ReservedAt int64
	Seq        int64
	Code       core.ErrorCode
	Details    map[string]any
	FirstTryAt *int64
	UsedUp     bool
}

// PendingAdmission is a reservation without a committed JWT.
type PendingAdmission struct {
	Jti        string
	Seq        int64
	ReservedAt int64
}

// WrCfg is the cfg hash. Nullable fields are pointers (nil = null).
type WrCfg struct {
	State     core.WrState
	SessionID string
	Epoch     int64
	Gen       int64
	Version   int64
	Rate      float64
	Burst     float64
	MaxActive int64
	HoldRate  float64
	// HoldBudget, AdmissionTtlS, RedeemWindowS are integers in Redis.
	HoldBudget    int64
	AdmissionTtlS int64
	RedeemWindowS int64
	BrakeFactor   float64
	HardPause     bool
	// AutoBrake false = admin override, brakeFactor stays 1 (§6.4).
	AutoBrake            bool
	RequirePhoneVerified bool
	TurnstileMode        string // "managed" | "strict"
	MessageVi            *string
	MessageEn            *string
	OpensAt              int64
	PrequeueAt           int64
	ClosesAt             *int64
	// AutoHardPausedAt: clock ms of an automatic hard-pause (PG outage / writer lag, §9.2); nil = none.
	AutoHardPausedAt *int64
}

// Nullable distinguishes "set this nullable cfg field to null" (Null: true) from "leave it alone"
// (a nil *Nullable in CfgPatch).
type Nullable[T any] struct {
	Val  T
	Null bool
}

func Some[T any](v T) *Nullable[T] { return &Nullable[T]{Val: v} }
func Null[T any]() *Nullable[T]    { return &Nullable[T]{Null: true} }
func Ptr[T any](v T) *T            { return &v }

// CfgPatch is the set of fields a tick may write outside a transition. nil = not written. state, gen and
// epoch are absent on purpose (see PatchCfg): the TS runtime check becomes a compile-time guarantee.
type CfgPatch struct {
	SessionID            *string
	Version              *int64
	Rate                 *float64
	Burst                *float64
	MaxActive            *int64
	HoldRate             *float64
	HoldBudget           *int64
	AdmissionTtlS        *int64
	RedeemWindowS        *int64
	BrakeFactor          *float64
	HardPause            *bool
	AutoBrake            *bool
	RequirePhoneVerified *bool
	TurnstileMode        *string
	MessageVi            *Nullable[string]
	MessageEn            *Nullable[string]
	OpensAt              *int64
	PrequeueAt           *int64
	ClosesAt             *Nullable[int64]
	AutoHardPausedAt     *Nullable[int64]
}

// flat encodes like CfgToHash: null → ”, booleans '1'/'0'.
func (p CfgPatch) flat() []any {
	var out []any
	add := func(k, v string) { out = append(out, k, v) }
	str := func(k string, v *string) {
		if v != nil {
			add(k, *v)
		}
	}
	i64 := func(k string, v *int64) {
		if v != nil {
			add(k, fmtInt(*v))
		}
	}
	f64 := func(k string, v *float64) {
		if v != nil {
			add(k, fmtFloat(*v))
		}
	}
	bl := func(k string, v *bool) {
		if v != nil {
			add(k, fmtBool(*v))
		}
	}
	nstr := func(k string, v *Nullable[string]) {
		if v != nil {
			if v.Null {
				add(k, "")
			} else {
				add(k, v.Val)
			}
		}
	}
	ni64 := func(k string, v *Nullable[int64]) {
		if v != nil {
			if v.Null {
				add(k, "")
			} else {
				add(k, fmtInt(v.Val))
			}
		}
	}
	str("sessionId", p.SessionID)
	i64("version", p.Version)
	f64("rate", p.Rate)
	f64("burst", p.Burst)
	i64("maxActive", p.MaxActive)
	f64("holdRate", p.HoldRate)
	i64("holdBudget", p.HoldBudget)
	i64("admissionTtlS", p.AdmissionTtlS)
	i64("redeemWindowS", p.RedeemWindowS)
	f64("brakeFactor", p.BrakeFactor)
	bl("hardPause", p.HardPause)
	bl("autoBrake", p.AutoBrake)
	bl("requirePhoneVerified", p.RequirePhoneVerified)
	str("turnstileMode", p.TurnstileMode)
	nstr("messageVi", p.MessageVi)
	nstr("messageEn", p.MessageEn)
	i64("opensAt", p.OpensAt)
	i64("prequeueAt", p.PrequeueAt)
	ni64("closesAt", p.ClosesAt)
	ni64("autoHardPausedAt", p.AutoHardPausedAt)
	return out
}

type StatsField string

var statsFields = []StatsField{"joins", "called", "redeems", "redeem429", "abandons", "holds", "hold429", "arrivals"}

// Counters: ActiveCount is every live member of `active` (what redeem compares with maxActive), Carried the
// carried buyers among them (carry:{orderId}, SyncCarried); ActiveCount − Carried = live admissions.
// Door: called buyers refused by valve 1 who retried within core.DoorLiveMs (the stepper's backlog, GO-API-124 F2).
type Counters struct{ Issued, Serving, Ceiling, ActiveClock, ActiveCount, Carried, Door int64 }

// Admitted is the live admissions (ActiveCount without the carried buyers).
func (c Counters) Admitted() int64 { return max(0, c.ActiveCount-c.Carried) }

// RestoreTicket is one e:{cid} rebuilt from waiting_room_ticket (§9.1).
type RestoreTicket struct {
	Cid         string
	UpdatedAtMs int64
	Seq         *int64
	Status      core.EntryStatus
	FirstTryAt  *int64
}

// RestoreAdmission is one live admission from waiting_room_admission (§9.1).
type RestoreAdmission struct {
	Cid       string
	Jti       string
	Seq       int64
	AdmExp    int64
	AdmJwt    string
	HoldsUsed int64
}

// RestoreRevocation is a revoked cid (Kind "cid") or jti (Kind "jti") with its remaining lifetime.
type RestoreRevocation struct {
	Kind  string
	ID    string
	TtlMs int64
}

type Gap struct{ From, To int64 }

type OpenSeal struct {
	Base, Size int64
	Resume     bool
	OvBase     *int64
}

// Seal is the block SealPrequeue reserved.
type Seal struct{ Base, Size int64 }

// Store is the Redis store of one queue.
type Store struct {
	r redis.Cmdable
	K core.Keys
}

func New(rdb redis.Cmdable, qid string) *Store {
	return &Store{r: rdb, K: core.NewKeys(qid)}
}

// ---------- reply helpers ----------

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func asInt(v any) int64 {
	if n, ok := v.(int64); ok {
		return n
	}
	return toInt(asString(v))
}

func asStrings(v any) []string {
	a, _ := v.([]any)
	out := make([]string, len(a))
	for i, x := range a {
		out[i] = asString(x)
	}
	return out
}

// run executes a script; a nil Lua reply (false/nil) is (nil, nil).
func (s *Store) run(ctx context.Context, name scriptName, keys []string, args ...any) (any, error) {
	v, err := scripts[name].Run(ctx, s.r, keys, args...).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

func (s *Store) runBool(ctx context.Context, name scriptName, keys []string, args ...any) (bool, error) {
	v, err := s.run(ctx, name, keys, args...)
	return err == nil && asInt(v) == 1, err
}

func (s *Store) runStrings(ctx context.Context, name scriptName, keys []string, args ...any) ([]string, error) {
	v, err := s.run(ctx, name, keys, args...)
	return asStrings(v), err
}

// okOrThrow checks a Lua reply of the form {'NOT_LEADER'} | {'OK', ...}.
func okOrThrow(op string, r []string) ([]string, error) {
	if len(r) > 0 && r[0] == "NOT_LEADER" {
		return nil, notLeader(op)
	}
	return r, nil
}

func (s *Store) runOK(ctx context.Context, op string, name scriptName, keys []string, args ...any) ([]string, error) {
	r, err := s.runStrings(ctx, name, keys, args...)
	if err != nil {
		return nil, err
	}
	return okOrThrow(op, r)
}

func hgetall(ctx context.Context, r redis.Cmdable, key string) (map[string]string, error) {
	return r.HGetAll(ctx, key).Result()
}

// ---------- cfg ----------

func (s *Store) ReadCfg(ctx context.Context) (*WrCfg, error) {
	h, err := hgetall(ctx, s.r, s.K.Cfg)
	if err != nil || len(h) == 0 {
		return nil, err
	}
	c := HashToCfg(h)
	return &c, nil
}

// WriteCfg fully overwrites every cfg field, incl. state and gen. Only for seeding: a missing cfg, a new
// session, or recovery. Tick paths use PatchCfg / Transition, never this.
func (s *Store) WriteCfg(ctx context.Context, cfg WrCfg, leaderID string) (bool, error) {
	return s.runBool(ctx, wrWriteCfg, []string{s.K.Leader, s.K.Cfg}, append([]any{leaderID}, flatten(CfgToHash(cfg))...)...)
}

// ---------- join / redeem / leave ----------

func (s *Store) Join(ctx context.Context, cid string, ticketSeq *int64) (JoinOutcome, error) {
	k := s.K
	r, err := s.runStrings(ctx, wrJoin,
		[]string{k.Cfg, k.Entry(cid), k.RvCid(cid), k.Issued, k.Ceiling, k.Pre},
		cid, optNum(ticketSeq), k.Prefix)
	if err != nil {
		return JoinOutcome{}, err
	}
	if len(r) == 0 {
		return JoinOutcome{}, fmt.Errorf("join.lua: empty reply")
	}
	switch r[0] {
	case "STATE":
		return JoinOutcome{Kind: JoinState, State: core.WrState(r[1])}, nil
	case "REVOKED", "NEED_PG_RESTORE", "CEILING_REACHED":
		return JoinOutcome{Kind: JoinKind(r[0])}, nil
	case "ADMITTED", "EXISTING", "NEW":
		e := entryFromReply(r)
		return JoinOutcome{Kind: JoinKind(r[0]), Entry: &e}, nil
	}
	return JoinOutcome{}, fmt.Errorf("join.lua: unexpected reply %q", r)
}

// RestoreEntry writes a record restored from PG after NEED_PG_RESTORE. No-op if e:{cid} exists by now
// (a concurrent join won); the caller then just calls Join again.
func (s *Store) RestoreEntry(ctx context.Context, cid string, e Entry) error {
	_, err := s.run(ctx, wrRestoreEntry, []string{s.K.Entry(cid), s.K.Cfg, s.K.Pre},
		append([]any{cid}, flatten(EntryToHash(e))...)...)
	return err
}

func (s *Store) Redeem(ctx context.Context, cid string, ticketSeq int64, jti string) (RedeemOutcome, error) {
	k := s.K
	r, err := s.runStrings(ctx, wrRedeem,
		[]string{k.Cfg, k.Entry(cid), k.RvCid(cid), k.Serving, k.ActiveClock, k.Passed, k.Active, k.Bucket1, k.Door},
		fmtInt(ticketSeq), jti, k.Prefix, cid, fmtInt(core.DoorLiveMs), fmtInt(core.LineLiveMs))
	if err != nil {
		return RedeemOutcome{}, err
	}
	if len(r) == 0 {
		return RedeemOutcome{}, fmt.Errorf("redeem.lua: empty reply")
	}
	var m struct {
		FirstTryAt *string `json:"firstTryAt"`
		UsedUp     any     `json:"usedUp"`
	}
	if err := json.Unmarshal([]byte(r[len(r)-1]), &m); err != nil {
		return RedeemOutcome{}, fmt.Errorf("redeem.lua: bad meta %q: %w", r[len(r)-1], err)
	}
	out := RedeemOutcome{Kind: RedeemKind(r[0])}
	if m.FirstTryAt != nil {
		out.FirstTryAt = Ptr(toInt(*m.FirstTryAt))
	}
	if m.UsedUp != nil && m.UsedUp != false && m.UsedUp != float64(0) {
		out.UsedUp = true
	}
	switch r[0] {
	case "ADMITTED_EXISTING":
		out.AdmJwt = r[1]
	case "RESERVED":
		out.Jti, out.Exp = r[1], toInt(r[2])
	case "PENDING":
		out.Jti, out.ReservedAt, out.Seq = r[1], toInt(r[2]), toInt(r[3])
	case "ERROR":
		out.Code = core.ErrorCode(r[1])
		if len(r) > 3 && r[2] != "" {
			if err := json.Unmarshal([]byte(r[2]), &out.Details); err != nil {
				return RedeemOutcome{}, fmt.Errorf("redeem.lua: bad details %q: %w", r[2], err)
			}
		}
	default:
		return RedeemOutcome{}, fmt.Errorf("redeem.lua: unexpected reply %q", r)
	}
	return out, nil
}

// CommitAdmission: false = the entry no longer holds that reservation (revoked / rolled back meanwhile).
func (s *Store) CommitAdmission(ctx context.Context, cid, jti, admJwt string) (bool, error) {
	return s.runBool(ctx, wrCommitAdmission, []string{s.K.Entry(cid)}, jti, admJwt)
}

// SettleAdmission: reservation oldJti takes the admission PG holds (jti/exp/token). See settle_admission.lua.
func (s *Store) SettleAdmission(ctx context.Context, cid, oldJti, jti string, expMs int64, token string) (bool, error) {
	return s.runBool(ctx, wrSettleAdmission, []string{s.K.Entry(cid), s.K.Active}, oldJti, jti, fmtInt(expMs), token)
}

// PendingAdmission returns the reservation of an ADMITTED entry whose JWT is not committed; nil otherwise.
func (s *Store) PendingAdmission(ctx context.Context, cid string) (*PendingAdmission, error) {
	v, err := s.r.HMGet(ctx, s.K.Entry(cid), "status", "jti", "admJwt", "seq", "resAt", "updatedAt").Result()
	if err != nil {
		return nil, err
	}
	status, jti, admJwt, seq, resAt, updatedAt := asString(v[0]), asString(v[1]), asString(v[2]), asString(v[3]), asString(v[4]), asString(v[5])
	if status != "ADMITTED" || jti == "" || admJwt != "" || seq == "" {
		return nil, nil
	}
	at := resAt
	if at == "" {
		at = updatedAt
	}
	return &PendingAdmission{Jti: jti, Seq: toInt(seq), ReservedAt: toInt(at)}, nil
}

func (s *Store) CidRevoked(ctx context.Context, cid string) (bool, error) {
	n, err := s.r.Exists(ctx, s.K.RvCid(cid)).Result()
	return n == 1, err
}

// RollbackAdmission undoes an UNCOMMITTED reservation only; false = no-op (committed meanwhile, or not current).
func (s *Store) RollbackAdmission(ctx context.Context, cid, jti string) (bool, error) {
	return s.runBool(ctx, wrRollbackAdmission, []string{s.K.Entry(cid), s.K.Active}, jti)
}

// ReleaseReservation ends an uncommitted reservation as USED_UP / REVOKED and frees its `active` slot
// (release_reservation.lua). Returns the status applied (REVOKED stays REVOKED even when USED_UP is
// asked for), or "" = no-op.
func (s *Store) ReleaseReservation(ctx context.Context, cid, jti string, status core.EntryStatus) (core.EntryStatus, error) {
	v, err := s.run(ctx, wrReleaseReservation, []string{s.K.Entry(cid), s.K.Active}, jti, string(status))
	if err != nil {
		return "", err
	}
	switch r := asString(v); r {
	case "USED_UP", "REVOKED":
		return core.EntryStatus(r), nil
	}
	return "", nil
}

// Leave: true = PRE/WAITING → ABANDONED happened; false = nothing to leave.
func (s *Store) Leave(ctx context.Context, cid string) (bool, error) {
	return s.runBool(ctx, wrLeave, []string{s.K.Entry(cid), s.K.Pre}, cid, s.K.Prefix)
}

// MarkCustomerBlocked / UnmarkCustomerBlocked write the session-independent block marker
// (blocklist.Key, no TTL) every api, identity and queue check reads.
func (s *Store) MarkCustomerBlocked(ctx context.Context, cid string) error {
	return blocklist.Mark(ctx, s.r, cid)
}

func (s *Store) UnmarkCustomerBlocked(ctx context.Context, cid string) error {
	return blocklist.Unmark(ctx, s.r, cid)
}

// GetEntries reads many entries in one pipeline; nil for a missing one.
func (s *Store) GetEntries(ctx context.Context, cids []string) ([]*Entry, error) {
	if len(cids) == 0 {
		return nil, nil
	}
	pipe := s.r.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, len(cids))
	for i, cid := range cids {
		cmds[i] = pipe.HGetAll(ctx, s.K.Entry(cid))
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	out := make([]*Entry, len(cids))
	for i, c := range cmds {
		if h := c.Val(); len(h) > 0 {
			e := hashToEntry(h)
			out[i] = &e
		}
	}
	return out, nil
}

// Touched is one member of the change feed (touch, common.lua): a cid and its entry's updatedAt.
type Touched struct {
	Ms  int64
	Cid string
}

// TouchedCursor is a position in the feed: (Ms, Cid) in the ZSET's own order (score, then member); Cid ""
// re-reads all of Ms. The zero value is the start. HeadMs / Card record the feed's head (highest score) and
// size when a pass that caught up started (0 = not caught up): an unchanged head and size mean nothing
// was written since.
type TouchedCursor struct {
	Ms     int64
	Cid    string
	HeadMs int64
	Card   int64
}

func (c TouchedCursor) String() string {
	return strconv.FormatInt(c.Ms, 10) + ":" + c.Cid + ":" + strconv.FormatInt(c.HeadMs, 10) + ":" +
		strconv.FormatInt(c.Card, 10)
}

func parseTouchedCursor(v string) (TouchedCursor, bool) {
	parts := strings.Split(v, ":")
	if len(parts) < 4 {
		return TouchedCursor{}, false
	}
	n := len(parts)
	ms, e1 := strconv.ParseInt(parts[0], 10, 64)
	head, e2 := strconv.ParseInt(parts[n-2], 10, 64)
	card, e3 := strconv.ParseInt(parts[n-1], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil {
		return TouchedCursor{}, false
	}
	return TouchedCursor{Ms: ms, Cid: strings.Join(parts[1:n-2], ":"), HeadMs: head, Card: card}, true
}

// FeedHead returns the feed's highest score and its size (0, 0 when empty).
func (s *Store) FeedHead(ctx context.Context) (int64, int64, error) {
	pipe := s.r.Pipeline()
	top := pipe.ZRevRangeWithScores(ctx, s.K.Touched, 0, 0)
	card := pipe.ZCard(ctx, s.K.Touched)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, 0, err
	}
	var head int64
	if zs := top.Val(); len(zs) > 0 {
		head = int64(zs[0].Score)
	}
	return head, card.Val(), nil
}

// TouchedPage returns up to limit members strictly after `after`, in (score, member) order: first the
// rest of after.Ms (members sharing one ms: read whole, then filtered), then higher scores with LIMIT.
func (s *Store) TouchedPage(ctx context.Context, after TouchedCursor, limit int64) ([]Touched, error) {
	var out []Touched
	min := "-inf"
	if after.Ms > 0 || after.Cid != "" {
		ms := strconv.FormatInt(after.Ms, 10)
		zs, err := s.r.ZRangeArgsWithScores(ctx, redis.ZRangeArgs{Key: s.K.Touched, Start: ms, Stop: ms, ByScore: true}).Result()
		if err != nil {
			return nil, err
		}
		for _, z := range zs {
			if cid := z.Member.(string); cid > after.Cid && int64(len(out)) < limit {
				out = append(out, Touched{Ms: after.Ms, Cid: cid})
			}
		}
		min = "(" + ms
	}
	if rest := limit - int64(len(out)); rest > 0 {
		zs, err := s.r.ZRangeArgsWithScores(ctx, redis.ZRangeArgs{Key: s.K.Touched, Start: min, Stop: "+inf",
			ByScore: true, Count: rest}).Result()
		if err != nil {
			return nil, err
		}
		for _, z := range zs {
			out = append(out, Touched{Ms: int64(z.Score), Cid: z.Member.(string)})
		}
	}
	return out, nil
}

// ReconcileCursor reads the persisted reconcile cursor (false = none: start of the feed).
func (s *Store) ReconcileCursor(ctx context.Context) (TouchedCursor, bool, error) {
	v, err := s.r.Get(ctx, s.K.TouchedCursor).Result()
	if errors.Is(err, redis.Nil) {
		return TouchedCursor{}, false, nil
	}
	if err != nil {
		return TouchedCursor{}, false, err
	}
	c, ok := parseTouchedCursor(v)
	if !ok {
		return TouchedCursor{}, false, nil // unreadable: start over (idempotent)
	}
	return c, true, nil
}

// SetReconcileCursor persists the cursor if leaderID holds the lock and cfg still names sessionID.
func (s *Store) SetReconcileCursor(ctx context.Context, leaderID, sessionID string, c TouchedCursor) error {
	_, err := s.run(ctx, wrSetTouchedCursor, []string{s.K.Leader, s.K.Cfg, s.K.TouchedCursor}, leaderID, sessionID, c.String())
	return err
}

// TrimTouched drops feed members stamped before beforeMs.
func (s *Store) TrimTouched(ctx context.Context, beforeMs int64) error {
	return s.r.ZRemRangeByScore(ctx, s.K.Touched, "-inf", "("+strconv.FormatInt(beforeMs, 10)).Err()
}

func (s *Store) GetEntry(ctx context.Context, cid string) (*Entry, error) {
	h, err := hgetall(ctx, s.r, s.K.Entry(cid))
	if err != nil || len(h) == 0 {
		return nil, err
	}
	e := hashToEntry(h)
	return &e, nil
}

// ---------- leader / advance / seal ----------

func (s *Store) AcquireLeader(ctx context.Context, id string, ttl time.Duration) (bool, error) {
	return s.r.SetNX(ctx, s.K.Leader, id, ttl).Result()
}

func (s *Store) RenewLeader(ctx context.Context, id string, ttlMs int64) (bool, error) {
	return s.runBool(ctx, wrRenewLeader, []string{s.K.Leader}, id, fmtInt(ttlMs))
}

// Advance. skipGaps: when N+1 lies in a recovery gap (numbers nobody holds), jump over it (and adjacent
// gaps) instead of stepping; the jump is not counted as called and the gaps are removed in the same Lua.
func (s *Store) Advance(ctx context.Context, leaderID string, step, dtMs int64, counting, skipGaps bool) (serving, activeClock int64, err error) {
	k := s.K
	r, err := s.runStrings(ctx, wrAdvance, []string{k.Leader, k.Issued, k.Serving, k.ActiveClock, k.Passed, k.Gap},
		leaderID, fmtInt(max(0, step)), fmtInt(max(0, dtMs)), fmtBool(counting), k.Prefix, fmtBool(skipGaps))
	if err != nil {
		return 0, 0, err
	}
	if len(r) > 0 && r[0] == "NOT_LEADER" {
		return 0, 0, notLeader("advance")
	}
	if len(r) < 3 {
		return 0, 0, fmt.Errorf("advance.lua: unexpected reply %q", r)
	}
	return toInt(r[1]), toInt(r[2]), nil
}

// SealPrequeue returns nil when there is nothing to do (already sealed).
func (s *Store) SealPrequeue(ctx context.Context, leaderID string) (*Seal, error) {
	k := s.K
	r, err := s.runStrings(ctx, wrSealPrequeue, []string{k.Leader, k.Cfg, k.Pre, k.PreSnap, k.Issued, k.OpenSeal}, leaderID)
	if err != nil {
		return nil, err
	}
	if len(r) == 0 {
		return nil, fmt.Errorf("seal_prequeue.lua: empty reply")
	}
	switch r[0] {
	case "NOOP":
		return nil, nil
	case "NOT_LEADER":
		return nil, notLeader("sealPrequeue")
	case "BAD_STATE":
		st := "(missing)"
		if len(r) > 1 && r[1] != "" {
			st = r[1]
		}
		return nil, fmt.Errorf("sealPrequeue: state %s cannot be sealed", st)
	case "OK":
		return &Seal{Base: toInt(r[1]), Size: toInt(r[2])}, nil
	}
	return nil, fmt.Errorf("seal_prequeue.lua: unexpected reply %q", r)
}

// StatsWindowOf is the planner's view of a StatsWindow sum.
func StatsWindowOf(m map[StatsField]int64) core.Window {
	return core.Window{Called: float64(m["called"]), Redeems: float64(m["redeems"]), Arrivals: float64(m["arrivals"])}
}

// StatsWindow sums stats:{sec} for sec in [fromSec, toSec] (both inclusive).
func (s *Store) StatsWindow(ctx context.Context, fromSec, toSec int64) (map[StatsField]int64, error) {
	sum := make(map[StatsField]int64, len(statsFields))
	for _, f := range statsFields {
		sum[f] = 0
	}
	if toSec < fromSec {
		return sum, nil
	}
	fields := make([]string, len(statsFields))
	for i, f := range statsFields {
		fields[i] = string(f)
	}
	p := s.r.Pipeline()
	cmds := make([]*redis.SliceCmd, 0, toSec-fromSec+1)
	for sec := fromSec; sec <= toSec; sec++ {
		cmds = append(cmds, p.HMGet(ctx, s.K.Stats(sec), fields...))
	}
	if _, err := p.Exec(ctx); err != nil {
		return nil, err
	}
	for _, c := range cmds {
		for i, v := range c.Val() {
			if v != nil {
				sum[statsFields[i]] += toInt(asString(v))
			}
		}
	}
	return sum, nil
}

// ---------- controller ----------

// PatchCfg is a leader-gated HSET of only the given fields. false = not leader or cfg missing.
func (s *Store) PatchCfg(ctx context.Context, leaderID string, fields CfgPatch) (bool, error) {
	return s.runBool(ctx, wrPatchCfg, []string{s.K.Leader, s.K.Cfg}, append([]any{leaderID}, fields.flat()...)...)
}

// Transition is a CAS: sets state `to` (+ extra) only if the current state is `from`. false = state
// differs / cfg missing.
func (s *Store) Transition(ctx context.Context, leaderID string, from, to core.WrState, extra CfgPatch) (bool, error) {
	args := append([]any{leaderID, string(from), string(to)}, extra.flat()...)
	r, err := s.runStrings(ctx, wrTransition, []string{s.K.Leader, s.K.Cfg}, args...)
	if err != nil {
		return false, err
	}
	if len(r) > 0 && r[0] == "NOT_LEADER" {
		return false, notLeader("transition")
	}
	return len(r) > 0 && r[0] == "OK", nil
}

// Counters is one consistent read of the tick counters; ActiveCount = live members of `active` (Redis TIME).
func (s *Store) Counters(ctx context.Context) (Counters, error) {
	k := s.K
	r, err := s.runStrings(ctx, wrCounters, []string{k.Issued, k.Serving, k.Ceiling, k.ActiveClock, k.Active, k.Carried, k.Door},
		fmtInt(core.DoorLiveMs))
	if err != nil {
		return Counters{}, err
	}
	if len(r) < 7 {
		return Counters{}, fmt.Errorf("counters.lua: unexpected reply %q", r)
	}
	return Counters{toInt(r[0]), toInt(r[1]), toInt(r[2]), toInt(r[3]), toInt(r[4]), toInt(r[5]), toInt(r[6])}, nil
}

// CarryPrefix marks a carried buyer in `active` and its companion `carried`: carry:{orderId} (sync_carried.lua).
const CarryPrefix = "carry:"

// SyncCarried makes the carried members of `active` (and of its companion `carried`, same members and
// scores) exactly `members` (orderId → hold expiry ms): adds or re-scores the given ones, removes every
// other member of `carried` from both, never touches an admission. Leader-gated.
func (s *Store) SyncCarried(ctx context.Context, leaderID string, members map[string]int64) (added, removed int64, err error) {
	args := make([]any, 0, 1+2*len(members))
	args = append(args, leaderID)
	for _, id := range slices.Sorted(maps.Keys(members)) {
		args = append(args, CarryPrefix+id, fmtInt(members[id]))
	}
	r, err := s.runOK(ctx, "syncCarried", wrSyncCarried, []string{s.K.Leader, s.K.Active, s.K.Carried}, args...)
	if err != nil {
		return 0, 0, err
	}
	if len(r) < 3 {
		return 0, 0, fmt.Errorf("sync_carried.lua: unexpected reply %q", r)
	}
	return toInt(r[1]), toInt(r[2]), nil
}

// ClearCarried removes the carried buyers from `active` and drops `carried` (the session has ENDED).
// Leader-gated; idempotent. Returns how many left `active`.
func (s *Store) ClearCarried(ctx context.Context, leaderID string) (int64, error) {
	r, err := s.runOK(ctx, "clearCarried", wrClearCarried, []string{s.K.Leader, s.K.Active, s.K.Carried}, leaderID)
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

// PruneActive drops expired members of `active` and of its companion `carried` (§6.1 step 6). Returns
// the number removed from `active`.
func (s *Store) PruneActive(ctx context.Context, leaderID string) (int64, error) {
	r, err := s.runOK(ctx, "pruneActive", wrPruneActive, []string{s.K.Leader, s.K.Active, s.K.Carried}, leaderID)
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

// PruneLineLimit: the lowest called line members pruneLine looks at per tick (GO-API-142).
const PruneLineLimit = 1000

// PruneLine removes dead called members from the line (prune_line.lua; leader-gated), at most PruneLineLimit
// looked at per call. Returns how many were removed.
func (s *Store) PruneLine(ctx context.Context, leaderID string) (int64, error) {
	k := s.K
	r, err := s.runOK(ctx, "pruneLine", wrPruneLine, []string{k.Leader, k.Line, k.Door, k.Passed, k.Serving, k.ActiveClock},
		leaderID, k.Prefix, fmtInt(core.LineLiveMs), fmtInt(PruneLineLimit))
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

// SetCeiling is raise-only (§5.5). PG issued_ceiling must already hold value. Returns the ceiling now in Redis.
func (s *Store) SetCeiling(ctx context.Context, leaderID string, value int64) (int64, error) {
	r, err := s.runOK(ctx, "setCeiling", wrSetCeiling, []string{s.K.Leader, s.K.Ceiling}, leaderID, fmtInt(value))
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

func (s *Store) WriteStatus(ctx context.Context, leaderID, json string) (bool, error) {
	return s.runBool(ctx, wrWriteStatus, []string{s.K.Leader, s.K.Status}, leaderID, json)
}

// ReadStatus returns the status JSON; ok=false when the key is missing.
func (s *Store) ReadStatus(ctx context.Context) (string, bool, error) {
	v, err := s.r.Get(ctx, s.K.Status).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	return v, err == nil, err
}

// HoldsUsed is the jti + holdsUsed of an e:{cid}.
type HoldsUsed struct {
	Jti       *string
	HoldsUsed int64
}

// ReadEntryHoldsUsed returns one element per cid in input order; nil where the entry is missing.
func (s *Store) ReadEntryHoldsUsed(ctx context.Context, cids []string) ([]*HoldsUsed, error) {
	if len(cids) == 0 {
		return []*HoldsUsed{}, nil
	}
	p := s.r.Pipeline()
	cmds := make([]*redis.SliceCmd, len(cids))
	for i, c := range cids {
		cmds[i] = p.HMGet(ctx, s.K.Entry(c), "jti", "holdsUsed", "status")
	}
	if _, err := p.Exec(ctx); err != nil {
		return nil, err
	}
	out := make([]*HoldsUsed, len(cids))
	for i, c := range cmds {
		v := c.Val()
		if v[2] == nil {
			continue
		}
		out[i] = &HoldsUsed{Jti: parseOptStr(asString(v[0])), HoldsUsed: toInt(asString(v[1]))}
	}
	return out, nil
}

// ---------- admin / order consumer ----------

// RevokedJti is a live admission to revoke, with its remaining lifetime.
type RevokedJti struct {
	Jti   string
	TtlMs int64
}

// RevokeCustomer is the Redis half of §7.7 revoke (PG first). rvc:{cid} 24 h, entry REVOKED, the entry's
// jti and `jtis` (the customer's live admissions in PG) out of `active` with rv:{jti} for their remaining lifetime.
func (s *Store) RevokeCustomer(ctx context.Context, cid string, jtis []RevokedJti) error {
	k := s.K
	args := []any{cid, fmtInt(RvcTTLMs), k.Prefix}
	for _, x := range jtis {
		args = append(args, x.Jti, fmtInt(max(0, x.TtlMs)))
	}
	_, err := s.run(ctx, wrRevokeCustomer, []string{k.Entry(cid), k.RvCid(cid), k.Active, k.Pre}, args...)
	return err
}

// ReleaseActive (§7.6 order.paid, release_active.lua). end (the order named this admission) ends it: rv:{jti}
// for its remaining lifetime (the entry's admExp, else ttlMs from PG); and only while e:{cid}.jti is that jti: ZREM
// active jti and ADMITTED → USED_UP. !end (the no-jti customer match) only frees the slot: ZREM while e:{cid}.jti
// is that jti. true = the entry held that jti.
func (s *Store) ReleaseActive(ctx context.Context, cid, jti string, ttlMs int64, end bool) (bool, error) {
	return s.runBool(ctx, wrReleaseActive, []string{s.K.Entry(cid), s.K.Active}, releaseActiveArgs(CustomerJti{
		CustomerID: cid, Jti: jti, TtlMs: ttlMs, End: end}, s.K.Prefix)...)
}

func releaseActiveArgs(x CustomerJti, prefix string) []any {
	end := "0"
	if x.End {
		end = "1"
	}
	return []any{x.Jti, fmtInt(max(0, x.TtlMs)), prefix, end}
}

// ReleaseAdmission (POST /wr/v1/release): the buyer gives the place back: jti out of `active`, rv:{jti} until
// the admission's exp, entry USED_UP; only while e:{cid} is ADMITTED with that committed jti. false = no-op.
func (s *Store) ReleaseAdmission(ctx context.Context, cid, jti string) (bool, error) {
	return s.runBool(ctx, wrReleaseAdmission, []string{s.K.Entry(cid), s.K.Active}, jti, s.K.Prefix)
}

// MaxWriterLagMs is the max ticket-writer lag over the http instances (0 when none). Fields are
// `lagMs:publishedAtMs` (WriterLifecycle); one older than staleMs is ignored: the hash TTL is refreshed
// by every live publisher, so a dead instance's last report would otherwise count forever.
// Callers pass time.Now().UnixMilli() and WriterLagStaleMs for the TS defaults.
func (s *Store) MaxWriterLagMs(ctx context.Context, nowMs, staleMs int64) (int64, error) {
	h, err := hgetall(ctx, s.r, s.K.WriterLag)
	if err != nil {
		return 0, err
	}
	return maxWriterLag(h, nowMs, staleMs), nil
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// maxWriterLag is the pure half of MaxWriterLagMs.
func maxWriterLag(h map[string]string, nowMs, staleMs int64) int64 {
	var maxLag float64
	for _, v := range h {
		parts := strings.Split(v, ":")
		if len(parts) < 2 {
			continue
		}
		lag, err1 := strconv.ParseFloat(parts[0], 64)
		at, err2 := strconv.ParseFloat(parts[1], 64)
		// Number.isFinite: ParseFloat also accepts "NaN" / "Inf" / "Infinity"
		if err1 != nil || err2 != nil || !finite(lag) || !finite(at) || float64(nowMs)-at > float64(staleMs) {
			continue
		}
		maxLag = math.Max(maxLag, lag)
	}
	return int64(maxLag)
}

// RedisTimeMs is Redis TIME in ms: the one clock both pause stamps (autoHardPausedAt, hard_pause_cleared_at) use.
func (s *Store) RedisTimeMs(ctx context.Context) (int64, error) {
	t, err := s.r.Time(ctx).Result()
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

// CustomerJti is one paid admission for ReleaseActiveMany; TtlMs is its remaining lifetime per PG (the rv:{jti}
// ttl when e:{cid} no longer holds that jti; 0 = none).
type CustomerJti struct {
	CustomerID, Jti string
	TtlMs           int64
	// End: the order named this admission (payload.admissionJti): end it (rv:{jti}, USED_UP). false: the no-jti
	// customer match, which only frees the slot.
	End bool
}

// ReleaseActiveMany is ReleaseActive for many admissions in one pipeline. Returns how many entries held their jti.
// Pipelined EVALSHA cannot fall back by itself, so a NOSCRIPT reply is retried through Script.Run.
func (s *Store) ReleaseActiveMany(ctx context.Context, rows []CustomerJti) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	sc := scripts[wrReleaseActive]
	p := s.r.Pipeline()
	cmds := make([]*redis.Cmd, len(rows))
	for i, x := range rows {
		cmds[i] = sc.EvalSha(ctx, p, []string{s.K.Entry(x.CustomerID), s.K.Active}, releaseActiveArgs(x, s.K.Prefix)...)
	}
	_, _ = p.Exec(ctx) // per-command errors are read below
	var n int64
	for i, c := range cmds {
		v, err := c.Result()
		if isNoScript(err) {
			v, err = sc.Run(ctx, s.r, []string{s.K.Entry(rows[i].CustomerID), s.K.Active},
				releaseActiveArgs(rows[i], s.K.Prefix)...).Result()
		}
		if err != nil && !errors.Is(err, redis.Nil) {
			return 0, err
		}
		n += asInt(v)
	}
	return n, nil
}

// StatsFieldWindow sums one stats:{sec} field (e.g. "statusOrigin", written outside Lua) for sec in [fromSec, toSec].
func (s *Store) StatsFieldWindow(ctx context.Context, field string, fromSec, toSec int64) (int64, error) {
	if toSec < fromSec {
		return 0, nil
	}
	p := s.r.Pipeline()
	cmds := make([]*redis.StringCmd, 0, toSec-fromSec+1)
	for sec := fromSec; sec <= toSec; sec++ {
		cmds = append(cmds, p.HGet(ctx, s.K.Stats(sec), field))
	}
	_, _ = p.Exec(ctx)
	var sum int64
	for _, c := range cmds {
		v, err := c.Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return 0, err
		}
		sum += toInt(v)
	}
	return sum, nil
}

func (s *Store) PreCount(ctx context.Context) (int64, error) {
	return s.r.SCard(ctx, s.K.Pre).Result()
}

// ---------- failover bridge (§9.1) ----------
// POST /internal/redis-events lands on queue-http, the RedisEventSink lives in the controller:
// http writes the event here, the controller's recovery check takes it every tick.

func (s *Store) PublishFailoverEvent(ctx context.Context, ev adapters.RedisEvent) error {
	b, err := json.Marshal(struct {
		Type string `json:"type"`
		At   int64  `json:"at"`
		ID   string `json:"id"`
	}{ev.Type, ev.At, uuid.NewString()})
	if err != nil {
		return err
	}
	return s.r.Set(ctx, s.K.FailoverEvent, b, failoverEventTTLS*time.Second).Err()
}

// TakeFailoverEvent reads and clears the pending event (compare-delete: an event written meanwhile
// survives). nil = none.
func (s *Store) TakeFailoverEvent(ctx context.Context) (*adapters.RedisEvent, error) {
	raw, err := s.r.Get(ctx, s.K.FailoverEvent).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.ClearFailoverEvent(ctx, raw); err != nil {
		return nil, err
	}
	var v struct {
		Type any `json:"type"`
		At   any `json:"at"`
	}
	if json.Unmarshal([]byte(raw), &v) != nil {
		return &adapters.RedisEvent{Type: "FAILOVER", At: time.Now().UnixMilli()}, nil // unreadable still means "something happened"
	}
	ev := adapters.RedisEvent{Type: "FAILOVER", At: time.Now().UnixMilli()}
	if v.Type == "REBOOT" {
		ev.Type = "REBOOT"
	}
	if at, ok := v.At.(float64); ok && !math.IsInf(at, 0) && !math.IsNaN(at) {
		ev.At = int64(at)
	}
	return &ev, nil
}

// Arm writes the event gate's armed marker (wrredis Keys.Armed = wrredis.ArmedValue(epoch, sessionID)): the
// guard's witness of a gate switched on in PG before the controller has written cfg (fix round 2).
func (s *Store) Arm(ctx context.Context, epoch int64, sessionID string) error {
	return s.r.Set(ctx, s.K.Armed, wrredis.ArmedValue(epoch, sessionID), 0).Err()
}

// Disarm deletes the armed marker only while it still names that session (a later gate's marker stays).
func (s *Store) Disarm(ctx context.Context, epoch int64, sessionID string) (bool, error) {
	return s.runBool(ctx, wrCompareDel, []string{s.K.Armed}, wrredis.ArmedValue(epoch, sessionID))
}

// ClearFailoverEvent is DEL only if the key still holds raw.
func (s *Store) ClearFailoverEvent(ctx context.Context, raw string) (bool, error) {
	return s.runBool(ctx, wrCompareDel, []string{s.K.FailoverEvent}, raw)
}

func (s *Store) BootExists(ctx context.Context) (bool, error) {
	n, err := s.r.Exists(ctx, s.K.Boot).Result()
	return n == 1, err
}

// ---------- opening job (§6.2) ----------

// ReadOpenSeal returns the block the seal reserved, written in the same Lua as the seal. nil once the job
// cleaned up. Resume: written by ResumeSeal (Redis lost the snapshot). OvBase: overflow block reserved by
// ReserveOverflow.
func (s *Store) ReadOpenSeal(ctx context.Context) (*OpenSeal, error) {
	h, err := hgetall(ctx, s.r, s.K.OpenSeal)
	if err != nil {
		return nil, err
	}
	base, ok := h["base"]
	if !ok {
		return nil, nil
	}
	o := &OpenSeal{Base: toInt(base), Size: toInt(h["size"]), Resume: h["resume"] == "1"}
	if ov, ok := h["ovBase"]; ok {
		o.OvBase = Ptr(toInt(ov))
	}
	return o, nil
}

// ResumeSeal: see resume_seal.lua. false = openSeal already existed (nothing done).
func (s *Store) ResumeSeal(ctx context.Context, leaderID string, base, size int64) (bool, error) {
	k := s.K
	r, err := s.runOK(ctx, "resumeSeal", wrResumeSeal, []string{k.Leader, k.Cfg, k.Pre, k.PreSnap, k.OpenSeal},
		leaderID, fmtInt(base), fmtInt(size))
	if err != nil {
		return false, err
	}
	if r[0] == "BAD_STATE" {
		st := "(missing)"
		if len(r) > 1 && r[1] != "" {
			st = r[1]
		}
		return false, fmt.Errorf("resumeSeal: state %s", st)
	}
	return r[0] == "OK", nil
}

// ReserveOverflow reserves (once; stored in openSeal) n fresh numbers after issued. Returns the base (first = base+1).
func (s *Store) ReserveOverflow(ctx context.Context, leaderID string, n int64) (int64, error) {
	k := s.K
	r, err := s.runOK(ctx, "reserveOverflow", wrReserveOverflow, []string{k.Leader, k.OpenSeal, k.Issued}, leaderID, fmtInt(n))
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

// ScanPreSnap returns every member of pre:snap (SSCAN; may contain duplicates, the caller dedupes).
func (s *Store) ScanPreSnap(ctx context.Context) ([]string, error) {
	var out []string
	var cursor uint64
	for {
		batch, next, err := s.r.SScan(ctx, s.K.PreSnap, cursor, "", 5000).Result()
		if err != nil {
			return nil, err
		}
		out = append(out, batch...)
		cursor = next
		if cursor == 0 {
			return out, nil
		}
	}
}

// EntryStatus is the status + seq of an e:{cid}.
type EntryStatus struct {
	Status core.EntryStatus
	Seq    *int64
}

// EntryStatuses returns one element per cid in input order; nil where the entry is missing.
func (s *Store) EntryStatuses(ctx context.Context, cids []string) ([]*EntryStatus, error) {
	if len(cids) == 0 {
		return []*EntryStatus{}, nil
	}
	p := s.r.Pipeline()
	cmds := make([]*redis.SliceCmd, len(cids))
	for i, c := range cids {
		cmds[i] = p.HMGet(ctx, s.K.Entry(c), "status", "seq")
	}
	if _, err := p.Exec(ctx); err != nil {
		return nil, err
	}
	out := make([]*EntryStatus, len(cids))
	for i, c := range cmds {
		v := c.Val()
		if st := asString(v[0]); st != "" {
			out[i] = &EntryStatus{Status: core.EntryStatus(st), Seq: parseOptNum(asString(v[1]))}
		}
	}
	return out, nil
}

// AssignOpenRow is one (cid, seq) assignment of §6.2 step 4.
type AssignOpenRow struct {
	Cid string
	Seq int64
}

// AssignOpen is the Redis half of §6.2 step 4: seq + WAITING for entries still PRE. skipped: cids no longer PRE.
func (s *Store) AssignOpen(ctx context.Context, leaderID string, rows []AssignOpenRow) (assigned int64, skipped []string, err error) {
	if len(rows) == 0 {
		return 0, []string{}, nil
	}
	args := []any{leaderID, s.K.Prefix}
	for _, x := range rows {
		args = append(args, x.Cid, fmtInt(x.Seq))
	}
	r, err := s.runOK(ctx, "assignOpen", wrAssignOpen, []string{s.K.Leader}, args...)
	if err != nil {
		return 0, nil, err
	}
	return toInt(r[1]), r[2:], nil
}

// FinishOpening is the CAS OPENING → ACTIVE, gen + 1 (§6.2 step 5). false = state was not OPENING.
func (s *Store) FinishOpening(ctx context.Context, leaderID string) (bool, error) {
	r, err := s.runOK(ctx, "finishOpening", wrFinishOpening, []string{s.K.Leader, s.K.Cfg}, leaderID)
	if err != nil {
		return false, err
	}
	return r[0] == "OK", nil
}

// AcquireOpenLock is SET openLock NX PX. token is per run, so one run can never renew or release another's lock.
func (s *Store) AcquireOpenLock(ctx context.Context, token string, ttl time.Duration) (bool, error) {
	return s.r.SetNX(ctx, s.K.OpenLock, token, ttl).Result()
}

func (s *Store) RenewOpenLock(ctx context.Context, id string, ttlMs int64) (bool, error) {
	return s.runBool(ctx, wrOpenLock, []string{s.K.OpenLock}, id, "renew", fmtInt(ttlMs))
}

func (s *Store) ReleaseOpenLock(ctx context.Context, id string) error {
	_, err := s.run(ctx, wrOpenLock, []string{s.K.OpenLock}, id, "release", "0")
	return err
}

// UnlinkKeys is a leader-gated UNLINK; returns how many keys existed.
func (s *Store) UnlinkKeys(ctx context.Context, leaderID string, keys []string) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	args := make([]any, 0, len(keys)+1)
	args = append(args, leaderID)
	for _, k := range keys {
		args = append(args, k)
	}
	r, err := s.runOK(ctx, "unlinkKeys", wrUnlinkKeys, []string{s.K.Leader}, args...)
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

// ---------- recovery (§9.1) ----------

// ForceState sets cfg.state whatever it is, gen + 1. Returns the new gen; ok=false when cfg is missing.
func (s *Store) ForceState(ctx context.Context, leaderID string, state core.WrState) (gen int64, ok bool, err error) {
	r, err := s.runOK(ctx, "forceState", wrForceState, []string{s.K.Leader, s.K.Cfg}, leaderID, string(state))
	if err != nil {
		return 0, false, err
	}
	if r[0] != "OK" {
		return 0, false, nil
	}
	return toInt(r[1]), true, nil
}

// SetBoot stores the boot marker; value "" generates a UUID (the TS default).
func (s *Store) SetBoot(ctx context.Context, leaderID, value string) (bool, error) {
	if value == "" {
		value = uuid.NewString()
	}
	return s.runBool(ctx, wrSetBoot, []string{s.K.Leader, s.K.Boot}, leaderID, value)
}

// ReadGaps returns the recovery gaps (ZSET member 'from:to', score from), ascending. advance.lua consumes them.
func (s *Store) ReadGaps(ctx context.Context) ([]Gap, error) {
	m, err := s.r.ZRange(ctx, s.K.Gap, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	out := make([]Gap, len(m))
	for i, x := range m {
		from, to, _ := strings.Cut(x, ":")
		out[i] = Gap{From: toInt(from), To: toInt(to)}
	}
	return out, nil
}

// RestoreCountersArgs are the values RestoreCounters raises the counters to.
type RestoreCountersArgs struct{ Serving, ActiveClock, CeilingFloor, KnownIssued int64 }

// RestoreCounters raises serving/activeClock to PG's values, issued := max(issued, ceilingFloor), and
// records the gap after KnownIssued (the highest number PG knows was handed out). PG ceiling must already be raised.
func (s *Store) RestoreCounters(ctx context.Context, leaderID string, v RestoreCountersArgs) (oldIssued, issued int64, err error) {
	k := s.K
	r, err := s.runOK(ctx, "restoreCounters", wrRestoreCounters, []string{k.Leader, k.Serving, k.ActiveClock, k.Issued, k.Gap},
		leaderID, fmtInt(v.Serving), fmtInt(v.ActiveClock), fmtInt(v.CeilingFloor), fmtInt(v.KnownIssued))
	if err != nil {
		return 0, 0, err
	}
	return toInt(r[1]), toInt(r[2]), nil
}

// PassedRow is one `passed` member in advance.lua's format (16-digit zero-padded activeClock), score = serving.
type PassedRow struct{ ActiveClockMs, Serving int64 }

func (s *Store) RestorePassed(ctx context.Context, leaderID string, rows []PassedRow) error {
	if len(rows) == 0 {
		return nil
	}
	args := []any{leaderID}
	for _, x := range rows {
		args = append(args, fmt.Sprintf("%016d", x.ActiveClockMs), fmtInt(x.Serving))
	}
	ok, err := s.runBool(ctx, wrRestorePassed, []string{s.K.Leader, s.K.Passed}, args...)
	if err != nil {
		return err
	}
	if !ok {
		return notLeader("restorePassed")
	}
	return nil
}

// RestoreEntries returns how many entries were (re)written from PG.
func (s *Store) RestoreEntries(ctx context.Context, leaderID string, rows []RestoreTicket) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	args := []any{leaderID, s.K.Prefix}
	for _, x := range rows {
		args = append(args, x.Cid, fmtInt(x.UpdatedAtMs), optNum(x.Seq), string(x.Status), optNum(x.FirstTryAt))
	}
	r, err := s.runOK(ctx, "restoreEntries", wrRestoreEntries, []string{s.K.Leader, s.K.Pre, s.K.PreSnap}, args...)
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

func (s *Store) RestoreAdmissions(ctx context.Context, leaderID string, rows []RestoreAdmission) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	args := []any{leaderID, s.K.Prefix}
	for _, x := range rows {
		args = append(args, x.Cid, x.Jti, fmtInt(x.Seq), fmtInt(x.AdmExp), x.AdmJwt, fmtInt(x.HoldsUsed))
	}
	r, err := s.runOK(ctx, "restoreAdmissions", wrRestoreAdmissions, []string{s.K.Leader, s.K.Active}, args...)
	if err != nil {
		return 0, err
	}
	return toInt(r[1]), nil
}

func (s *Store) RestoreRevocations(ctx context.Context, leaderID string, rows []RestoreRevocation) error {
	if len(rows) == 0 {
		return nil
	}
	k := s.K
	args := []any{leaderID, k.Prefix}
	for _, x := range rows {
		kind := "j"
		if x.Kind == "cid" {
			kind = "c"
		}
		args = append(args, kind, x.ID, fmtInt(max(1, x.TtlMs)))
	}
	_, err := s.runOK(ctx, "restoreRevocations", wrRestoreRevocations, []string{k.Leader, k.Pre, k.Active}, args...)
	return err
}

// ResetForSession starts a new session (keys carry no epoch): delete every `wr:{qid}:*` key except
// `leader` and `openLock`, then write the full cfg and a new boot. Runs ONLY between sessions. cfg goes
// first, so join/redeem fail closed (WR_RECOVERING) while the SCAN runs. SCAN + leader-gated UNLINK in
// batches, then a leader-gated seed. Also used by recovery when Redis holds another session's cfg.
// false = not the leader (nothing deleted, or the deletion stopped at the batch where leadership was lost).
func (s *Store) ResetForSession(ctx context.Context, leaderID string, cfg WrCfg) (bool, error) {
	k := s.K
	cur, err := s.r.Get(ctx, k.Leader).Result()
	if errors.Is(err, redis.Nil) || (err == nil && cur != leaderID) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	keep := map[string]bool{k.Leader: true, k.OpenLock: true}
	pattern := strings.NewReplacer(`*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`, `\`, `\\`).Replace(k.Prefix) + "*"
	if _, err := s.UnlinkKeys(ctx, leaderID, []string{k.Cfg}); err != nil {
		return false, ignoreNotLeader(err)
	}
	var cursor uint64
	for {
		keys, next, err := s.r.Scan(ctx, cursor, pattern, 1000).Result()
		if err != nil {
			return false, err
		}
		cursor = next
		var del []string
		for _, x := range keys {
			if !keep[x] {
				del = append(del, x)
			}
		}
		if _, err := s.UnlinkKeys(ctx, leaderID, del); err != nil {
			return false, ignoreNotLeader(err)
		}
		if cursor == 0 {
			break
		}
	}
	args := append([]any{leaderID, uuid.NewString()}, flatten(CfgToHash(cfg))...)
	return s.runBool(ctx, wrSeedSession, []string{k.Leader, k.Cfg, k.Boot}, args...)
}

// ignoreNotLeader maps ErrNotLeader to (false, nil) at the call site; other errors pass through.
func ignoreNotLeader(err error) error {
	if errors.Is(err, ErrNotLeader) {
		return nil
	}
	return err
}
