package pg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/wr/core"
)

const restoreBatch = 5000

// Querier is satisfied by *pgxpool.Pool and pgx.Tx; methods taking one run inside a caller's transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Repo is the waiting-room PG repository (WrRepo in TS).
type Repo struct {
	pool *pgxpool.Pool
	// carriedFromCommerce: CarriedOrders joins commerce's hold / orders (WR_ORDER_EVENTS=outbox, the rollback)
	// instead of the waitingroom.carried_order projection (kafka, the default).
	carriedFromCommerce bool
}

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// WithCommerceCarried makes CarriedOrders read commerce's hold / orders (WR_ORDER_EVENTS=outbox: nothing feeds
// the projection then; needs ops/grant-commerce-outbox-to-wr.sql for svc_waitingroom).
func (r *Repo) WithCommerceCarried() *Repo {
	r.carriedFromCommerce = true
	return r
}

// Pool returns the underlying pool.
func (r *Repo) Pool() *pgxpool.Pool { return r.pool }

// Tx runs fn in one transaction (BEGIN/COMMIT, ROLLBACK on error).
func (r *Repo) Tx(ctx context.Context, fn func(q Querier) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	// Rollback after Commit is a no-op; it runs on error and on a panic in fn (releasing the connection
	// and its locks) and must survive a cancelled ctx.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func utc(t time.Time) time.Time { return t.UTC() }

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (r *Repo) q(c Querier) Querier {
	if c == nil {
		return r.pool
	}
	return c
}

// ---- row mappers

const sessionCols = `id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
 hold_rate, hold_budget, admission_ttl_s, redeem_window_s, auto_brake, hard_pause, hard_pause_cleared_at,
 require_phone_verified, turnstile_mode, message_vi, message_en, issued_ceiling, created_by, created_at, updated_at, event_id::text,
 hard_pause_auto, hard_pause_reason, hard_pause_at`

func scanSession(row pgx.Row) (*SessionRow, error) {
	var s SessionRow
	var state string
	err := row.Scan(&s.ID, &s.QueueID, &s.Epoch, &state, &s.PrequeueAt, &s.OpensAt, &s.ClosesAt, &s.Rate, &s.Burst, &s.MaxActive,
		&s.HoldRate, &s.HoldBudget, &s.AdmissionTtlS, &s.RedeemWindowS, &s.AutoBrake, &s.HardPause, &s.HardPauseClearedAt,
		&s.RequirePhoneVerified, &s.TurnstileMode, &s.MessageVi, &s.MessageEn, &s.IssuedCeiling, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt, &s.EventID,
		&s.HardPauseAuto, &s.HardPauseReason, &s.HardPauseAt)
	if err != nil {
		return nil, err
	}
	s.State = core.SessionState(state)
	s.PrequeueAt, s.OpensAt, s.CreatedAt, s.UpdatedAt = utc(s.PrequeueAt), utc(s.OpensAt), utc(s.CreatedAt), utc(s.UpdatedAt)
	s.ClosesAt, s.HardPauseClearedAt, s.HardPauseAt = utcPtr(s.ClosesAt), utcPtr(s.HardPauseClearedAt), utcPtr(s.HardPauseAt)
	return &s, nil
}

func one[T any](row pgx.Row, scan func(pgx.Row) (*T, error)) (*T, error) {
	v, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return v, err
}

// client_ip is inet; client_ip::text would append /32, so it is read as a netip.Prefix and unmasked.
const ticketCols = `customer_id, seq, status, first_try_at_clock, joined_at, updated_at, client_ip, device_hash`

func scanTicket(row pgx.Row) (TicketRow, error) {
	var t TicketRow
	var status string
	var ip *netip.Prefix
	if err := row.Scan(&t.CustomerID, &t.Seq, &status, &t.FirstTryAtClock, &t.JoinedAt, &t.UpdatedAt, &ip, &t.DeviceHash); err != nil {
		return t, err
	}
	t.Status = core.EntryStatus(status)
	t.JoinedAt, t.UpdatedAt = utc(t.JoinedAt), utc(t.UpdatedAt)
	if ip != nil {
		s := ip.Addr().String()
		if ip.Bits() != ip.Addr().BitLen() {
			s = ip.String()
		}
		t.ClientIP = &s
	}
	return t, nil
}

const admissionCols = `jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, holds_used, released_at, revoked_at`

func scanAdmission(row pgx.Row) (AdmissionRow, error) {
	var a AdmissionRow
	if err := row.Scan(&a.JTI, &a.SessionID, &a.CustomerID, &a.Seq, &a.KID, &a.Token, &a.RedeemedAt, &a.ExpiresAt,
		&a.HoldsUsed, &a.ReleasedAt, &a.RevokedAt); err != nil {
		return a, err
	}
	a.RedeemedAt, a.ExpiresAt = utc(a.RedeemedAt), utc(a.ExpiresAt)
	a.ReleasedAt, a.RevokedAt = utcPtr(a.ReleasedAt), utcPtr(a.RevokedAt)
	return a, nil
}

const batchCols = `session_id, batch_no, base_seq, size, seed, status`

func scanBatch(row pgx.Row) (OpenBatchRow, error) {
	var b OpenBatchRow
	err := row.Scan(&b.SessionID, &b.BatchNo, &b.BaseSeq, &b.Size, &b.Seed, &b.Status)
	return b, err
}

func collect[T any](rows pgx.Rows, scan func(pgx.Row) (T, error)) ([]T, error) {
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- sessions

func (r *Repo) SessionByID(ctx context.Context, id string) (*SessionRow, error) {
	return one(r.pool.QueryRow(ctx, `SELECT `+sessionCols+` FROM waiting_room_session WHERE id = $1`, id), scanSession)
}

// LiveSession returns the queue's non-ENDED session (qid "" = "main"), or nil.
func (r *Repo) LiveSession(ctx context.Context, qid string) (*SessionRow, error) {
	if qid == "" {
		qid = "main"
	}
	return one(r.pool.QueryRow(ctx,
		`SELECT `+sessionCols+` FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED'`, qid), scanSession)
}

// LiveQueues are the distinct queue ids that have a non-ENDED session.
func (r *Repo) LiveQueues(ctx context.Context) ([]string, error) {
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT queue_id FROM waiting_room_session WHERE state <> 'ENDED' ORDER BY queue_id`)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (string, error) {
		var q string
		err := row.Scan(&q)
		return q, err
	})
}

// LiveQueue is one queue with a non-ENDED session and that session's prequeue_at.
type LiveQueue struct {
	Qid        string
	PrequeueAt time.Time
}

// LiveQueueSessions lists every queue with a non-ENDED session (at most one per queue: wrs_one_live) and its
// prequeue_at: one query from which queue-http answers both "is this queue live" and ResolveQueue.
func (r *Repo) LiveQueueSessions(ctx context.Context) ([]LiveQueue, error) {
	rows, err := r.pool.Query(ctx, `SELECT queue_id, prequeue_at FROM waiting_room_session WHERE state <> 'ENDED' ORDER BY queue_id`)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (LiveQueue, error) {
		var q LiveQueue
		err := row.Scan(&q.Qid, &q.PrequeueAt)
		q.PrequeueAt = q.PrequeueAt.UTC()
		return q, err
	})
}

// ResolveQueue is the one rule for which queue serves an event: an event is gated only by its own queue,
// so it is the event's own queue while it has a non-ENDED session whose prequeue_at has come, else
// ("", false); main is never consulted for an event.
func (r *Repo) ResolveQueue(ctx context.Context, eventID string) (qid string, live bool, err error) {
	if !core.ValidQid(eventID) || eventID == core.MainQid {
		return "", false, nil
	}
	var n int
	if err = r.pool.QueryRow(ctx,
		`SELECT count(*) FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now()`,
		eventID).Scan(&n); err != nil {
		return "", false, err
	}
	if n > 0 {
		return eventID, true, nil
	}
	return "", false, nil
}

// CreateSession inserts a SCHEDULED session with the queue's next epoch (max + 1). It fails on the
// one-live-session unique index (wrs_one_live, 23505) if a non-ENDED session exists. c: a caller's
// transaction (nil = the pool).
func (r *Repo) CreateSession(ctx context.Context, s NewSession, c Querier) (*SessionRow, error) {
	qid := s.QueueID
	if qid == "" {
		qid = "main"
	}
	return scanSession(r.q(c).QueryRow(ctx,
		`INSERT INTO waiting_room_session
         (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
          hold_rate, hold_budget, admission_ttl_s, redeem_window_s, auto_brake, require_phone_verified,
          turnstile_mode, message_vi, message_en, created_by, event_id)
       SELECT $1, $2, COALESCE(max(epoch), 0) + 1, 'SCHEDULED', $3, $4, $5, $6, $7, $8,
          COALESCE($9, 150), COALESCE($10, 6), COALESCE($11, 900), COALESCE($12, 600), COALESCE($13, true),
          COALESCE($14, true), COALESCE($15, 'managed'), $16, $17, $18, $19::uuid
       FROM waiting_room_session WHERE queue_id = $2
       RETURNING `+sessionCols,
		uuid.NewString(), qid, s.PrequeueAt, s.OpensAt, s.ClosesAt, s.Rate,
		s.Burst, s.MaxActive, s.HoldRate, s.HoldBudget, s.AdmissionTtlS,
		s.RedeemWindowS, s.AutoBrake, s.RequirePhoneVerified, s.TurnstileMode,
		s.MessageVi, s.MessageEn, s.CreatedBy, s.EventID))
}

// UpdateSessionState is a CAS: it moves the session to state only while its PG state is one of from.
// false = someone else (an admin action, typically end) changed it first.
func (r *Repo) UpdateSessionState(ctx context.Context, id string, state core.SessionState, from []core.SessionState) (bool, error) {
	f := make([]string, len(from))
	for i, s := range from {
		f[i] = string(s)
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_session SET state = $2, updated_at = now() WHERE id = $1 AND state = ANY($3::text[])`,
		id, string(state), f)
	return tag.RowsAffected() > 0, err
}

// SetHardPause bumps updated_at so the controller's version sync picks it up.
func (r *Repo) SetHardPause(ctx context.Context, id string, value bool) error {
	_, err := r.pool.Exec(ctx, `UPDATE waiting_room_session SET hard_pause = $2, updated_at = now() WHERE id = $1`, id, value)
	return err
}

// PersistAutoHardPause persists an automatic hard-pause (reason PG_UNWRITABLE / WRITER_LAG) unless an admin
// resumed after pausedAt. A session already hard-paused keeps who paused it (a manual pause stays manual).
func (r *Repo) PersistAutoHardPause(ctx context.Context, id string, pausedAt time.Time, reason string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_session SET hard_pause = true,
           hard_pause_auto = CASE WHEN hard_pause THEN hard_pause_auto ELSE true END,
           hard_pause_reason = CASE WHEN hard_pause THEN hard_pause_reason ELSE $3 END,
           hard_pause_at = CASE WHEN hard_pause THEN hard_pause_at ELSE $2 END,
           updated_at = now()
       WHERE id = $1 AND (hard_pause_cleared_at IS NULL OR hard_pause_cleared_at <= $2)`, id, pausedAt, reason)
	return tag.RowsAffected() > 0, err
}

// ProbeWrite is the controller's PG write probe while a session is auto-paused (GO-API-136): a no-op UPDATE of the
// session row (no column changes, so no trigger event and no version bump) that fails exactly when PG cannot write.
func (r *Repo) ProbeWrite(ctx context.Context, id string) error {
	_, err := r.pool.Exec(ctx, `UPDATE waiting_room_session SET hard_pause = hard_pause WHERE id = $1`, id)
	return err
}

// RaiseCeiling is monotonic: it never lowers the ceiling.
func (r *Repo) RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_session SET issued_ceiling = GREATEST(issued_ceiling, $2) WHERE id = $1`, sessionID, newCeiling)
	return err
}

