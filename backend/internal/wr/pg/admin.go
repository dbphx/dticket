package pg

// The PG half of the admin API (internal/wr/admin). The SQL lives here so every waiting-room query stays in this package.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/identity"
)

// FlagRow is waiting_room_flag (types.ts FlagRow).
type FlagRow struct {
	ID         string
	SessionID  string
	CustomerID string
	Rule       string
	Score      int
	Details    json.RawMessage
	Status     string // "OPEN" | "REVOKED" | "DISMISSED"
	CreatedAt  time.Time
}

// ScoredFlag is a flag with its customer's total score over the session.
type ScoredFlag struct {
	FlagRow
	CustomerScore int64
}

// FlagFilter: nil = any.
type FlagFilter struct {
	Rule   *string
	Status *string
}

// AdminTransition is the §4.2 admin state CAS's UPDATE (admin.service.ts action).
type AdminTransition struct {
	ID string
	To string
	// PullPrequeue / PullOpens: prequeue_at / opens_at := LEAST(current, At) (open-prequeue / open).
	PullPrequeue bool
	PullOpens    bool
	// HardPause nil = unchanged; false also stamps hard_pause_cleared_at = At.
	HardPause *bool
	At        time.Time
}

// AuditEvent is one audit_log row the report lists.
type AuditEvent struct {
	Action    string
	Actor     string
	CreatedAt time.Time
	Details   json.RawMessage
}

// ReportRows is everything report (§11.3) reads from PG.
type ReportRows struct {
	JoinsTotal, JoinsPre, JoinsPost int
	Called                          int64
	Redeems, Orders                 int
	// WaitP is percentile_cont [p50, p95, p99] in seconds; nil = no admissions (NULL).
	WaitP                                               []*float64
	FlagsTotal, FlagsOpen, FlagsRevoked, FlagsDismissed int
	Revocations                                         int
	Events                                              []AuditEvent
	// Seeds are the open batches' seeds in hex, by batch_no.
	Seeds []string
}

// sessionPatchColumns are the columns PatchSession may set (admin.service.ts PATCH_COLUMNS values).
var sessionPatchColumns = map[string]bool{
	"rate": true, "hold_rate": true, "hold_budget": true, "max_active": true, "burst": true,
	"message_vi": true, "message_en": true, "auto_brake": true, "closes_at": true,
	"turnstile_mode": true, "opens_at": true, "prequeue_at": true, "admission_ttl_s": true,
}

// ColumnValue is one `column = value` of PatchSession.
type ColumnValue struct {
	Column string
	Value  any
}

// SessionFilter narrows ListSessionsFiltered; nil EventID = every queue.
// SessionFilter: nil fields match every session.
type SessionFilter struct{ EventID, QueueID *string }

// ListSessionsFiltered lists sessions across all queues, newest first.
func (r *Repo) ListSessionsFiltered(ctx context.Context, f SessionFilter, limit int) ([]*SessionRow, error) {
	var ev, qid any
	if f.EventID != nil {
		ev = *f.EventID
	}
	if f.QueueID != nil {
		qid = *f.QueueID
	}
	rows, err := r.pool.Query(ctx,
		`SELECT `+sessionCols+` FROM waiting_room_session WHERE ($1::uuid IS NULL OR event_id = $1::uuid)
       AND ($3::text IS NULL OR queue_id = $3::text)
       ORDER BY created_at DESC, epoch DESC LIMIT $2`, ev, limit, qid)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanSession)
}

// LockSession is SELECT … FOR UPDATE inside c's transaction; nil when there is no such session.
func (r *Repo) LockSession(ctx context.Context, c Querier, id string) (*SessionRow, error) {
	return one(r.q(c).QueryRow(ctx, `SELECT `+sessionCols+` FROM waiting_room_session WHERE id = $1 FOR UPDATE`, id), scanSession)
}

// PatchSession sets the given columns (in order) and bumps updated_at (= cfg version). Only the admin
// PATCH columns are allowed.
func (r *Repo) PatchSession(ctx context.Context, c Querier, id string, set []ColumnValue) (*SessionRow, error) {
	if len(set) == 0 {
		return nil, errors.New("PatchSession: nothing to set")
	}
	sets := make([]string, len(set))
	args := make([]any, 0, len(set)+1)
	args = append(args, id)
	for i, cv := range set {
		if !sessionPatchColumns[cv.Column] {
			return nil, fmt.Errorf("PatchSession: column %q not patchable", cv.Column)
		}
		sets[i] = fmt.Sprintf("%s = $%d", cv.Column, i+2)
		args = append(args, cv.Value)
	}
	return scanSession(r.q(c).QueryRow(ctx,
		`UPDATE waiting_room_session SET `+strings.Join(sets, ", ")+`, updated_at = clock_timestamp() WHERE id = $1 RETURNING `+sessionCols,
		args...))
}

