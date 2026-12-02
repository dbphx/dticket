package guard

// What the guard reads of the waiting room in PG (plan services-split Task 14, cross-module SQL #24): which
// session gates an event (Resolve), the live session a queue's Redis-down state fallback names (id, epoch, valve
// 2 limits), and the revoked customers / admissions of the Redis-down revocation fallback. A QueueDirectory
// answers them from one of two places (GUARD_QUEUE_SOURCE):
//   - projection (the default): commerce's own tables wr_queue / wr_revocation, kept by the consumer group
//     commerce.wr-projection from the waiting room's events (waitingroom.session.state, waitingroom.customer.
//     revoked, waitingroom.admission.revoked). No read leaves commerce's schema.
//   - wrpg (the rollback): the waiting room's tables (waitingroom.waiting_room_session / _revocation /
//     _admission), schema-qualified; svc_commerce needs ops/grant-wr-to-commerce.sql.
// Both answer the same questions with the same rules; the projection trails the waiting room by the relay and
// consumer lag (TestProjectionLagBound: a session's end is seen ≤ 1 s after its commit, plus the guard's 1 s
// queue cache). The Redis path, which decides while Redis is up, is unchanged.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/contracts/wrredis"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/wr/core"
)

// GUARD_QUEUE_SOURCE values.
const (
	QueueSourceProjection = "projection"
	QueueSourceWRPG       = "wrpg"
)

// EventQueueSession is an event queue's non-ENDED session as the guard needs it: Live once prequeue_at has come
// (the event's orders need its admission), else it is scheduled and not open yet (QUEUE_NOT_OPEN).
type EventQueueSession struct {
	PrequeueAt, OpensAt time.Time
	Live                bool
}

// QueueDirectory is the guard's PG view of the waiting room.
type QueueDirectory interface {
	// EventQueueSession returns event queue eventID's non-ENDED session, nil when it has none (main and invalid
	// qids: nil).
	EventQueueSession(ctx context.Context, eventID string) (*EventQueueSession, error)
	// LiveSession returns queue qid's live session (not ENDED, prequeue_at has come), nil when none.
	LiveSession(ctx context.Context, qid string) (*LiveSession, error)
	// Revoked returns session sessionID's revoked customer ids and revoked admission jtis (lower case).
	Revoked(ctx context.Context, sessionID string) (cids, jtis map[string]bool, err error)
}

// DirectoryOption configures NewQueueDirectory.
type DirectoryOption func(*projectionDirectory)

// WithGateCfg gives the projection directory the event queues' Redis cfg (the shared Redis contract, wrredis)
// as a second witness of a gate: a projection that has no live session for an event (none, or its session
// ENDED) is behind or stalled when the event queue's cfg runs a session the projection has not seen ended, and
// the event is then gated (fix round 1, I1: the guard never fails open for a gate switched on while the relay,
// the queue controller or commerce.wr-projection is down). timeout bounds the read (0 = 250 ms); a failed read
// leaves the projection's answer (Redis down: the projection is the only witness left). The wrpg rollback reads
// the waiting room's own rows and needs no witness.
func WithGateCfg(rdb redis.UniversalClient, timeout time.Duration, log *slog.Logger) DirectoryOption {
	return func(d *projectionDirectory) {
		if timeout <= 0 {
			timeout = 250 * time.Millisecond
		}
		d.rdb, d.timeout, d.log = rdb, timeout, logOrDiscard(log)
	}
}

// WithBreaker routes the gate witness read through the guard's shared Redis breaker (M2): while it is open the
// read is skipped (the projection is the only witness, as on a read error), so a Redis that is down costs no
// RedisTimeout per event per second; a down error counts toward it, a success closes it.
func WithBreaker(b *Breaker) DirectoryOption {
	return func(d *projectionDirectory) { d.breaker = b }
}