// ---- admissions and revocations

func (r *Repo) InsertAdmission(ctx context.Context, a AdmissionRow) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO waiting_room_admission
        (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, holds_used, released_at, revoked_at)
       VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		a.JTI, a.SessionID, a.CustomerID, a.Seq, a.KID, a.Token, a.RedeemedAt, a.ExpiresAt, a.HoldsUsed, a.ReleasedAt, a.RevokedAt)
	return err
}

// AdmissionForSeq returns the admission of (session, customer, seq) in any state, or nil.
func (r *Repo) AdmissionForSeq(ctx context.Context, sessionID, cid string, seq int64) (*AdmissionRow, error) {
	return oneVal(scanAdmission(r.pool.QueryRow(ctx,
		`SELECT `+admissionCols+` FROM waiting_room_admission WHERE session_id = $1 AND customer_id = $2 AND seq = $3`,
		sessionID, cid, seq)))
}

func oneVal[T any](v T, err error) (*T, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// Revoke is the PG half of the §7.7 revoke, in one transaction: waiting_room_revocation rows, revoked_at
// on the customers' live admissions (returned, for rv:{jti}), their OPEN flags -> REVOKED, and the optional audit row.
func (r *Repo) Revoke(ctx context.Context, sessionID string, customerIDs []string, reason, by string, audit *Audit) ([]RevokedAdmission, error) {
	if len(customerIDs) == 0 {
		return nil, nil
	}
	var out []RevokedAdmission
	err := r.Tx(ctx, func(c Querier) error {
		if _, err := c.Exec(ctx,
			`INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff)
         SELECT $1, cid, $3, $4 FROM unnest($2::uuid[]) AS cid
         ON CONFLICT (session_id, customer_id) DO NOTHING`,
			sessionID, customerIDs, reason, by); err != nil {
			return err
		}
		rows, err := c.Query(ctx,
			`UPDATE waiting_room_admission SET revoked_at = now()
         WHERE session_id = $1 AND customer_id = ANY($2::uuid[]) AND revoked_at IS NULL
           AND released_at IS NULL AND expires_at > now()
         RETURNING jti, customer_id, expires_at`,
			sessionID, customerIDs)
		if err != nil {
			return err
		}
		out, err = collect(rows, scanRevoked)
		if err != nil {
			return err
		}
		if _, err := c.Exec(ctx,
			`UPDATE waiting_room_flag SET status = 'REVOKED'
         WHERE session_id = $1 AND customer_id = ANY($2::uuid[]) AND status = 'OPEN'`,
			sessionID, customerIDs); err != nil {
			return err
		}
		if audit != nil {
			return r.Audit(ctx, by, audit.Action, sessionID, audit.Details, c)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func scanRevoked(row pgx.Row) (RevokedAdmission, error) {
	var x RevokedAdmission
	err := row.Scan(&x.JTI, &x.CustomerID, &x.ExpiresAt)
	x.ExpiresAt = utc(x.ExpiresAt)
	return x, err
}

func (r *Repo) RevokedCustomers(ctx context.Context, sessionID string) (map[string]struct{}, error) {
	rows, err := r.pool.Query(ctx, `SELECT customer_id FROM waiting_room_revocation WHERE session_id = $1`, sessionID)
	if err != nil {
		return nil, err
	}
	ids, err := collect(rows, func(row pgx.Row) (string, error) { var s string; return s, row.Scan(&s) })
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out, nil
}

func (r *Repo) IsRevoked(ctx context.Context, sessionID, cid string) (bool, error) {
	var one int
	err := r.pool.QueryRow(ctx, `SELECT 1 FROM waiting_room_revocation WHERE session_id = $1 AND customer_id = $2`, sessionID, cid).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// RevokedAdmissions lists revoked admissions still inside their lifetime (§9.1: rv:{jti} lives until expires_at).
func (r *Repo) RevokedAdmissions(ctx context.Context, sessionID string, now time.Time) ([]RevokedAdmission, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT jti, customer_id, expires_at FROM waiting_room_admission
       WHERE session_id = $1 AND revoked_at IS NOT NULL AND expires_at > $2`, sessionID, now)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanRevoked)
}

// MaxIssuedSeq is the highest seq any ticket or admission of the session holds (0 if none).
func (r *Repo) MaxIssuedSeq(ctx context.Context, sessionID string) (int64, error) {
	var m *int64
	err := r.pool.QueryRow(ctx,
		`SELECT GREATEST(
         (SELECT max(seq) FROM waiting_room_ticket WHERE session_id = $1),
         (SELECT max(seq) FROM waiting_room_admission WHERE session_id = $1)) AS m`, sessionID).Scan(&m)
	if err != nil || m == nil {
		return 0, err
	}
	return *m, nil
}

// ---- tickets

// AssignOpenSeqs is §6.2 step 4, PG half: seq + WAITING for one lot of the pre-queue, synchronous. Only
// seq, status and updated_at change; a non-PRE row the writer has made newer since (the customer left) is
// kept. Rows the 1 s writer has not flushed yet are inserted. Returns the customer ids it wrote.
func (r *Repo) AssignOpenSeqs(ctx context.Context, sessionID string, rows []SeqAssign, at time.Time) (map[string]struct{}, error) {
	if len(rows) == 0 {
		return map[string]struct{}{}, nil
	}
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b SeqAssign) int { return strings.Compare(a.CID, b.CID) }) // I5: one lock order
	cids := make([]string, len(rows))
	seqs := make([]int64, len(rows))
	for i, x := range rows {
		cids[i], seqs[i] = x.CID, x.Seq
	}
	res, err := r.pool.Query(ctx,
		`INSERT INTO waiting_room_ticket (session_id, customer_id, seq, status, joined_at, updated_at)
       SELECT $1::uuid, t.cid, t.seq, 'WAITING', $4, $4 FROM unnest($2::uuid[], $3::bigint[]) AS t(cid, seq)
       ON CONFLICT (session_id, customer_id) DO UPDATE SET
         seq = EXCLUDED.seq, status = 'WAITING',
         -- monotonic: a rerun on a lagging clock must not move the row's time back
         updated_at = GREATEST(waiting_room_ticket.updated_at, EXCLUDED.updated_at)
       WHERE waiting_room_ticket.status = 'PRE' OR waiting_room_ticket.updated_at <= EXCLUDED.updated_at
          -- a rerun on a lagging clock: the row is already ours, still report it so Redis gets assigned
          OR (waiting_room_ticket.status = 'WAITING' AND waiting_room_ticket.seq = EXCLUDED.seq)
       RETURNING customer_id`,
		sessionID, cids, seqs, at)
	if err != nil {
		return nil, err
	}
	ids, err := collect(res, func(row pgx.Row) (string, error) { var s string; return s, row.Scan(&s) })
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out, nil
}

// SeqsInRange lists tickets of the session holding a seq in [from, to] (opening resume: which block numbers are taken).
func (r *Repo) SeqsInRange(ctx context.Context, sessionID string, from, to int64) ([]SeqTicket, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT customer_id, seq FROM waiting_room_ticket WHERE session_id = $1 AND seq BETWEEN $2 AND $3`,
		sessionID, from, to)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (SeqTicket, error) { var x SeqTicket; return x, row.Scan(&x.CustomerID, &x.Seq) })
}

// RevertTickets undoes AssignOpenSeqs for customers the Redis half skipped: PG gets Redis's status and seq back.
func (r *Repo) RevertTickets(ctx context.Context, sessionID string, rows []TicketRevert, at time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b TicketRevert) int { return strings.Compare(a.CID, b.CID) }) // I5
	cids := make([]string, len(rows))
	sts := make([]string, len(rows))
	seqs := make([]*int64, len(rows))
	for i, x := range rows {
		cids[i], sts[i], seqs[i] = x.CID, x.Status, x.Seq
	}
	_, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_ticket t SET status = v.status, seq = v.seq, updated_at = GREATEST(t.updated_at, $5)
       FROM unnest($2::uuid[], $3::text[], $4::bigint[]) AS v(cid, status, seq)
       -- S2: a row the ticket writer flushed after this revert's snapshot is newer: leave it
       WHERE t.session_id = $1 AND t.customer_id = v.cid AND t.updated_at <= $5`,
		sessionID, cids, sts, seqs, at)
	return err
}

func (r *Repo) ActiveAdmissions(ctx context.Context, sessionID string, now time.Time) ([]AdmissionRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+admissionCols+` FROM waiting_room_admission
       WHERE session_id = $1 AND expires_at > $2 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY seq`, sessionID, now)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanAdmission)
}

// MaxCarried bounds CarriedOrders: far above any maxActive, it only keeps a runaway result from flooding
// the tick (the excess is simply not counted).
const MaxCarried = 100_000

// CarriedOrder is a buyer already in the checkout without an admission: an order PENDING_PAYMENT whose hold
// is still ACTIVE, without a live admission of the current session (taken while the room was off, or under an earlier session). ExpiresAtMs is the hold's expiry.
type CarriedOrder struct {
	OrderID     string
	ExpiresAtMs int64
}

// carriedEventSQL (WR_ORDER_EVENTS=outbox only): served by the existing partial indexes over in-flight rows only (orders_pending_expiry or
// hold_expiry_idx, i.e. the people in the checkout right now) plus the unique order_id / pkey lookups; it
// never reads paid or ended rows, so no index of its own is needed. An event queue E covers E's orders;
// main covers none (an event is gated only by its own queue). Past MaxCarried the rows whose hold lasts
// longest are kept (they would hold a place longest). commerce's hold / orders, read across the schemas
// (transitional, #26; Task 13 replaces it with waitingroom.carried_order).
var carriedEventSQL = fmt.Sprintf(`SELECT o.id::text, floor(extract(epoch FROM h.expires_at) * 1000)::bigint
     FROM commerce.hold h JOIN commerce.orders o ON o.id = h.order_id
     WHERE h.status = 'ACTIVE' AND h.expires_at > now()
       AND o.status = 'PENDING_PAYMENT'
       AND o.event_id = $1::uuid
       -- carried unless its jti is a LIVE admission of the CURRENT session (that buyer is already in the active set
       -- as a member under the jti; an older session's jti, or a released / expired / revoked one, is not)
       AND (coalesce(o.admission_jti, '') = '' OR NOT EXISTS (
         SELECT 1 FROM waiting_room_admission a
         WHERE a.jti::text = o.admission_jti AND a.session_id = $2::uuid
           AND a.released_at IS NULL AND a.revoked_at IS NULL AND a.expires_at > now()))
     ORDER BY h.expires_at DESC
     LIMIT %d`, MaxCarried)

// CarriedOrders are the carried buyers queue qid covers (spec 06 §6: they count against maxActive). main
// covers no event, so its carried set is always empty. Read from the waitingroom.carried_order projection
// (carriedProjSQL), or from commerce's tables under WithCommerceCarried (carriedEventSQL).
func (r *Repo) CarriedOrders(ctx context.Context, qid, sessionID string) ([]CarriedOrder, error) {
	switch {
	case qid == "" || qid == core.MainQid:
		return nil, nil
	case !core.ValidQid(qid):
		return nil, fmt.Errorf("carriedOrders: invalid qid %q", qid)
	}
	q := carriedProjSQL
	if r.carriedFromCommerce {
		q = carriedEventSQL
	}
	rows, err := r.pool.Query(ctx, q, qid, sessionID)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (CarriedOrder, error) {
		var x CarriedOrder
		return x, row.Scan(&x.OrderID, &x.ExpiresAtMs)
	})
}

// ActiveAdmissionHolds (S4): the controller's 5 s holdsUsed sync needs only these columns (never the JWT).
func (r *Repo) ActiveAdmissionHolds(ctx context.Context, sessionID string, now time.Time) ([]AdmissionHold, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT customer_id, jti, holds_used FROM waiting_room_admission
       WHERE session_id = $1 AND expires_at > $2 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY seq`, sessionID, now)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (AdmissionHold, error) {
		var x AdmissionHold
		return x, row.Scan(&x.CustomerID, &x.JTI, &x.HoldsUsed)
	})
}

// ActiveAdmissionFor returns the customer's live admission, if any (join branch 4 must not hand out a second one).
func (r *Repo) ActiveAdmissionFor(ctx context.Context, sessionID, cid string, now time.Time) (*AdmissionRow, error) {
	return oneVal(scanAdmission(r.pool.QueryRow(ctx,
		`SELECT `+admissionCols+` FROM waiting_room_admission
       WHERE session_id = $1 AND customer_id = $2 AND expires_at > $3 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY expires_at DESC LIMIT 1`, sessionID, cid, now)))
}

func (r *Repo) SyncHoldsUsed(ctx context.Context, rows []HoldsUsed) error {
	if len(rows) == 0 {
		return nil
	}
	jtis := make([]string, len(rows))
	hs := make([]int32, len(rows))
	for i, x := range rows {
		jtis[i], hs[i] = x.JTI, int32(x.HoldsUsed)
	}
	_, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_admission a SET holds_used = v.h
       FROM unnest($1::uuid[], $2::int[]) AS v(jti, h) WHERE a.jti = v.jti`, jtis, hs)
	return err
}

// ReleaseAdmission (POST /wr/v1/release, PG half, written before Redis): the buyer gave the admission back,
// so it is released (no longer holds a place) and revoked (the guard's PG list and recovery's rv:{jti} keep the
// token dead after a Redis loss). Only the jti: no waiting_room_revocation row, the customer may join again.
// Idempotent; false = no such admission of (session, customer).
func (r *Repo) ReleaseAdmission(ctx context.Context, sessionID, cid, jti string) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE waiting_room_admission
       SET released_at = COALESCE(released_at, now()), revoked_at = COALESCE(revoked_at, now())
     WHERE jti = $1 AND session_id = $2 AND customer_id = $3`, jti, sessionID, cid)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *Repo) MarkReleased(ctx context.Context, jti string) error {
	_, err := r.pool.Exec(ctx, `UPDATE waiting_room_admission SET released_at = now() WHERE jti = $1 AND released_at IS NULL`, jti)
	return err
}