// ApplyAdminTransition writes an admin action's state change (the caller holds the row lock).
func (r *Repo) ApplyAdminTransition(ctx context.Context, c Querier, t AdminTransition) (*SessionRow, error) {
	return scanSession(r.q(c).QueryRow(ctx,
		`UPDATE waiting_room_session SET state = $2,
           prequeue_at = CASE WHEN $3::boolean THEN LEAST(prequeue_at, $6::timestamptz) ELSE prequeue_at END,
           opens_at = CASE WHEN $4::boolean THEN LEAST(opens_at, $6::timestamptz) ELSE opens_at END,
           hard_pause = COALESCE($5::boolean, hard_pause),
           hard_pause_cleared_at = CASE WHEN $5::boolean = false THEN $6::timestamptz ELSE hard_pause_cleared_at END,
           updated_at = clock_timestamp()
         WHERE id = $1 RETURNING `+sessionCols,
		t.ID, t.To, t.PullPrequeue, t.PullOpens, t.HardPause, t.At))
}

// ---- flags

const flagCols = `f.id, f.session_id, f.customer_id, f.rule, f.score, f.details, f.status, f.created_at`

// Flags lists a session's flags; customers whose total score is ≥ priorityScore come first (§8.2).
func (r *Repo) Flags(ctx context.Context, sessionID string, f FlagFilter, priorityScore int) ([]ScoredFlag, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+flagCols+`, sum(f.score) OVER (PARTITION BY f.customer_id) AS customer_score
       FROM waiting_room_flag f
       WHERE f.session_id = $1 AND ($2::text IS NULL OR f.rule = $2) AND ($3::text IS NULL OR f.status = $3)
       ORDER BY (sum(f.score) OVER (PARTITION BY f.customer_id) >= $4) DESC, customer_score DESC, f.created_at, f.id
       LIMIT 1000`,
		sessionID, f.Rule, f.Status, priorityScore)
	if err != nil {
		return nil, err
	}
	return collect(rows, func(row pgx.Row) (ScoredFlag, error) {
		var x ScoredFlag
		err := row.Scan(&x.ID, &x.SessionID, &x.CustomerID, &x.Rule, &x.Score, &x.Details, &x.Status, &x.CreatedAt, &x.CustomerScore)
		x.CreatedAt = utc(x.CreatedAt)
		return x, err
	})
}

