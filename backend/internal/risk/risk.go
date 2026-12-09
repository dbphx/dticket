package risk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// Async evaluation (07 §8.1): the rules run after the order (or payment) committed, in a goroutine on a
// context detached from the request (context.WithoutCancel) and bounded by evalTimeout, on their own small
// pool (EvalPool, RISK_PG_MAX_CONNS: never the workers' pool, so hold expiry and payment queries are not
// slowed by an on-sale burst). At most MaxInFlight (= that pool's size) evaluations run at once; past that one
// is dropped (EvalDropped, WARN): a flag is a hint for staff, never worth slowing or failing a buyer's request. A failed evaluation is logged and counted (EvalFailed). Not the
// job queue: a job row would be written in the hot transaction (07 §3.1 keeps it minimal) and a lost hint
// after a crash is acceptable.
var (
	EvalDropped atomic.Int64
	EvalFailed  atomic.Int64
)

const (
	defaultMaxInFlight = 2
	evalTimeout        = 5 * time.Second
)

var (
	ErrNotFound = errors.New("risk flag not found")
	ErrNotOpen  = errors.New("risk flag is not open")
	// ErrCustomerGone: the flag's customer was deleted; it cannot be blocked.
	ErrCustomerGone = errors.New("customer not found")
	// ErrIdentityUnavailable: identity's CustomerAdminService could not block the customer (down, slow, or
	// not configured); nothing changed, the staff member retries.
	ErrIdentityUnavailable = errors.New("identity unavailable")
)

// CustomerBlocker is identity's block (CustomerAdminService.BlockCustomer): the customer status, its
// sessions, the state event, identity's audit and the blocklist marker are identity's writes. A deleted or
// unknown customer is ErrCustomerGone.
type CustomerBlocker interface {
	Block(ctx context.Context, customerID, reason, staffID string) (prev string, err error)
}

// BlockTimeout is the deadline of the block call (plan "gRPC rules": admin writes 6 s, never retried).
const BlockTimeout = 6 * time.Second

// GRPCBlocker is CustomerBlocker over identity's gRPC (caller commerce).
type GRPCBlocker struct {
	Client identityv1.CustomerAdminServiceClient
}

func (g GRPCBlocker) Block(ctx context.Context, cid, reason, staffID string) (string, error) {
	ctx, cancel := context.WithTimeout(grpcx.WithActor(ctx, staffID), BlockTimeout)
	defer cancel()
	res, err := g.Client.BlockCustomer(ctx, &identityv1.BlockCustomerRequest{CustomerId: cid, Reason: reason,
		Actor: &commonv1.Actor{StaffId: staffID}})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return "", ErrCustomerGone
		}
		return "", fmt.Errorf("%w: %w", ErrIdentityUnavailable, err)
	}
	return res.GetPreviousStatus(), nil
}

// Flag statuses.
const (
	StatusOpen      = "OPEN"
	StatusDismissed = "DISMISSED"
	StatusActioned  = "ACTIONED"
)

type Options struct {
	// Pool serves the hot-path score read and the backoffice (the api's request pool).
	Pool *pgxpool.Pool
	// EvalPool runs the background evaluations and flag writes (its own pool in cmd/api, RISK_PG_MAX_CONNS:
	// a burst of evaluations never takes a request's or a worker's connection, 07 §2; nil = Pool).
	EvalPool *pgxpool.Pool
	// Redis is the api's identity-tuned client (rate limits beside the risk reads).
	Redis redis.Cmdable
	// Customers blocks a flag's customer through identity (nil: Action answers ErrIdentityUnavailable).
	Customers CustomerBlocker
	Log       *slog.Logger
	// BlockScore: RISK_BLOCK_SCORE (≤ 0: DefaultBlockScore).
	BlockScore int
	// MaxInFlight caps concurrent evaluations (set it to EvalPool's size; ≤ 0: 2).
	MaxInFlight int
}

// Service writes and reads risk flags.
type Service struct {
	pool       *pgxpool.Pool
	evalPool   *pgxpool.Pool
	rdb        redis.Cmdable
	log        *slog.Logger
	blockScore int
	sem        chan struct{}
	wg         sync.WaitGroup
	customers  CustomerBlocker
	// recordTx counts Record transactions (one per hit): tests check the fan-out write bound with it.
	recordTx atomic.Int64
}