// MarkReleasedAndAdvance (§7.6 order.paid), bulk and idempotent. ended (the order named the admission) are ended:
// released_at (no longer holds a place) and revoked_at (GO-API-106: the guard's PG list, recovery's rv:{jti} and
// the waitingroom.admission.revoked event keep the token dead; the buyer joins again to buy more). Only the jtis:
// no waiting_room_revocation row. released (the no-jti customer match) only get released_at: their token lives
// on. The consumer's outbox cursor (nil = unchanged) moves in the same transaction.
func (r *Repo) MarkReleasedAndAdvance(ctx context.Context, ended, released []string, consumer string, cursor *OutboxCursor) error {
	return r.Tx(ctx, func(c Querier) error {
		if len(ended) > 0 {
			if _, err := c.Exec(ctx,
				`UPDATE waiting_room_admission
           SET released_at = COALESCE(released_at, now()), revoked_at = COALESCE(revoked_at, now())
         WHERE jti = ANY($1::uuid[]) AND (released_at IS NULL OR revoked_at IS NULL)`, ended); err != nil {
				return err
			}
		}
		if len(released) > 0 {
			if _, err := c.Exec(ctx,
				`UPDATE waiting_room_admission SET released_at = now() WHERE jti = ANY($1::uuid[]) AND released_at IS NULL`, released); err != nil {
				return err
			}
		}
		if cursor == nil {
			return nil
		}
		_, err := c.Exec(ctx,
			`INSERT INTO waiting_room_outbox_cursor (consumer, last_id, last_created_at) VALUES ($1, $2, $3::timestamptz)
         ON CONFLICT (consumer) DO UPDATE SET last_id = EXCLUDED.last_id, last_created_at = EXCLUDED.last_created_at`,
			consumer, cursor.ID, cursor.CreatedAt)
		return err
	})
}