// OpenFlagCount is the number of OPEN flags of a session.
func (r *Repo) OpenFlagCount(ctx context.Context, sessionID string) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT count(*)::int AS n FROM waiting_room_flag WHERE session_id = $1 AND status = 'OPEN'`, sessionID).Scan(&n)
	return n, err
}

// LockFlag returns the flag's status, locking the row in c's transaction; nil when the session has no
// such flag.
func (r *Repo) LockFlag(ctx context.Context, c Querier, flagID, sessionID string) (*string, error) {
	var s string
	err := r.q(c).QueryRow(ctx,
		`SELECT status FROM waiting_room_flag WHERE id = $1 AND session_id = $2 FOR UPDATE`, flagID, sessionID).Scan(&s)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// DismissFlag sets the flag DISMISSED.
func (r *Repo) DismissFlag(ctx context.Context, c Querier, flagID string) error {
	_, err := r.q(c).Exec(ctx, `UPDATE waiting_room_flag SET status = 'DISMISSED' WHERE id = $1`, flagID)
	return err
}

// ---- report

// Report runs the §11.3 report queries concurrently (TS Promise.all); events lists the audit actions to
// include.
func (r *Repo) Report(ctx context.Context, sessionID string, events []string) (*ReportRows, error) {
	var out ReportRows
	qs := []func() error{
		func() error {
			return r.pool.QueryRow(ctx, `SELECT count(*)::int AS total,
                count(*) FILTER (WHERE t.joined_at < s.opens_at)::int AS pre,
                count(*) FILTER (WHERE t.joined_at >= s.opens_at)::int AS post
         FROM waiting_room_ticket t JOIN waiting_room_session s ON s.id = t.session_id WHERE t.session_id = $1`,
				sessionID).Scan(&out.JoinsTotal, &out.JoinsPre, &out.JoinsPost)
		},
		func() error {
			return r.pool.QueryRow(ctx,
				`SELECT COALESCE(max(serving), 0)::bigint AS called FROM waiting_room_serving_log WHERE session_id = $1`,
				sessionID).Scan(&out.Called)
		},
		func() error {
			return r.pool.QueryRow(ctx, `SELECT count(*)::int AS redeems, count(*) FILTER (WHERE released_at IS NOT NULL)::int AS orders
         FROM waiting_room_admission WHERE session_id = $1`, sessionID).Scan(&out.Redeems, &out.Orders)
		},
		func() error {
			return r.pool.QueryRow(ctx, `SELECT percentile_cont(ARRAY[0.5, 0.95, 0.99]) WITHIN GROUP (ORDER BY extract(epoch FROM a.redeemed_at - t.joined_at)) AS p
         FROM waiting_room_admission a
         JOIN waiting_room_ticket t ON t.session_id = a.session_id AND t.customer_id = a.customer_id
         WHERE a.session_id = $1`, sessionID).Scan(&out.WaitP)
		},
		func() error {
			return r.pool.QueryRow(ctx, `SELECT count(*)::int AS total, count(*) FILTER (WHERE status = 'OPEN')::int AS open,
                count(*) FILTER (WHERE status = 'REVOKED')::int AS revoked,
                count(*) FILTER (WHERE status = 'DISMISSED')::int AS dismissed
         FROM waiting_room_flag WHERE session_id = $1`, sessionID).Scan(&out.FlagsTotal, &out.FlagsOpen, &out.FlagsRevoked, &out.FlagsDismissed)
		},
		func() error {
			return r.pool.QueryRow(ctx, `SELECT count(*)::int AS n FROM waiting_room_revocation WHERE session_id = $1`,
				sessionID).Scan(&out.Revocations)
		},
		func() error {
			rows, err := r.pool.Query(ctx, `SELECT action, actor, created_at, details FROM audit_log WHERE target = $1 AND action = ANY($2)
         ORDER BY created_at, id`, sessionID, events)
			if err != nil {
				return err
			}
			out.Events, err = collect(rows, func(row pgx.Row) (AuditEvent, error) {
				var e AuditEvent
				err := row.Scan(&e.Action, &e.Actor, &e.CreatedAt, &e.Details)
				e.CreatedAt = utc(e.CreatedAt)
				return e, err
			})
			return err
		},
		func() error {
			rows, err := r.pool.Query(ctx,
				`SELECT encode(seed, 'hex') AS seed FROM waiting_room_open_batch WHERE session_id = $1 ORDER BY batch_no`, sessionID)
			if err != nil {
				return err
			}
			out.Seeds, err = collect(rows, func(row pgx.Row) (string, error) { var s string; return s, row.Scan(&s) })
			return err
		},
	}
	errs := make([]error, len(qs))
	var wg sync.WaitGroup
	for i, q := range qs {
		wg.Go(func() { errs[i] = q() })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &out, nil
}

// emitCustomerState writes the customer's new state (identity.customer.state, version + 1) in the block /
// unblock transaction, after its row lock: commerce's customer projection learns the status from it. The
// block and unblock writes are identity's (they move behind CustomerAdminService in Task 8); until then they
// run here and use identity's emitter, so every customer write emits exactly one state event.
func emitCustomerState(ctx context.Context, c Querier, customerID string) error {
	tx, ok := c.(pgx.Tx)
	if !ok {
		return errors.New("wrpg: a customer block / unblock must run in a transaction (Repo.Tx)")
	}
	_, err := identity.EmitState(ctx, tx, customerID)
	return err
}

// LockCustomer locks a customer account (customer.status = 'locked', which identity mints into the access
// token as blocked=true and refuses at OTP login) and revokes its live identity sessions (no refresh).
// active and deletion_pending customers can be locked; a deleted one cannot (found = false). prev is the
// status before (the one an unblock restores; 'locked' when already locked). Idempotent.
func (r *Repo) LockCustomer(ctx context.Context, c Querier, customerID string) (prev string, found bool, err error) {
	err = c.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1 FOR UPDATE`, customerID).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil || prev == "deleted" {
		return "", false, err
	}
	if _, err = c.Exec(ctx, `UPDATE customer SET status = 'locked', updated_at = now() WHERE id = $1`, customerID); err != nil {
		return "", false, err
	}
	if err = emitCustomerState(ctx, c, customerID); err != nil {
		return "", false, err
	}
	_, err = c.Exec(ctx, `UPDATE session SET revoked_at = now(), revoke_reason = 'admin', updated_at = now()
       WHERE subject_type = 'customer' AND subject_id = $1 AND revoked_at IS NULL`, customerID)
	return prev, err == nil, err
}