func NewService(o Options) *Service {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.BlockScore <= 0 {
		o.BlockScore = DefaultBlockScore
	}
	if o.MaxInFlight <= 0 {
		o.MaxInFlight = defaultMaxInFlight
	}
	if o.EvalPool == nil {
		o.EvalPool = o.Pool
	}
	return &Service{pool: o.Pool, evalPool: o.EvalPool, rdb: o.Redis, log: o.Log, blockScore: o.BlockScore,
		sem: make(chan struct{}, o.MaxInFlight), customers: o.Customers}
}

// BlockScore is the (customer, show) score at which new holds are refused.
func (s *Service) BlockScore() int { return s.blockScore }

// Score is the sum of the OPEN flags of (customer, show) in the last ScoreWindow: one index range scan of
// risk_flag_score, the only read the checkout adds before the guard.
func (s *Service) Score(ctx context.Context, customerID, showID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT coalesce(sum(score), 0)::int FROM risk_flag
      WHERE customer_id = $1 AND show_id = $2 AND status = 'OPEN' AND created_at > now() - $3::interval`,
		customerID, showID, fmt.Sprintf("%d seconds", int(ScoreWindow.Seconds()))).Scan(&n)
	return n, err
}

// Blocked: Score reached BlockScore.
func (s *Service) Blocked(ctx context.Context, customerID, showID string) (bool, int, error) {
	n, err := s.Score(ctx, customerID, showID)
	if err != nil {
		return false, 0, err
	}
	return Blocked(n, s.blockScore), n, nil
}

// Record writes the hits as OPEN flags of (customer, show). A rule already OPEN for the pair within
// ScoreWindow is not written again (repeats do not stack the score: one rule counts once). Each hit is
// checked and written in one transaction under pg_advisory_xact_lock(hashtext(customer|show|rule)), so
// concurrent evaluations of the same rule cannot both insert. It returns the number of flags written.
func (s *Service) Record(ctx context.Context, customerID, showID string, orderID *string, hits []Hit) (int, error) {
	n := 0
	for _, h := range hits {
		details, err := json.Marshal(h.Details)
		if err != nil {
			return n, err
		}
		var written bool
		s.recordTx.Add(1)
		err = pgx.BeginFunc(ctx, s.evalPool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`,
				"risk:"+customerID+"|"+showID+"|"+string(h.Rule)); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `INSERT INTO risk_flag (customer_id, show_id, order_id, rule, score, details)
              SELECT $1, $2, $3, $4, $5, $6
               WHERE NOT EXISTS (SELECT 1 FROM risk_flag WHERE customer_id = $1 AND show_id = $2 AND status = 'OPEN'
                                   AND created_at > now() - $7::interval AND rule = $4)
                 -- an unknown show is skipped (no FK to catalog's show since Task 12: commerce's projection of it)
                 AND EXISTS (SELECT 1 FROM sale_show WHERE id = $2::uuid)`,
				customerID, showID, orderID, string(h.Rule), h.Score, details, fmt.Sprintf("%d seconds", int(ScoreWindow.Seconds())))
			written = err == nil && tag.RowsAffected() == 1
			return err
		})
		if pgerr.Code(err) == "23503" { // an unknown order (e.g. a bogus orderId); an unknown show writes nothing
			continue
		}
		if err != nil {
			return n, err
		}
		if written {
			n++
			s.log.Info("risk flag", "rule", h.Rule, "score", h.Score, "customerId", customerID, "showId", showID)
			// the flag as a limit record of the audit log. Not ctx: an evaluation flags other customers of a
			// fan-out too, and they must not get the IP and request of the one whose order started it.
			rec := auditlog.Record{Kind: auditlog.KindLimit, Rule: "risk.flag." + string(h.Rule), Status: "FLAGGED",
				CustomerID: customerID, ShowID: showID, Attrs: map[string]string{"score": strconv.Itoa(h.Score)}}
			if orderID != nil {
				rec.OrderID = *orderID
			}
			auditlog.Emit(context.Background(), rec)
		}
	}
	return n, nil
}

// fanoutMember is one customer counted by a fan-out rule, with the order that put them there.
type fanoutMember struct {
	CustomerID, OrderID string
}

// FanoutWriteCap bounds the flags one evaluation writes for a fan-out that fired: the members still without
// an OPEN flag of the rule are flagged newest first, at most this many; the next evaluation of the group
// continues with the rest. Keeps one evaluation within its timeout on the small risk pool.
const FanoutWriteCap = 50