// PaidRelease is one live admission an order.paid ends; QueueID is its session's queue, TtlMs its remaining
// lifetime (the rv:{jti} ttl when e:{cid} no longer holds the jti).
type PaidRelease struct {
	Jti, CustomerID, QueueID string
	TtlMs                    int64
	// End: matched by the order's admissionJti, so the admission is ended (rv, USED_UP, revoked_at). false: the
	// no-jti customer match in main, which only frees the slot (it may be a fresh admission the buyer took after
	// the order was made, e.g. a carried order paid later).
	End bool
}

// paidReleasesSQL is PgOutboxSource's match for one order.paid (WR_ORDER_EVENTS=kafka): with a jti, that
// admission (in its own queue); without one, the customer's admissions in `main` only. Only admissions still
// unrevoked and unexpired in a non-ENDED session, redeemed before the payment was recorded (a redelivered event
// never frees an admission taken after it); the no-jti match also needs it unreleased, while a named jti is
// matched even when already released (a slot-only no-jti payment keeps its token alive: the named payment must
// still end it, GO-API-106).
const paidReleasesSQL = `SELECT a.jti::text, a.customer_id::text, s.queue_id,
       GREATEST(0, (extract(epoch FROM a.expires_at - now()) * 1000))::bigint, $2::uuid IS NOT NULL
     FROM waiting_room_admission a JOIN waiting_room_session s ON s.id = a.session_id
     WHERE a.customer_id = $1::uuid AND ($2::uuid IS NULL OR a.jti = $2::uuid)
       AND ($2::uuid IS NOT NULL OR s.queue_id = 'main')
       AND s.state <> 'ENDED' AND ($2::uuid IS NOT NULL OR a.released_at IS NULL) AND a.revoked_at IS NULL
       AND a.expires_at > now() AND a.redeemed_at <= $3`

