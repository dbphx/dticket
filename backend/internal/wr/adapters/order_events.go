package adapters

// Order events from spec 02's transactional outbox (spec 06 §7.6). Only order.paid matters to the waiting
// room; order.expired / order.cancelled never free a checkout slot, so they are not even read.

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/outbox"
)

const OrderPaid = "order.paid"

// OrderEventCursor: CreatedAt is created_at as PG text, which keeps the microseconds that a time.Time round
// trip through millis would drop (the cursor compares on them).
type OrderEventCursor struct {
	ID        string
	CreatedAt string
}

// OrderRelease is one paid admission; QueueID is the queue of its session (whose `active` holds the jti), TtlMs
// its remaining lifetime (the rv:{jti} ttl when e:{cid} no longer holds the jti).
type OrderRelease struct {
	CustomerID, Jti, QueueID string
	TtlMs                    int64
	// End: an event named this admission (payload.admissionJti): end it. false: only the no-jti customer match in
	// main found it: free the slot only (see pg.PaidRelease.End). The same admission may come back twice, once per kind.
	End bool
}

// OrderPaidBatch is one poll of order.paid.
type OrderPaidBatch struct {
	// Count of new events after the cursor in this batch.
	Count int
	// Last is the cursor after this batch; nil = no new events.
	Last *OrderEventCursor
	// Releases are live admissions (of any non-ENDED session, in any queue) that the batch or the overlap
	// window has paid for.
	Releases []OrderRelease
}

type OrderEventSource interface {
	PollPaid(ctx context.Context, cursor *OrderEventCursor, limit int) (OrderPaidBatch, error)
}

// OutboxOverlapMs is the re-read window behind the cursor (see PgOutboxSource).
const OutboxOverlapMs = 30_000

const uuidPattern = `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`

// PgOutboxSource reads commerce's outbox (commerce.outbox since plan services-split Task 12), one set-based query
// per batch. Since Task 13 it is the WR_ORDER_EVENTS=outbox rollback only (KafkaOrderSource is the default);
// svc_waitingroom then needs ops/grant-commerce-outbox-to-wr.sql.
//
// outbox.created_at is DEFAULT now(), i.e. the START of the writing transaction: a row whose transaction
// commits late carries a created_at older than rows already consumed, so a plain keyset cursor would step
// over it and the customer's slot would stay held until the admission expires (<= 900 s). Each poll
// therefore also re-reads [cursor.created_at - 30 s, cursor]. Re-reads are idempotent and cheap: only
// admissions still unreleased, unrevoked and unexpired in a non-ENDED session match, and only those
// redeemed before the paying order began. LIMIT: an order transaction that commits more than 30 s after it
// began is still missed. Rows younger than SettleMs wait one more poll.
//
// An event naming its admission matches it while it is unrevoked even if already released: a no-jti payment
// (slot only) may have released it while its token lives on, and the named payment must still end it (GO-API-106).
//
// Which admission an event frees: payload.admissionJti (the admission the order was created with) names
// exactly one, in its own queue. A buyer may hold admissions in several queues at once; matching by
// customer alone would free their slot in every queue and over-admit the others. An event without an
// admissionJti (no waiting room at checkout, older rows) falls back to the customer match in `main` only.
type PgOutboxSource struct {
	pool      *pgxpool.Pool
	SettleMs  float64
	OverlapMs float64
}

func NewPgOutboxSource(pool *pgxpool.Pool) *PgOutboxSource {
	return &PgOutboxSource{pool: pool, SettleMs: 300, OverlapMs: OutboxOverlapMs}
}