// recordFanout flags the members of a fan-out that fired (not only the customer who crossed the threshold:
// the earlier accounts of a farm are as suspicious as the last one). members are the unflagged ones
// (≤ FanoutWriteCap, see unflaggedMembers); Record still dedupes.
func (s *Service) recordFanout(ctx context.Context, showID string, members []fanoutMember, h Hit) error {
	for _, m := range members {
		oid := m.OrderID
		if _, err := s.Record(ctx, m.CustomerID, showID, &oid, []Hit{h}); err != nil {
			return err
		}
	}
	return nil
}

func collectMembers(rows pgx.Rows, err error) ([]fanoutMember, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fanoutMember, error) {
		var m fanoutMember
		err := r.Scan(&m.CustomerID, &m.OrderID)
		return m, err
	})
}

// unflaggedMembers: the distinct customers of a checkout fan-out group (show, cond on ip / device_hash, window
// (from, to]) that have no OPEN flag of rule for the show within ScoreWindow, newest order first, at most
// FanoutWriteCap; each with their latest order in the window.
func (s *Service) unflaggedMembers(ctx context.Context, rule Rule, showID, cond, key string, from, to time.Time) ([]fanoutMember, error) {
	return collectMembers(s.evalPool.Query(ctx, `SELECT customer_id, order_id FROM (
        SELECT DISTINCT ON (e.customer_id) e.customer_id::text, e.order_id::text, e.created_at FROM risk_checkout_event e
         WHERE e.show_id = $1 AND e.`+cond+` AND e.created_at > $4 AND e.created_at <= $5
           AND NOT EXISTS (SELECT 1 FROM risk_flag f WHERE f.customer_id = e.customer_id AND f.show_id = $1 AND f.rule = $2
                             AND f.status = 'OPEN' AND f.created_at > now() - $6::interval)
         ORDER BY e.customer_id, e.created_at DESC) m
      ORDER BY created_at DESC LIMIT $7`,
		showID, string(rule), key, from, to, fmt.Sprintf("%d seconds", int(ScoreWindow.Seconds())), FanoutWriteCap))
}