// PaidReleases are the live admissions one order.paid frees (customerID and jti are uuids; jti "" = none;
// occurredAt is when commerce recorded the payment).
func (r *Repo) PaidReleases(ctx context.Context, customerID, jti string, occurredAt time.Time) ([]PaidRelease, error) {
	var j any
	if jti != "" {
		j = jti
	}
	rows, err := r.pool.Query(ctx, paidReleasesSQL, customerID, j, occurredAt)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (PaidRelease, error) {
		var x PaidRelease
		return x, row.Scan(&x.Jti, &x.CustomerID, &x.QueueID, &x.TtlMs, &x.End)
	})
}

// ApplyCarriedCreated / ApplyCarriedEnded on the repo's pool (the order consumer's sink).
func (r *Repo) ApplyCarriedCreated(ctx context.Context, c CarriedCreated) error {
	return ApplyCarriedCreated(ctx, r.pool, c)
}

func (r *Repo) ApplyCarriedEnded(ctx context.Context, orderID, eventID, status string) error {
	return ApplyCarriedEnded(ctx, r.pool, orderID, eventID, status)
}

func (r *Repo) OutboxCursor(ctx context.Context, consumer string) (*OutboxCursor, error) {
	var id *string
	var at *string
	err := r.pool.QueryRow(ctx,
		`SELECT last_id, last_created_at::text AS last_created_at FROM waiting_room_outbox_cursor WHERE consumer = $1`,
		consumer).Scan(&id, &at)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && id == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := OutboxCursor{ID: *id}
	if at != nil {
		c.CreatedAt = *at
	}
	return &c, nil
}