const pollPaidSQL = `WITH batch AS (
         SELECT id, created_at, payload->>'customerId' AS cid, payload->>'admissionJti' AS jti FROM commerce.outbox
         WHERE type = $6
           AND ($1::timestamptz IS NULL OR (created_at, id) > ($1::timestamptz, $2::uuid))
           AND created_at < now() - make_interval(secs => $4::double precision / 1000)
         ORDER BY created_at, id LIMIT $3
       ), overlap AS (
         SELECT id, created_at, payload->>'customerId' AS cid, payload->>'admissionJti' AS jti FROM commerce.outbox
         WHERE type = $6 AND $1::timestamptz IS NOT NULL
           AND created_at >= $1::timestamptz - make_interval(secs => $5::double precision / 1000)
           AND (created_at, id) <= ($1::timestamptz, $2::uuid)
       ), ev AS (
         SELECT created_at, CASE WHEN cid ~* $7 THEN cid::uuid END AS cid, CASE WHEN jti ~* $7 THEN jti::uuid END AS jti FROM batch
         UNION ALL
         SELECT created_at, CASE WHEN cid ~* $7 THEN cid::uuid END AS cid, CASE WHEN jti ~* $7 THEN jti::uuid END AS jti FROM overlap
       ), rel AS (
         SELECT DISTINCT a.jti, a.customer_id, s.queue_id,
           GREATEST(0, (extract(epoch FROM a.expires_at - now()) * 1000))::bigint AS ttl_ms, ev.jti IS NOT NULL AS ends FROM ev
         JOIN waiting_room_admission a ON a.customer_id = ev.cid AND (ev.jti IS NULL OR a.jti = ev.jti)
         JOIN waiting_room_session s ON s.id = a.session_id
         WHERE (ev.jti IS NOT NULL OR s.queue_id = 'main')
           AND s.state <> 'ENDED' AND (ev.jti IS NOT NULL OR a.released_at IS NULL) AND a.revoked_at IS NULL
           AND a.expires_at > now() AND a.redeemed_at <= ev.created_at
       ), last AS (
         SELECT id, created_at FROM batch ORDER BY created_at DESC, id DESC LIMIT 1
       )
       SELECT 'r' AS k, jti::text AS a, customer_id::text AS b, queue_id::text AS q, ttl_ms AS t, ends AS e FROM rel
       UNION ALL SELECT 'l', id::text, created_at::text, NULL, NULL, NULL FROM last
       UNION ALL SELECT 'n', count(*)::text, NULL, NULL, NULL, NULL FROM batch`

func (s *PgOutboxSource) PollPaid(ctx context.Context, cursor *OrderEventCursor, limit int) (OrderPaidBatch, error) {
	var createdAt, id *string
	if cursor != nil {
		createdAt, id = &cursor.CreatedAt, &cursor.ID
	}
	rows, err := s.pool.Query(ctx, pollPaidSQL, createdAt, id, limit, s.SettleMs, s.OverlapMs, OrderPaid, uuidPattern)
	if err != nil {
		return OrderPaidBatch{}, err
	}
	defer rows.Close()
	out := OrderPaidBatch{Releases: []OrderRelease{}}
	for rows.Next() {
		var k, a string
		var b, q *string
		var ttl *int64
		var ends *bool
		if err := rows.Scan(&k, &a, &b, &q, &ttl, &ends); err != nil {
			return OrderPaidBatch{}, err
		}
		switch k {
		case "r":
			if b != nil && q != nil {
				r := OrderRelease{Jti: a, CustomerID: *b, QueueID: *q}
				if ttl != nil {
					r.TtlMs = *ttl
				}
				r.End = ends != nil && *ends
				out.Releases = append(out.Releases, r)
			}
		case "l":
			if b != nil {
				out.Last = &OrderEventCursor{ID: a, CreatedAt: *b}
			}
		default:
			n, err := strconv.Atoi(a)
			if err != nil {
				return OrderPaidBatch{}, err
			}
			out.Count = n
		}
	}
	return out, rows.Err()
}

// InsertOrderEvent is dev/test: what commerce writes when an order is paid (tools/dev/order-paid.ts), a row of
// commerce.outbox through outbox.Add in its own transaction (search_path commerce for that transaction: the
// queue's own is public). An empty aggregate defaults to "order"; the key is payload.orderId, else
// payload.customerId, else the row's own id.
func InsertOrderEvent(ctx context.Context, pool *pgxpool.Pool, typ string, payload any, aggregate string) (string, error) {
	if aggregate == "" {
		aggregate = "order"
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	var p map[string]any
	_ = json.Unmarshal(b, &p) // a non-object payload has no key field
	key, _ := p["orderId"].(string)
	if key == "" {
		key, _ = p["customerId"].(string)
	}
	if key == "" {
		key = uuid.NewString()
	}
	var id string
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL search_path = commerce`); err != nil {
			return err
		}
		id, err = outbox.AddID(ctx, tx, aggregate, key, typ, json.RawMessage(b))
		return err
	})
	return id, err
}