// CleanupCheckoutEvents deletes risk_checkout_event rows older than the longest rule window (24 h); the
// api runs it hourly (jobs Every "risk.cleanup").
func (s *Service) CleanupCheckoutEvents(ctx context.Context) (int64, error) {
	tag, err := s.evalPool.Exec(ctx, `DELETE FROM risk_checkout_event WHERE created_at < now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(DeviceWindow.Seconds())))
	return tag.RowsAffected(), err
}

// Go runs fn in the background (see EvalDropped). Never blocks the caller.
func (s *Service) Go(ctx context.Context, what string, fn func(ctx context.Context) error) {
	select {
	case s.sem <- struct{}{}:
	default:
		EvalDropped.Add(1)
		s.log.Warn("risk: evaluation dropped (too many in flight)", "what", what)
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.sem }()
		defer func() {
			if r := recover(); r != nil {
				EvalFailed.Add(1)
				s.log.Error("risk: evaluation panicked", "what", what, "panic", fmt.Sprint(r))
			}
		}()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), evalTimeout)
		defer cancel()
		if err := fn(c); err != nil {
			EvalFailed.Add(1)
			s.log.Warn("risk: evaluation failed", "what", what, "err", err.Error())
		}
	}()
}

// Wait waits for the background evaluations started so far (tests, shutdown).
func (s *Service) Wait() { s.wg.Wait() }

// CheckoutInput is a created order for the checkout rules.
type CheckoutInput struct {
	OrderID, CustomerID, ShowID string
	CreatedAt                   time.Time
	AdmissionIssuedAt           *time.Time
	Items                       []OrderLine
	IP, DeviceHash              *string
}

// AfterCreate evaluates the checkout rules in the background.
func (s *Service) AfterCreate(ctx context.Context, in CheckoutInput) {
	s.Go(ctx, "checkout", func(c context.Context) error {
		_, err := s.EvaluateCheckout(c, in)
		return err
	})
}

// EvaluateCheckout records the order's IP / device, counts the fan-out, runs the rules and writes the flags.
// A fan-out that fires flags every customer in it (recordFanout); the other rules flag this customer.
func (s *Service) EvaluateCheckout(ctx context.Context, in CheckoutInput) ([]Hit, error) {
	if _, err := s.evalPool.Exec(ctx, `INSERT INTO risk_checkout_event (order_id, customer_id, show_id, ip, device_hash, created_at)
      VALUES ($1, $2, $3, $4::inet, $5, $6) ON CONFLICT (order_id) DO NOTHING`,
		in.OrderID, in.CustomerID, in.ShowID, in.IP, in.DeviceHash, in.CreatedAt); err != nil {
		return nil, err
	}
	// the threshold counts every distinct customer in the window
	var recent CheckoutRecent
	if in.IP != nil {
		if err := s.evalPool.QueryRow(ctx, `SELECT count(DISTINCT customer_id)::int FROM risk_checkout_event
          WHERE show_id = $1 AND ip = $2::inet AND created_at > $3 AND created_at <= $4`,
			in.ShowID, *in.IP, in.CreatedAt.Add(-IPWindow), in.CreatedAt).Scan(&recent.IPCustomers); err != nil {
			return nil, err
		}
	}
	if in.DeviceHash != nil {
		if err := s.evalPool.QueryRow(ctx, `SELECT count(DISTINCT customer_id)::int FROM risk_checkout_event
          WHERE show_id = $1 AND device_hash = $2 AND created_at > $3 AND created_at <= $4`,
			in.ShowID, *in.DeviceHash, in.CreatedAt.Add(-DeviceWindow), in.CreatedAt).Scan(&recent.DeviceCustomers); err != nil {
			return nil, err
		}
	}
	ev := CheckoutEvent{CreatedAt: in.CreatedAt, AdmissionIssuedAt: in.AdmissionIssuedAt, Items: in.Items, IP: in.IP, DeviceHash: in.DeviceHash}
	if len(in.Items) >= typeSweepMinTypes {
		rows, err := s.evalPool.Query(ctx, `SELECT id::text FROM ticket_type WHERE show_id = $1 AND mode = 'GA' AND status = 'ACTIVE'
          AND sale_starts_at <= $2 AND sale_ends_at > $2`, in.ShowID, in.CreatedAt)
		if err != nil {
			return nil, err
		}
		if ev.OnSaleTypes, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, err
		}
	}
	hits := EvaluateCheckout(ev, recent)
	var own []Hit
	for _, h := range hits {
		var members []fanoutMember
		var err error
		switch h.Rule {
		case IPFanoutOrder:
			members, err = s.unflaggedMembers(ctx, h.Rule, in.ShowID, "ip = $3::inet", *in.IP, in.CreatedAt.Add(-IPWindow), in.CreatedAt)
		case DeviceFanoutOrder:
			members, err = s.unflaggedMembers(ctx, h.Rule, in.ShowID, "device_hash = $3", *in.DeviceHash, in.CreatedAt.Add(-DeviceWindow), in.CreatedAt)
		default:
			own = append(own, h)
			continue
		}
		if err == nil {
			err = s.recordFanout(ctx, in.ShowID, members, h)
		}
		if err != nil {
			return hits, err
		}
	}
	var err error
	if len(own) > 0 {
		oid := in.OrderID
		_, err = s.Record(ctx, in.CustomerID, in.ShowID, &oid, own)
	}
	return hits, err
}

// AfterPaid evaluates PAYMENT_FANOUT for an order that just became PAID, in the background.
func (s *Service) AfterPaid(ctx context.Context, orderID string) {
	s.Go(ctx, "payment", func(c context.Context) error {
		_, err := s.EvaluatePaid(c, orderID)
		return err
	})
}

// EvaluatePaid: the order's paying attempt fingerprint, and the customers who paid the show with it. When
// PAYMENT_FANOUT fires every one of them is flagged (with their paid order).
func (s *Service) EvaluatePaid(ctx context.Context, orderID string) ([]Hit, error) {
	var showID string
	var fp *string
	err := s.evalPool.QueryRow(ctx, `SELECT o.show_id::text, a.payer_fingerprint
      FROM orders o JOIN payment_attempt a ON a.id = o.paid_attempt_id WHERE o.id = $1`, orderID).Scan(&showID, &fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return []Hit{}, nil
	}
	if err != nil {
		return nil, err
	}
	if fp == nil || !PayerSpecific(*fp) {
		return []Hit{}, nil
	}
	var customers int
	if err := s.evalPool.QueryRow(ctx, `SELECT count(DISTINCT o.customer_id)::int FROM payment_attempt a
      JOIN orders o ON o.id = a.order_id AND o.paid_attempt_id = a.id
      WHERE a.payer_fingerprint = $1 AND a.status = 'SUCCEEDED' AND o.show_id = $2`, *fp, showID).Scan(&customers); err != nil {
		return nil, err
	}
	hits := EvaluatePayment(*fp, customers)
	for _, h := range hits {
		// the payers not flagged yet, newest payment first, ≤ FanoutWriteCap
		members, err := collectMembers(s.evalPool.Query(ctx, `SELECT customer_id, order_id FROM (
            SELECT DISTINCT ON (o.customer_id) o.customer_id::text, o.id::text AS order_id, o.paid_at FROM payment_attempt a
              JOIN orders o ON o.id = a.order_id AND o.paid_attempt_id = a.id
             WHERE a.payer_fingerprint = $1 AND a.status = 'SUCCEEDED' AND o.show_id = $2
               AND NOT EXISTS (SELECT 1 FROM risk_flag f WHERE f.customer_id = o.customer_id AND f.show_id = $2
                                 AND f.rule = $3 AND f.status = 'OPEN' AND f.created_at > now() - $4::interval)
             ORDER BY o.customer_id, o.paid_at DESC NULLS LAST) m
          ORDER BY paid_at DESC NULLS LAST LIMIT $5`,
			*fp, showID, string(h.Rule), fmt.Sprintf("%d seconds", int(ScoreWindow.Seconds())), FanoutWriteCap))
		if err == nil {
			err = s.recordFanout(ctx, showID, members, h)
		}
		if err != nil {
			return hits, err
		}
	}
	return hits, nil
}

// TurnstileFailed records TURNSTILE_LOWSCORE for a checkout whose token was missing or invalid, in the
// background.
func (s *Service) TurnstileFailed(ctx context.Context, customerID, showID, reason, mode string) {
	s.Go(ctx, "turnstile", func(c context.Context) error {
		_, err := s.Record(c, customerID, showID, nil, []Hit{TurnstileFailed(reason, mode)})
		return err
	})
}

// ---------- backoffice ----------

// FlagView is one flag in the backoffice list. CustomerScore: the (customer, show) score now (OPEN flags of
// the last 24 h); Blocked: it refuses new holds.
type FlagView struct {
	ID            string         `json:"id"`
	CustomerID    string         `json:"customerId"`
	CustomerName  *string        `json:"customerName"`
	CustomerEmail *string        `json:"customerEmail"`
	CustomerState string         `json:"customerStatus"`
	ShowID        string         `json:"showId"`
	OrderID       *string        `json:"orderId"`
	Rule          string         `json:"rule"`
	Score         int            `json:"score"`
	Details       map[string]any `json:"details"`
	Status        string         `json:"status"`
	CreatedAt     time.Time      `json:"createdAt"`
	ResolvedAt    *time.Time     `json:"resolvedAt"`
	ResolvedBy    *string        `json:"resolvedBy"`
	CustomerScore int            `json:"customerScore"`
	Blocked       bool           `json:"blocked"`
}

// flagCols read the customer's display fields from commerce's customer projection (customer_proj c, LEFT
// JOINed: a customer the projection has not seen yet shows without name / e-mail and status ""). Its email
// is the ticket address (contact e-mail, else the login e-mail).
const flagCols = `f.id::text, f.customer_id::text, c.full_name, c.email, COALESCE(c.status, ''), f.show_id::text, f.order_id::text,
  f.rule, f.score, f.details, f.status, f.created_at, f.resolved_at, f.resolved_by::text,
  (SELECT coalesce(sum(g.score), 0)::int FROM risk_flag g WHERE g.customer_id = f.customer_id AND g.show_id = f.show_id
     AND g.status = 'OPEN' AND g.created_at > now() - interval '24 hours')`

func (s *Service) scanFlag(row pgx.Row) (FlagView, error) {
	var v FlagView
	err := row.Scan(&v.ID, &v.CustomerID, &v.CustomerName, &v.CustomerEmail, &v.CustomerState, &v.ShowID, &v.OrderID,
		&v.Rule, &v.Score, &v.Details, &v.Status, &v.CreatedAt, &v.ResolvedAt, &v.ResolvedBy, &v.CustomerScore)
	v.Blocked = Blocked(v.CustomerScore, s.blockScore)
	if v.Details == nil {
		v.Details = map[string]any{}
	}
	return v, err
}

// MaxList bounds one backoffice listing.
const MaxList = 500

// List: flags newest first, optionally of one show and / or one status.
func (s *Service) List(ctx context.Context, showID, status string) ([]FlagView, error) {
	var conds []string
	var args []any
	if showID != "" {
		args = append(args, showID)
		conds = append(conds, fmt.Sprintf("f.show_id = $%d", len(args)))
	}
	if status != "" {
		args = append(args, status)
		conds = append(conds, fmt.Sprintf("f.status = $%d", len(args)))
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+flagCols+` FROM risk_flag f LEFT JOIN customer_proj c ON c.customer_id = f.customer_id `+where+
		fmt.Sprintf(` ORDER BY f.created_at DESC, f.id LIMIT %d`, MaxList), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FlagView{}
	for rows.Next() {
		v, err := s.scanFlag(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) get(ctx context.Context, q querier, id string) (FlagView, error) {
	v, err := s.scanFlag(q.QueryRow(ctx, `SELECT `+flagCols+` FROM risk_flag f LEFT JOIN customer_proj c ON c.customer_id = f.customer_id WHERE f.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// lockOpen locks an OPEN flag; it returns its customer.
func lockOpen(ctx context.Context, q querier, id string) (customerID, showID string, err error) {
	var status string
	err = q.QueryRow(ctx, `SELECT customer_id::text, show_id::text, status FROM risk_flag WHERE id = $1 FOR UPDATE`, id).
		Scan(&customerID, &showID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	if status != StatusOpen {
		return "", "", ErrNotOpen
	}
	return customerID, showID, nil
}

// Dismiss: staff decided the flag is a human (audited RISK_FLAG_DISMISS); it no longer counts.
func (s *Service) Dismiss(ctx context.Context, id, staffID, reason string) (FlagView, error) {
	err := pgx.BeginFunc(ctx, s.pool, func(q pgx.Tx) error {
		cid, show, err := lockOpen(ctx, q, id)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE risk_flag SET status = 'DISMISSED', resolved_at = now(), resolved_by = $2 WHERE id = $1`,
			id, staffID); err != nil {
			return err
		}
		return audit(ctx, q, staffID, "RISK_FLAG_DISMISS", id, map[string]any{"customerId": cid, "showId": show, "reason": reason})
	})
	if err != nil {
		return FlagView{}, err
	}
	return s.get(ctx, s.pool, id)
}

// Action blocks the flag's customer through identity (CustomerAdminService.BlockCustomer: status locked,
// sessions revoked, the state event, identity's CUSTOMER_BLOCK audit and the blocklist marker, the same block
// as POST /admin/v1/waiting-room/customers/{cid}/block) and marks the flag ACTIONED, audited here as
// CUSTOMER_BLOCK {previousStatus, riskFlagId} and RISK_FLAG_ACTION. The block runs while this transaction
// holds the flag's row lock, so two staff members cannot action one flag twice; it is idempotent, so a commit
// failure after it leaves an OPEN flag of a blocked customer that a retry completes. The live waiting-room
// revocation step of the queue's flow runs in the queue process; here the marker already refuses the customer
// at the api (BuyerAuth) and at join. Paid orders are left to staff (05 §6.5).
func (s *Service) Action(ctx context.Context, id, staffID, reason string) (FlagView, error) {
	if s.customers == nil {
		return FlagView{}, ErrIdentityUnavailable
	}
	var cid string
	err := pgx.BeginFunc(ctx, s.pool, func(q pgx.Tx) error {
		c, show, err := lockOpen(ctx, q, id)
		if err != nil {
			return err
		}
		cid = c
		if reason == "" {
			reason = "risk flag " + id
		}
		prev, err := s.customers.Block(ctx, cid, reason, staffID)
		if err != nil {
			return err
		}
		if err := audit(ctx, q, staffID, "CUSTOMER_BLOCK", cid, map[string]any{"reason": reason, "previousStatus": prev,
			"riskFlagId": id}); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE risk_flag SET status = 'ACTIONED', resolved_at = now(), resolved_by = $2 WHERE id = $1`,
			id, staffID); err != nil {
			return err
		}
		return audit(ctx, q, staffID, "RISK_FLAG_ACTION", id, map[string]any{"customerId": cid, "showId": show, "reason": reason})
	})
	if err != nil {
		return FlagView{}, err
	}
	s.log.Warn("customer blocked from a risk flag", "customerId", cid, "flagId", id, "staffId", staffID)
	v, err := s.get(ctx, s.pool, id)
	if err != nil {
		return v, err
	}
	// the block is committed in identity; the projection learns it from its state event within the relay lag
	v.CustomerState = "locked"
	return v, nil
}

// querier is a pool, a connection or a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// audit writes one row of commerce's audit_log (unqualified: commerce's search_path) in q.
func audit(ctx context.Context, q querier, actor, action, target string, details any) error {
	b, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("audit details: %w", err)
	}
	_, err = q.Exec(ctx, `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1, $2, $3, $4, $5)`,
		uuid.NewString(), actor, action, target, string(b))
	return err
}