// NewQueueDirectory returns source's directory on pool ("" = projection).
func NewQueueDirectory(pool *pgxpool.Pool, source string, opts ...DirectoryOption) (QueueDirectory, error) {
	switch source {
	case "", QueueSourceProjection:
		d := projectionDirectory{pool: pool}
		for _, o := range opts {
			o(&d)
		}
		return d, nil
	case QueueSourceWRPG:
		return wrpgDirectory{pool: pool}, nil
	}
	return nil, fmt.Errorf("guard: queue source %q is not %s or %s", source, QueueSourceProjection, QueueSourceWRPG)
}

func isEventQueue(eventID string) bool {
	return eventID != "" && core.ValidQid(eventID) && eventID != core.MainQid
}

func scanEventQueueSession(row pgx.Row) (*EventQueueSession, error) {
	var s EventQueueSession
	err := row.Scan(&s.PrequeueAt, &s.OpensAt, &s.Live)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.PrequeueAt, s.OpensAt = s.PrequeueAt.UTC(), s.OpensAt.UTC()
	return &s, nil
}

func scanLiveSession(row pgx.Row) (*LiveSession, error) {
	var s LiveSession
	var hb, hr int
	err := row.Scan(&s.ID, &s.Epoch, &hb, &hr)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.HoldBudget, s.HoldRate = float64(hb), float64(hr)
	return &s, nil
}

func idSet(rows pgx.Rows) (map[string]bool, error) {
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[strings.ToLower(id)] = true
	}
	return out, nil
}

// ---------- wrpg: the waiting room's tables (the rollback) ----------

type wrpgDirectory struct{ pool *pgxpool.Pool }

func (d wrpgDirectory) EventQueueSession(ctx context.Context, eventID string) (*EventQueueSession, error) {
	if !isEventQueue(eventID) {
		return nil, nil
	}
	return scanEventQueueSession(d.pool.QueryRow(ctx, `SELECT prequeue_at, opens_at, prequeue_at <= now()
		FROM waitingroom.waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED' ORDER BY prequeue_at DESC LIMIT 1`, eventID))
}

func (d wrpgDirectory) LiveSession(ctx context.Context, qid string) (*LiveSession, error) {
	return scanLiveSession(d.pool.QueryRow(ctx, `SELECT id::text, epoch, hold_budget, hold_rate FROM waitingroom.waiting_room_session
		WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now() ORDER BY prequeue_at DESC LIMIT 1`, qid))
}