// UnlockCustomer reverses LockCustomer: a locked customer gets back the status it had before its first
// block (the latest CUSTOMER_BLOCK audit with a non-locked previousStatus; 'active' when none). Revoked
// sessions stay revoked (the customer logs in again). found = false: no such customer, or deleted.
func (r *Repo) UnlockCustomer(ctx context.Context, c Querier, customerID string) (status string, found bool, err error) {
	err = c.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1 FOR UPDATE`, customerID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil || status == "deleted" {
		return "", false, err
	}
	if status != "locked" {
		return status, true, nil
	}
	restore := "active"
	err = c.QueryRow(ctx, `SELECT details->>'previousStatus' FROM audit_log
       WHERE action = 'CUSTOMER_BLOCK' AND target = $1 AND details->>'previousStatus' IN ('active', 'deletion_pending')
       ORDER BY created_at DESC LIMIT 1`, customerID).Scan(&restore)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	if _, err = c.Exec(ctx, `UPDATE customer SET status = $2, updated_at = now() WHERE id = $1`, customerID, restore); err != nil {
		return "", false, err
	}
	if err = emitCustomerState(ctx, c, customerID); err != nil {
		return "", false, err
	}
	return restore, true, nil
}

// ---- event gate (the staff switch of an event's waiting room)

// GateEvent is what the gate switch reads of an event.
type GateEvent struct {
	Status string
	// FirstSaleStart is the earliest sale_starts_at of the event's non-cancelled shows' ticket types (nil: none).
	FirstSaleStart *time.Time
	// Now is the database clock: prequeue_at = Now is live for ResolveQueue's `prequeue_at <= now()` at once.
	Now time.Time
}

// GateEventRow reads the event under a share lock (a concurrent cancel, which holds the row FOR UPDATE, is
// waited for, and a cancel after it ends the session this transaction creates). nil: no such event.
func (r *Repo) GateEventRow(ctx context.Context, c Querier, eventID string) (*GateEvent, error) {
	var g GateEvent
	err := r.q(c).QueryRow(ctx, `SELECT e.status::text, now(),
		(SELECT min(tt.sale_starts_at) FROM ticket_type tt JOIN show s ON s.id = tt.show_id
		  WHERE s.event_id = e.id AND s.status <> 'CANCELLED')
		FROM event e WHERE e.id = $1 FOR SHARE OF e`, eventID).Scan(&g.Status, &g.Now, &g.FirstSaleStart)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g.Now = g.Now.UTC()
	if g.FirstSaleStart != nil {
		t := g.FirstSaleStart.UTC()
		g.FirstSaleStart = &t
	}
	return &g, nil
}

// LiveEventSession is the event queue's non-ENDED session (at most one: wrs_one_live), nil when none.
// lock: SELECT … FOR UPDATE (inside c's transaction).
func (r *Repo) LiveEventSession(ctx context.Context, c Querier, eventID string, lock bool) (*SessionRow, error) {
	q := `SELECT ` + sessionCols + ` FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED'`
	if lock {
		q += ` FOR UPDATE`
	}
	return one(r.q(c).QueryRow(ctx, q, eventID), scanSession)
}

// EndEventSessions ends every non-ENDED session of the event's queue in c's transaction (the event became
// CANCELLED / ENDED) and returns their ids. It is the same PG write as the admin end action: the controller
// applies it to Redis on its next tick (endIfPgEnded).
func EndEventSessions(ctx context.Context, c Querier, eventID string) ([]string, error) {
	rows, err := c.Query(ctx, `UPDATE waiting_room_session SET state = 'ENDED', updated_at = clock_timestamp()
		WHERE queue_id = $1 AND state <> 'ENDED' RETURNING id::text`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
