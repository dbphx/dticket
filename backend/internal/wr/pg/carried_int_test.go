//go:build int

package pg

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

// Carried buyers (spec 06 §6): orders PENDING_PAYMENT with an ACTIVE hold and no admission, on the shows a
// queue covers.

type carriedShow struct{ EventID, ShowID string }

func seedCarriedShow(t *testing.T, pool *pgxpool.Pool) carriedShow {
	t.Helper()
	var s carriedShow
	var cat, venue string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`, "carried-"+uuid.NewString()[:8], cat).Scan(&s.EventID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	return s
}

type carriedOrderOpts struct {
	Jti         string        // admission_jti; "" = NULL
	EmptyJti    bool          // admission_jti = ''
	OrderStatus string        // default PENDING_PAYMENT
	HoldStatus  string        // default ACTIVE
	HoldTTL     time.Duration // default 10 min; negative = already past
}

// seedCarriedOrder inserts a customer, an order on s and its hold; returns the order id and the hold expiry ms.
func seedCarriedOrder(t *testing.T, pool *pgxpool.Pool, s carriedShow, o carriedOrderOpts) (string, int64) {
	t.Helper()
	if o.OrderStatus == "" {
		o.OrderStatus = "PENDING_PAYMENT"
	}
	if o.HoldStatus == "" {
		o.HoldStatus = "ACTIVE"
	}
	if o.HoldTTL == 0 {
		o.HoldTTL = 10 * time.Minute
	}
	var jti any
	if o.Jti != "" {
		jti = o.Jti
	} else if o.EmptyJti {
		jti = ""
	}
	cid, oid, hid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exp := time.Now().Add(o.HoldTTL).UTC().Truncate(time.Millisecond)
	_, err := pool.Exec(ctx, `INSERT INTO identity.customer (id, phone) VALUES ($1, $2)`, cid, "+84"+cid[:9])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, hold_id,
        subtotal_amount, total_amount, pricing_snapshot, expires_at, admission_jti)
      VALUES ($1, $2, $3, $4, $5, $6, $7, 100, 100, '{}', $8, $9)`,
		oid, "C"+oid[:8], cid, s.EventID, s.ShowID, o.OrderStatus, hid, exp, jti)
	require.NoError(t, err)
	var ended any
	if o.HoldStatus != "ACTIVE" {
		ended = time.Now()
	}
	_, err = pool.Exec(ctx, `INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty, ended_at)
      VALUES ($1, $2, $3, $4, $5, $6, 1, $7)`, hid, oid, s.ShowID, cid, o.HoldStatus, exp, ended)
	require.NoError(t, err)
	return oid, exp.UnixMilli()
}

type admissionOpts struct{ Released, Expired, Revoked bool }