func (d wrpgDirectory) Revoked(ctx context.Context, sessionID string) (map[string]bool, map[string]bool, error) {
	rows, err := d.pool.Query(ctx, `SELECT customer_id::text FROM waitingroom.waiting_room_revocation WHERE session_id = $1`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	cids, err := idSet(rows)
	if err != nil {
		return nil, nil, err
	}
	// only unexpired admissions: an expired token is refused by its exp anyway, and order.paid revokes one admission
	// per paid order (GO-API-106), so the full set would grow with the sale
	rows, err = d.pool.Query(ctx, `SELECT jti::text FROM waitingroom.waiting_room_admission
		WHERE session_id = $1 AND revoked_at IS NOT NULL AND expires_at > now()`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	jtis, err := idSet(rows)
	return cids, jtis, err
}

// ---------- projection: commerce.wr_queue / wr_revocation (the default) ----------

type projectionDirectory struct {
	pool *pgxpool.Pool
	// rdb: the event queues' Redis cfg, the gate's second witness (WithGateCfg); nil = the projection only
	rdb     redis.UniversalClient
	timeout time.Duration
	log     *slog.Logger
	breaker *Breaker // WithBreaker; nil = none
}

// EventQueueSession: the projected non-ENDED session. With no such row (none, or the projected session ENDED)
// the event queue's Redis cfg is read too: a cfg that runs a session (state not OFF) other than the one the
// projection holds ENDED means the projection is behind a gate switched on (or a new session): the event is
// gated (Live; the state step then reads that cfg as for any live queue: ADMISSION_REQUIRED, the go-live 503 …).
// The read happens only on a miss of the guard's 1 s event → queue cache, for an event without a projected live
// gate: at most one HMGET per such event per second per process, never per request.
func (d projectionDirectory) EventQueueSession(ctx context.Context, eventID string) (*EventQueueSession, error) {
	if !isEventQueue(eventID) {
		return nil, nil
	}
	var s EventQueueSession
	var sessionID, state string
	var epoch int64
	err := d.pool.QueryRow(ctx, `SELECT session_id::text, state, epoch, prequeue_at, opens_at, prequeue_at <= now() FROM wr_queue
		WHERE queue_id = $1`, eventID).Scan(&sessionID, &state, &epoch, &s.PrequeueAt, &s.OpensAt, &s.Live)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if found && state != "ENDED" {
		s.PrequeueAt, s.OpensAt = s.PrequeueAt.UTC(), s.OpensAt.UTC()
		return &s, nil
	}
	if d.rdb == nil {
		return nil, nil
	}
	if d.breaker != nil && d.breaker.IsOpen() {
		return nil, nil // Redis down (M2): the projection is the only witness, as on a read error below
	}
	// one round trip: the queue's cfg and the gate's armed marker (written by gate ON right after its commit, so
	// a gate switched on while the controller is down, before any cfg exists, is seen too)
	k := wrredis.NewKeys(eventID)
	type witness struct {
		cfg   []any
		armed string
	}
	w, err := withTimeout(ctx, d.timeout, "gate witness read", func(ctx context.Context) (witness, error) {
		pipe := d.rdb.Pipeline()
		hm := pipe.HMGet(ctx, k.Cfg, "state", "sessionId", "epoch")
		ar := pipe.Get(ctx, k.Armed)
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return witness{}, err
		}
		return witness{cfg: hm.Val(), armed: ar.Val()}, nil
	})
	if err != nil {
		if down, _ := classify(err); down && d.breaker != nil {
			d.breaker.Failure()
		}
		d.log.Warn("admission guard: event queue cfg unreadable, gate from the projection only", "eventId", eventID, "err", err.Error())
		return nil, nil
	}
	if d.breaker != nil {
		d.breaker.Success()
	}
	// a session the projection already holds (its ENDED row, of this epoch or a later one) is no witness
	seen := func(ep int64, sid string) bool {
		return found && (ep > 0 && ep <= epoch || strings.EqualFold(sid, sessionID))
	}
	cfgState, _ := w.cfg[0].(string)
	cfgSession, _ := w.cfg[1].(string)
	cfgEpochRaw, _ := w.cfg[2].(string)
	cfgEpoch, _ := strconv.ParseInt(cfgEpochRaw, 10, 64)
	cfgLive := cfgState != "" && cfgState != string(core.StateOff) && !seen(cfgEpoch, cfgSession)
	armEpoch, armSession, armed := wrredis.ParseArmed(w.armed)
	armedLive := armed && !seen(armEpoch, armSession)
	if !cfgLive && !armedLive {
		return nil, nil
	}
	d.log.Warn("admission guard: the event queue runs (or arms) a session the projection does not show: gated (projection behind)",
		"eventId", eventID, "cfgState", cfgState, "cfgSessionId", cfgSession, "armed", w.armed, "projectedSessionId", sessionID)
	gateFromCfg.Inc()
	return &EventQueueSession{Live: true}, nil
}

func (d projectionDirectory) LiveSession(ctx context.Context, qid string) (*LiveSession, error) {
	return scanLiveSession(d.pool.QueryRow(ctx, `SELECT session_id::text, epoch, hold_budget, hold_rate FROM wr_queue
		WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now()`, qid))
}

func (d projectionDirectory) Revoked(ctx context.Context, sessionID string) (map[string]bool, map[string]bool, error) {
	// expired admission rows are skipped (expires_at NULL: customer rows, and admission rows applied before commerce
	// 00004): the token's exp refuses them anyway (GO-API-106: one row per paid order)
	rows, err := d.pool.Query(ctx, `SELECT kind, subject::text FROM wr_revocation
		WHERE session_id = $1 AND (expires_at IS NULL OR expires_at > now())`, sessionID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cids, jtis := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var kind, subject string
		if err := rows.Scan(&kind, &subject); err != nil {
			return nil, nil, err
		}
		if kind == "admission" {
			jtis[strings.ToLower(subject)] = true
		} else {
			cids[strings.ToLower(subject)] = true
		}
	}
	return cids, jtis, rows.Err()
}

// gateFromCfg counts the gates the projection did not show and the event queue's Redis cfg did (the projection
// behind: relay, queue controller or commerce.wr-projection late or down). > 0 → check their lag.
var gateFromCfg = func() prometheus.Counter {
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "dticket_guard_gate_from_cfg_total",
		Help: "Event gates the guard took from the event queue's Redis cfg because commerce.wr_queue did not show them."})
	metrics.Registry().MustRegister(c)
	return c
}()