// ---- serving log

func (r *Repo) AppendServingLog(ctx context.Context, x ServingLogRow) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO waiting_room_serving_log (session_id, active_clock_ms, serving, issued, at)
       VALUES ($1,$2,$3,$4, now()) ON CONFLICT (session_id, active_clock_ms) DO NOTHING`,
		x.SessionID, x.ActiveClockMs, x.Serving, x.Issued)
	return err
}

func (r *Repo) ServingLog(ctx context.Context, sessionID string, sinceClockMs int64) ([]ServingPoint, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT active_clock_ms, serving FROM waiting_room_serving_log
       WHERE session_id = $1 AND active_clock_ms > $2 ORDER BY active_clock_ms`, sessionID, sinceClockMs)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (ServingPoint, error) {
		var x ServingPoint
		return x, row.Scan(&x.ActiveClockMs, &x.Serving)
	})
}

func (r *Repo) LatestServing(ctx context.Context, sessionID string) (*LatestServing, error) {
	var x LatestServing
	err := r.pool.QueryRow(ctx,
		`SELECT active_clock_ms, serving, issued FROM waiting_room_serving_log
       WHERE session_id = $1 ORDER BY active_clock_ms DESC LIMIT 1`, sessionID).Scan(&x.ActiveClockMs, &x.Serving, &x.Issued)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &x, nil
}