func seedAdmission(t *testing.T, pool *pgxpool.Pool, sid, jti string, o admissionOpts) {
	t.Helper()
	now := time.Now()
	exp := now.Add(10 * time.Minute)
	var rel, rev any
	if o.Expired {
		exp = now.Add(-time.Minute)
	}
	if o.Released {
		rel = now
	}
	if o.Revoked {
		rev = now
	}
	_, err := pool.Exec(ctx, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, released_at, revoked_at)
      VALUES ($1, $2, $3, 1, 'k', 't', $4, $5, $6, $7)`, jti, sid, uuid.NewString(), now, exp, rel, rev)
	require.NoError(t, err)
}

func carriedIDs(rows []CarriedOrder) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.OrderID
	}
	slices.Sort(out)
	return out
}

func sorted(xs ...string) []string { slices.Sort(xs); return xs }

func TestCarriedOrders(t *testing.T) {
	c := startPgCtx(t)
	repo := NewRepo(c.pool)
	reset := func(t *testing.T) {
		c.truncateAll(t)
		_, err := c.pool.Exec(ctx, `TRUNCATE hold, orders, identity.customer, show, event, venue, category CASCADE`)
		require.NoError(t, err)
	}

	t.Run("only PENDING_PAYMENT orders with a live ACTIVE hold and no admission, scored by the hold expiry", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		carried, exp := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{})
		emptyJti, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{EmptyJti: true})
		liveSid := c.seedSession(t, "ACTIVE", s.EventID)
		liveJti := uuid.NewString()
		seedAdmission(t, c.pool, liveSid, liveJti, admissionOpts{})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: liveJti}) // came through the queue
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "PAID", HoldStatus: "CONVERTED"}) // paid
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "EXPIRED", HoldStatus: "EXPIRED"})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "CANCELLED", HoldStatus: "RELEASED"})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: -time.Second}) // hold past, sweeper not run yet

		rows, err := repo.CarriedOrders(ctx, s.EventID, liveSid)
		require.NoError(t, err)
		require.Equal(t, sorted(carried, emptyJti), carriedIDs(rows))
		for _, r := range rows {
			if r.OrderID == carried {
				require.Equal(t, exp, r.ExpiresAtMs)
			}
		}
	})

	// switch ON -> OFF -> ON: a buyer admitted in an earlier session still holds a PENDING_PAYMENT order with
	// that session's jti while the new session's `active` is empty, so that order must count as carried
	t.Run("carried unless its jti is a live admission of the current session", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		s1 := c.seedSession(t, "ENDED", s.EventID)
		s2 := c.seedSession(t, "ACTIVE", s.EventID)
		oldJti, liveJti, relJti, expJti, revJti := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		seedAdmission(t, c.pool, s1, oldJti, admissionOpts{})
		seedAdmission(t, c.pool, s2, liveJti, admissionOpts{})
		seedAdmission(t, c.pool, s2, relJti, admissionOpts{Released: true})
		seedAdmission(t, c.pool, s2, expJti, admissionOpts{Expired: true})
		seedAdmission(t, c.pool, s2, revJti, admissionOpts{Revoked: true})
		prev, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: oldJti})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: liveJti}) // already an active member under its jti
		rel, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: relJti})
		exp, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: expJti})
		rev, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: revJti})

		rows, err := repo.CarriedOrders(ctx, s.EventID, s2)
		require.NoError(t, err)
		require.Equal(t, sorted(prev, rel, exp, rev), carriedIDs(rows))
	})

	t.Run("longest-lasting holds first, so past the cap those are the ones kept", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		short, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: time.Minute})
		long, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: 20 * time.Minute})
		rows, err := repo.CarriedOrders(ctx, s.EventID, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, []string{long, short}, []string{rows[0].OrderID, rows[1].OrderID}, "ORDER BY expires_at DESC before LIMIT")
	})

	t.Run("event queue E counts only E's orders; main counts none (an event is gated only by its own queue)", func(t *testing.T) {
		reset(t)
		e, other := seedCarriedShow(t, c.pool), seedCarriedShow(t, c.pool)
		onE, _ := seedCarriedOrder(t, c.pool, e, carriedOrderOpts{})
		onOther, _ := seedCarriedOrder(t, c.pool, other, carriedOrderOpts{})
		ids := func(qid string) []string {
			rows, err := repo.CarriedOrders(ctx, qid, uuid.NewString())
			require.NoError(t, err)
			return carriedIDs(rows)
		}

		// main live, no event queue: main counts nothing ("" is main too)
		c.seedSession(t, "ACTIVE", core.MainQid)
		require.Empty(t, ids(core.MainQid))
		require.Empty(t, ids(""))
		require.Equal(t, []string{onE}, ids(e.EventID))

		// E gets its own queue (even scheduled): E counts E's order, main still none
		eSid := c.seedSession(t, "SCHEDULED", e.EventID)
		require.Empty(t, ids(core.MainQid))
		require.Equal(t, []string{onE}, ids(e.EventID))
		require.Equal(t, []string{onOther}, ids(other.EventID))

		// E's queue ended: main does not take E over
		_, err := c.pool.Exec(ctx, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, eSid)
		require.NoError(t, err)
		require.Empty(t, ids(core.MainQid))
	})

	t.Run("an invalid qid is an error, not a full scan", func(t *testing.T) {
		_, err := repo.CarriedOrders(ctx, "NOT-A-QID", uuid.NewString())
		require.Error(t, err)
	})

	// partial indexes over the in-flight rows only (orders_pending_expiry / hold_expiry_idx) and the unique
	// order_id / pkey lookups: no new index is needed, the query never reads paid or ended rows
	t.Run("the query is served by existing indexes", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		for range 50 {
			seedCarriedOrder(t, c.pool, s, carriedOrderOpts{})
		}
		_, err := c.pool.Exec(ctx, `ANALYZE hold; ANALYZE orders`)
		require.NoError(t, err)
		tx, err := c.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SET LOCAL enable_seqscan = off`)
		require.NoError(t, err)
		explain := func(sql string, args ...any) string {
			var plan string
			rows, err := tx.Query(ctx, `EXPLAIN `+sql, args...)
			require.NoError(t, err)
			for rows.Next() {
				var line string
				require.NoError(t, rows.Scan(&line))
				plan += line + "\n"
			}
			require.NoError(t, rows.Err())
			return plan
		}
		for _, plan := range []string{explain(carriedEventSQL, s.EventID, uuid.NewString())} {
			require.NotContains(t, plan, "Seq Scan", plan)
			require.True(t, strings.Contains(plan, "orders_pending_expiry") || strings.Contains(plan, "hold_expiry_idx"), plan)
		}
	})
}