// ---------- the projection's consumer (commerce.wr-projection) ----------

// Topics and group of the waiting room's events.
const (
	WRProjectionGroup  = "commerce.wr-projection"
	TopicSessionState  = "dticket.waitingroom.session-state.v1"
	TopicRevocation    = "dticket.waitingroom.revocation.v1"
	typeSessionState   = "waitingroom.session.state"
	typeAdmissionRevok = "waitingroom.admission.revoked"
	typeCustomerRevok  = "waitingroom.customer.revoked"
)

// RowQuerier is a pool or a transaction.
type RowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ApplySessionState upserts st into wr_queue when (epoch, version) is above the row's: a later session of the
// queue (higher epoch) always wins, a session's own writes are ordered by version, and a replayed or older
// snapshot changes nothing. Returns whether it applied.
func ApplySessionState(ctx context.Context, db RowQuerier, st *eventsv1.SessionState) (bool, error) {
	var event *string
	if id := st.GetEventId(); id != "" {
		event = &id
	}
	var closes *time.Time
	if st.GetClosesAt() != nil {
		t := st.GetClosesAt().AsTime()
		closes = &t
	}
	var n int
	err := db.QueryRow(ctx, `WITH up AS (
		INSERT INTO wr_queue AS q (queue_id, session_id, event_id, state, prequeue_at, opens_at, closes_at, epoch, hold_budget,
		  hold_rate, version, applied_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, clock_timestamp())
		ON CONFLICT (queue_id) DO UPDATE SET session_id = EXCLUDED.session_id, event_id = EXCLUDED.event_id, state = EXCLUDED.state,
		  prequeue_at = EXCLUDED.prequeue_at, opens_at = EXCLUDED.opens_at, closes_at = EXCLUDED.closes_at, epoch = EXCLUDED.epoch,
		  hold_budget = EXCLUDED.hold_budget, hold_rate = EXCLUDED.hold_rate, version = EXCLUDED.version, applied_at = EXCLUDED.applied_at
		WHERE (q.epoch, q.version) < (EXCLUDED.epoch, EXCLUDED.version)
		RETURNING 1)
		SELECT count(*) FROM up`, st.GetQueueId(), st.GetSessionId(), event, st.GetState(), st.GetPrequeueAt().AsTime(),
		st.GetOpensAt().AsTime(), closes, st.GetEpoch(), st.GetHoldBudget(), st.GetHoldRate(), st.GetVersion()).Scan(&n)
	return n > 0, err
}