// ---- tickets (read / restore / write)

func (r *Repo) Ticket(ctx context.Context, sessionID, cid string) (*TicketRow, error) {
	return oneVal(scanTicket(r.pool.QueryRow(ctx,
		`SELECT `+ticketCols+` FROM waiting_room_ticket WHERE session_id = $1 AND customer_id = $2`, sessionID, cid)))
}

// TicketsForRestore streams the session's tickets keyset-paginated by customer_id, 5,000 rows per batch.
// Break out of the loop to stop early.
func (r *Repo) TicketsForRestore(ctx context.Context, sessionID string) iter.Seq2[[]TicketRow, error] {
	return func(yield func([]TicketRow, error) bool) {
		var after *string
		for {
			rows, err := r.pool.Query(ctx,
				`SELECT `+ticketCols+` FROM waiting_room_ticket
         WHERE session_id = $1 AND ($2::uuid IS NULL OR customer_id > $2::uuid)
         ORDER BY customer_id LIMIT $3`, sessionID, after, restoreBatch)
			var batch []TicketRow
			if err == nil {
				batch, err = collect(rows, scanTicket)
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if len(batch) == 0 {
				return
			}
			if !yield(batch, nil) || len(batch) < restoreBatch {
				return
			}
			last := batch[len(batch)-1].CustomerID
			after = &last
		}
	}
}

// UpsertTicketsSync is idempotent; an older updated_at never overwrites a newer row, and a numbered row is
// never turned back into PRE (a late PRE snapshot from the writer must not undo the opening's seq). Other
// seq -> null updates (e.g. ABANDONED after a crash between the opening's PG and Redis writes) apply.
// A row without client_ip / device_hash (the controller's Redis→PG reconcile) keeps the stored ones.
// An identical row (same stamp and content, as the reconcile re-sends what the writer wrote) is not
// rewritten (I4). Rows are written in customer_id order, so concurrent upserts of overlapping rows (two
// writers, writer and reconcile) lock in one order and never deadlock (I5).
func (r *Repo) UpsertTicketsSync(ctx context.Context, sessionID string, rows []TicketRow) error {
	if len(rows) == 0 {
		return nil
	}
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b TicketRow) int { return strings.Compare(a.CustomerID, b.CustomerID) })
	n := len(rows)
	cids, status := make([]string, n), make([]string, n)
	seqs, firsts := make([]*int64, n), make([]*int64, n)
	joined, updated := make([]time.Time, n), make([]time.Time, n)
	ips, devs := make([]*string, n), make([]*string, n)
	for i, x := range rows {
		cids[i], status[i], seqs[i], firsts[i] = x.CustomerID, string(x.Status), x.Seq, x.FirstTryAtClock
		joined[i], updated[i], ips[i], devs[i] = x.JoinedAt, x.UpdatedAt, x.ClientIP, x.DeviceHash
	}
	_, err := r.pool.Exec(ctx,
		`INSERT INTO waiting_room_ticket
         (session_id, customer_id, seq, status, first_try_at_clock, joined_at, updated_at, client_ip, device_hash)
       SELECT $1::uuid, t.* FROM unnest(
         $2::uuid[], $3::bigint[], $4::text[], $5::bigint[], $6::timestamptz[], $7::timestamptz[], $8::inet[], $9::text[]
       ) AS t(customer_id, seq, status, first_try_at_clock, joined_at, updated_at, client_ip, device_hash)
       ON CONFLICT (session_id, customer_id) DO UPDATE SET
         seq = EXCLUDED.seq, status = EXCLUDED.status, first_try_at_clock = EXCLUDED.first_try_at_clock,
         updated_at = EXCLUDED.updated_at,
         client_ip = COALESCE(EXCLUDED.client_ip, waiting_room_ticket.client_ip),
         device_hash = COALESCE(EXCLUDED.device_hash, waiting_room_ticket.device_hash)
       WHERE waiting_room_ticket.updated_at <= EXCLUDED.updated_at
         AND NOT (EXCLUDED.status = 'PRE' AND waiting_room_ticket.seq IS NOT NULL)
         AND (waiting_room_ticket.updated_at < EXCLUDED.updated_at
           OR (waiting_room_ticket.seq, waiting_room_ticket.status, waiting_room_ticket.first_try_at_clock)
              IS DISTINCT FROM (EXCLUDED.seq, EXCLUDED.status, EXCLUDED.first_try_at_clock)
           OR (EXCLUDED.client_ip IS NOT NULL AND waiting_room_ticket.client_ip IS DISTINCT FROM EXCLUDED.client_ip)
           OR (EXCLUDED.device_hash IS NOT NULL AND waiting_room_ticket.device_hash IS DISTINCT FROM EXCLUDED.device_hash))`,
		sessionID, cids, seqs, status, firsts, joined, updated, ips, devs)
	return err
}