// ApplyRevocation inserts rv (kind admission: subject = jti; customer: the customer id). A redelivery changes
// nothing (ON CONFLICT DO NOTHING on (session, kind, subject)).
func ApplyRevocation(ctx context.Context, db RowQuerier, typ string, rv *eventsv1.Revocation) error {
	kind, subject := "customer", rv.GetCustomerId()
	if typ == typeAdmissionRevok {
		kind, subject = "admission", rv.GetJti()
	}
	revokedAt := time.Now()
	if rv.GetRevokedAt() != nil {
		revokedAt = rv.GetRevokedAt().AsTime()
	}
	var expiresAt *time.Time // admission rows: the admission's expiry (nil from producers before GO-API-106)
	if kind == "admission" && rv.GetExpiresAt() != nil {
		t := rv.GetExpiresAt().AsTime()
		expiresAt = &t
	}
	var n int
	return db.QueryRow(ctx, `WITH ins AS (
		INSERT INTO wr_revocation (session_id, kind, subject, queue_id, epoch, revoked_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT DO NOTHING RETURNING 1)
		SELECT count(*) FROM ins`, rv.GetSessionId(), kind, subject, rv.GetQueueId(), rv.GetEpoch(), revokedAt, expiresAt).Scan(&n)
}

// CleanupRevocations deletes the revocations of sessions that are no longer their queue's current one, 8 days
// after the revocation (longer than the revocation topic's 7-day retention). A live session's revocations stay
// for as long as it lives (a gate has no end time).
// Admission rows whose admission has expired (expires_at, GO-API-106: one per paid order) go as soon as they
// expire: the token's exp refuses them anyway, and a redelivered event that brings one back is skipped by the read.
func CleanupRevocations(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	tag, err := pool.Exec(ctx, `DELETE FROM wr_revocation r WHERE (r.revoked_at < now() - interval '8 days'
		AND NOT EXISTS (SELECT 1 FROM wr_queue q WHERE q.session_id = r.session_id AND q.state <> 'ENDED'))
		OR (r.kind = 'admission' AND r.expires_at < now())`)
	return tag.RowsAffected(), err
}

var eventUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// WRProjection is the consumer of commerce.wr-projection. Blocking (no DLQ, alert P1): skipping a session state
// could miss a gate going live, skipping a revocation could let a revoked admission buy while Redis is down.
type WRProjection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group.
func (p *WRProjection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: WRProjectionGroup, Topics: []string{TopicSessionState, TopicRevocation},
		Blocking: true, Handle: p.Handle, Log: p.Log}
}

func validUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// Handle applies one record. A record that does not decode, or whose queue id is not its key, or that lacks what
// the guard reads, is kafkax.ErrPermanent (the partition blocks: fix and replay, never skip).
func (p *WRProjection) Handle(ctx context.Context, r kafkax.Record) error {
	switch typ := r.EventType(); typ {
	case typeSessionState:
		var st eventsv1.SessionState
		if err := eventUnmarshal.Unmarshal(r.Value, &st); err != nil {
			return fmt.Errorf("wr projection: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
		}
		if st.GetQueueId() != r.Key || !core.ValidQid(st.GetQueueId()) || !validUUID(st.GetSessionId()) || st.GetState() == "" ||
			st.GetEpoch() <= 0 || st.GetVersion() <= 0 || st.GetPrequeueAt() == nil || st.GetOpensAt() == nil {
			return fmt.Errorf("wr projection: session state of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
		}
		_, err := ApplySessionState(ctx, p.Pool, &st)
		return p.failed(err, r)
	case typeAdmissionRevok, typeCustomerRevok:
		var rv eventsv1.Revocation
		if err := eventUnmarshal.Unmarshal(r.Value, &rv); err != nil {
			return fmt.Errorf("wr projection: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
		}
		subject := rv.GetCustomerId()
		if typ == typeAdmissionRevok {
			subject = rv.GetJti()
		}
		if rv.GetQueueId() != r.Key || !validUUID(rv.GetSessionId()) || !validUUID(subject) {
			return fmt.Errorf("wr projection: revocation of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
		}
		return p.failed(ApplyRevocation(ctx, p.Pool, typ, &rv), r)
	}
	return nil
}

func (p *WRProjection) failed(err error, r kafkax.Record) error {
	if err != nil {
		log := p.Log
		if log == nil {
			log = slog.Default()
		}
		log.Error("wr projection: apply failed, retrying", "alert", "P1", "key", r.Key, "type", r.EventType(), "event", r.EventID(),
			"err", err.Error())
	}
	return err
}