// ---- open batches

// OpenBatch returns the latest batch of the session (highest batch_no), or nil.
func (r *Repo) OpenBatch(ctx context.Context, sessionID string) (*OpenBatchRow, error) {
	return oneVal(scanBatch(r.pool.QueryRow(ctx,
		`SELECT `+batchCols+` FROM waiting_room_open_batch WHERE session_id = $1 ORDER BY batch_no DESC LIMIT 1`, sessionID)))
}

// ReserveOpenBatch: first reservation wins; always returns the stored row.
func (r *Repo) ReserveOpenBatch(ctx context.Context, b OpenBatchRow) (OpenBatchRow, error) {
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO waiting_room_open_batch (session_id, batch_no, base_seq, size, seed, status)
       VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (session_id, batch_no) DO NOTHING`,
		b.SessionID, b.BatchNo, b.BaseSeq, b.Size, b.Seed, b.Status); err != nil {
		return OpenBatchRow{}, err
	}
	return scanBatch(r.pool.QueryRow(ctx,
		`SELECT `+batchCols+` FROM waiting_room_open_batch WHERE session_id = $1 AND batch_no = $2`, b.SessionID, b.BatchNo))
}

func (r *Repo) MarkOpenBatchAssigned(ctx context.Context, sessionID string, batchNo int) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE waiting_room_open_batch SET status = 'ASSIGNED' WHERE session_id = $1 AND batch_no = $2`, sessionID, batchNo)
	return err
}

// ---- audit

// Audit inserts an audit_log row; c: a caller's transaction (nil = the pool). details is JSON-encoded.
func (r *Repo) Audit(ctx context.Context, actor, action, target string, details any, c Querier) error {
	b, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("audit details: %w", err)
	}
	_, err = r.q(c).Exec(ctx,
		`INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1,$2,$3,$4,$5)`,
		uuid.NewString(), actor, action, target, string(b))
	return err
}
