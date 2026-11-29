//go:build int

package orders

// Per-event waiting rooms (GO-API-51, GO-API-73): the admission guard checks the order's own queue: the
// show's event queue while E's gate is on (a session that is not ENDED); with the gate off the order passes
// without an admission. main never gates an event's order. An admission for one queue never buys in another.

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

// seedQueueLive makes queue qid live: a PG session (event_id = the event for an event queue) and its
// Redis cfg + boot, epoch ep.
func (e *env) seedQueueLive(t *testing.T, qid string, ep int64) {
	t.Helper()
	sid := uuid.NewString()
	var eventID any
	if qid != core.MainQid {
		eventID = qid
	}
	pre := time.Now().Add(-20 * time.Minute)
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate,
		hold_rate, hold_budget, created_by, event_id) VALUES ($1, $2, $3, 'ACTIVE', $4, $5, 70, 150, 6, $6, $7::uuid)`,
		sid, qid, ep, pre, pre.Add(15*time.Minute), uuid.NewString(), eventID)
	require.NoError(t, err)
	qk := core.NewKeys(qid)
	require.NoError(t, e.rdb.Set(bg, qk.Boot, "test-boot", 0).Err())
	require.NoError(t, e.rdb.HSet(bg, qk.Cfg, "state", "ACTIVE", "epoch", strconv.FormatInt(ep, 10), "sessionId", sid,
		"holdRate", "150", "holdBudget", "6").Err())
}

// admittedIn: a buyer admitted in queue qid (e:{cid} of that queue) and its admission token. qid "" signs
// a token without the qid claim (an admission minted before per-event queues), admitted in main.
func (e *env) admittedIn(t *testing.T, qid string, ep int64) admittedT {
	t.Helper()
	b := e.buyer(t)
	jti := uuid.NewString()
	inQ := qid
	if inQ == "" {
		inQ = core.MainQid
	}
	require.NoError(t, e.rdb.HSet(bg, core.NewKeys(inQ).Entry(b.cid), "status", "ADMITTED", "jti", jti, "holdsUsed", "0", "seq", "1").Err())
	now := time.Now().Unix()
	c := jwt.MapClaims{"ep": ep, "seq": 1, "iss": "dticket-wr", "aud": "dticket-api", "sub": b.cid, "jti": jti,
		"iat": now, "nbf": now, "exp": now + 900}
	if qid != "" {
		c["qid"] = qid
	}
	return admittedT{buyerT: b, jti: jti, token: e.queue.sign(t, c)}
}

func (e *env) orderOf(s seededShow, a admittedT) (int, errBody, string) {
	h := map[string]string{"Idempotency-Key": uuid.NewString(), "Authorization": a.auth}
	if a.token != "" {
		h["X-Admission-Token"] = a.token
	}
	r := e.doBody("POST", "/v1/me/orders", gaBody(s, 1), h)
	var b errBody
	_ = json.Unmarshal(r.Body.Bytes(), &b)
	return r.Code, b, r.Body.String()
}

func eventQueueURL(s seededShow) string {
	return "/waiting?return=/checkout/" + s.Slug + "&event=" + s.EventID
}

func TestGuardUsesEventQueue(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	// E live, main off
	ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
	e.seedQueueLive(t, ev.EventID, 3)

	// no admission → ADMISSION_REQUIRED pointing at E's waiting room
	b := e.buyer(t)
	code, body, raw := e.orderOf(ev, admittedT{buyerT: b})
	require.Equal(t, 403, code, raw)
	require.Equal(t, "ADMISSION_REQUIRED", body.Error.Code)
	require.Equal(t, map[string]any{"queueUrl": eventQueueURL(ev)}, body.Error.Details)

	// E's admission → 201, its jti kept on the order
	a := e.admittedIn(t, ev.EventID, 3)
	code, _, raw = e.orderOf(ev, a)
	require.Equal(t, 201, code, raw)
	var jti string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT admission_jti FROM orders WHERE customer_id = $1`, a.cid).Scan(&jti))
	require.Equal(t, a.jti, jti)

	// E's budget is E's: the hold is counted in wr:{E}:e:{cid}, not main
	used, err := e.rdb.HGet(bg, core.NewKeys(ev.EventID).Entry(a.cid), "holdsUsed").Int()
	require.NoError(t, err)
	require.Equal(t, 1, used)

	// the default show's event has no queue and main is off → no admission needed there
	code, _, raw = e.orderOf(e.show, admittedT{buyerT: e.buyer(t)})
	require.Equal(t, 201, code, raw)
}

func TestGuardRefusesOtherQueueAdmission(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	evA := seedShow(t, e.pool, showOpts{Capacity: 1000})
	evB := seedShow(t, e.pool, showOpts{Capacity: 1000})
	e.seedQueueLive(t, evA.EventID, 4)
	e.seedQueueLive(t, evB.EventID, 4) // same epoch on purpose: only the qid tells them apart
	e.seedQueueLive(t, core.MainQid, 4)

	forB := e.admittedIn(t, evB.EventID, 4)
	code, body, raw := e.orderOf(evA, forB)
	require.Equal(t, 403, code, raw)
	require.Equal(t, "ADMISSION_INVALID", body.Error.Code)

	forMain := e.admittedIn(t, core.MainQid, 4)
	code, body, raw = e.orderOf(evA, forMain)
	require.Equal(t, 403, code, raw)
	require.Equal(t, "ADMISSION_INVALID", body.Error.Code)

	// an old admission (no qid claim) counts as main: it does not buy in E either
	legacy := e.admittedIn(t, "", 4)
	code, body, raw = e.orderOf(evA, legacy)
	require.Equal(t, 403, code, raw)
	require.Equal(t, "ADMISSION_INVALID", body.Error.Code)

	// and each admission buys in its own queue
	forA := e.admittedIn(t, evA.EventID, 4)
	code, _, raw = e.orderOf(evA, forA)
	require.Equal(t, 201, code, raw)
	code, _, raw = e.orderOf(evB, forB)
	require.Equal(t, 201, code, raw)
	// a show whose event has no gate: no admission is checked at all (main live or not)
	code, _, raw = e.orderOf(e.show, e.admittedIn(t, evA.EventID, 4))
	require.Equal(t, 201, code, raw)
	code, _, raw = e.orderOf(e.show, forMain)
	require.Equal(t, 201, code, raw)
}

// main live, the event's gate off: main does not gate the event's orders; it still decides an order whose
// body names no show (the handler rejects that one).
func TestGuardMainDoesNotGateEvents(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedQueueLive(t, core.MainQid, 7)

	code, _, raw := e.orderOf(e.show, admittedT{buyerT: e.buyer(t)})
	require.Equal(t, 201, code, raw)
	code, _, raw = e.orderOf(e.show, e.admittedIn(t, core.MainQid, 7))
	require.Equal(t, 201, code, raw)

	// a body the guard cannot read a showId from: main decides (today's queueUrl), the handler rejects later
	b := e.buyer(t)
	r := e.doBody("POST", "/v1/me/orders", `{"showId":`, map[string]string{"Authorization": b.auth, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, map[string]any{"queueUrl": "/waiting?return=%2Fv1%2Fme%2Forders"}, errOf(t, r).Error.Details)
	a := e.admittedIn(t, core.MainQid, 7)
	r = e.doBody("POST", "/v1/me/orders", `{"showId":`, map[string]string{"Authorization": a.auth,
		"X-Admission-Token": a.token, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 400, r.Code, r.Body.String())
}

// Review Focus 1: E's gate on, with main off and with main live: an order without E's admission is refused
// either way, E's admission buys, main's admission is refused.
func TestGuardGateOnWhateverMain(t *testing.T) {
	e := startEnv(t)
	for _, mainLive := range []bool{false, true} {
		t.Run(fmt.Sprintf("main live=%v", mainLive), func(t *testing.T) {
			e.reset(t)
			ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
			e.seedQueueLive(t, ev.EventID, 3)
			if mainLive {
				e.seedQueueLive(t, core.MainQid, 3)
			}
			b := e.buyer(t)
			code, body, raw := e.orderOf(ev, admittedT{buyerT: b})
			require.Equal(t, 403, code, raw)
			require.Equal(t, "ADMISSION_REQUIRED", body.Error.Code)
			require.Equal(t, map[string]any{"queueUrl": eventQueueURL(ev)}, body.Error.Details)
			require.Zero(t, e.ordersOf(t, b.cid))

			m := e.admittedIn(t, core.MainQid, 3)
			code, body, raw = e.orderOf(ev, m)
			require.Equal(t, 403, code, raw)
			require.Equal(t, "ADMISSION_INVALID", body.Error.Code)
			require.Zero(t, e.ordersOf(t, m.cid))

			code, _, raw = e.orderOf(ev, e.admittedIn(t, ev.EventID, 3))
			require.Equal(t, 201, code, raw)
		})
	}
}

// Review Focus 1: E's gate off with main live: E's orders pass without an admission.
func TestGuardGateOffMainLive(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
	e.seedQueueLive(t, core.MainQid, 3)
	b := e.buyer(t)
	code, _, raw := e.orderOf(ev, admittedT{buyerT: b})
	require.Equal(t, 201, code, raw)
	require.Equal(t, 1, e.ordersOf(t, b.cid))
	var jti *string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT admission_jti FROM orders WHERE customer_id = $1`, b.cid).Scan(&jti))
	require.Nil(t, jti, "no admission was checked")
}

// paddedBody is a valid order for s with > 16 KiB of whitespace inside (decodeStrict accepts it).
func paddedBody(s seededShow) string {
	return fmt.Sprintf(`{"showId":%q,%s"items":[{"ticketTypeId":%q,"qty":1}]}`, s.ShowID, strings.Repeat(" ", 17<<10), s.TTID)
}

func TestGuardPaddedBodyStaysInItsQueue(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
	e.seedQueueLive(t, ev.EventID, 3)
	orders := func(cid string) int {
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM orders WHERE customer_id = $1`, cid).Scan(&n))
		return n
	}

	// E live, main off: a padded body still needs E's admission
	b := e.buyer(t)
	r := e.doBody("POST", "/v1/me/orders", paddedBody(ev), map[string]string{"Authorization": b.auth, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, "ADMISSION_REQUIRED", errOf(t, r).Error.Code)
	require.Equal(t, map[string]any{"queueUrl": eventQueueURL(ev)}, errOf(t, r).Error.Details)
	require.Zero(t, orders(b.cid))

	// main live too: a main admission does not buy E through a padded body
	e.seedQueueLive(t, core.MainQid, 3)
	a := e.admittedIn(t, core.MainQid, 3)
	r = e.doBody("POST", "/v1/me/orders", paddedBody(ev), map[string]string{"Authorization": a.auth,
		"X-Admission-Token": a.token, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 403, r.Code, r.Body.String())
	require.Equal(t, "ADMISSION_INVALID", errOf(t, r).Error.Code)
	require.Zero(t, orders(a.cid))

	// and E's admission buys with the same padded body
	ea := e.admittedIn(t, ev.EventID, 3)
	r = e.doBody("POST", "/v1/me/orders", paddedBody(ev), map[string]string{"Authorization": ea.auth,
		"X-Admission-Token": ea.token, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 201, r.Code, r.Body.String())
}

// The go-live / end window: PG already resolves the show's event to E (prequeue_at has come) while E's
// Redis cfg still says OFF until its controller ticks. E's gate is on, so the order never passes without
// E's admission: 503 INVENTORY_BUSY retryAfterS 1, whatever main's state (main is never consulted for E).
func TestGuardEventQueueGoLiveWindow(t *testing.T) {
	e := startEnv(t)
	for _, mainLive := range []bool{false, true} {
		t.Run(fmt.Sprintf("main live=%v", mainLive), func(t *testing.T) {
			e.reset(t)
			ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
			e.seedQueueLive(t, ev.EventID, 5)
			require.NoError(t, e.rdb.HSet(bg, core.NewKeys(ev.EventID).Cfg, "state", "OFF").Err())
			if mainLive {
				e.seedQueueLive(t, core.MainQid, 5)
			}
			for _, a := range []admittedT{{buyerT: e.buyer(t)}, e.admittedIn(t, core.MainQid, 5)} {
				code, body, raw := e.orderOf(ev, a)
				require.Equal(t, 503, code, raw)
				require.Equal(t, "INVENTORY_BUSY", body.Error.Code)
				require.EqualValues(t, 1, body.Error.Details["retryAfterS"])
				require.Zero(t, e.ordersOf(t, a.cid))
			}
		})
	}
}

// seedQueueSession inserts a PG session for queue qid in state st with prequeue_at = pre, opens_at = pre+15m
// (no Redis cfg: a scheduled queue's controller has not ticked yet). Returns prequeue_at and opens_at.
func (e *env) seedQueueSession(t *testing.T, qid, st string, ep int64, pre time.Time) (time.Time, time.Time) {
	t.Helper()
	var eventID any
	if qid != core.MainQid {
		eventID = qid
	}
	pre = pre.UTC().Truncate(time.Second)
	opens := pre.Add(15 * time.Minute)
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate,
		hold_rate, hold_budget, created_by, event_id) VALUES ($1, $2, $3, $4, $5, $6, 70, 150, 6, $7, $8::uuid)`,
		uuid.NewString(), qid, ep, st, pre, opens, uuid.NewString(), eventID)
	require.NoError(t, err)
	return pre, opens
}

func (e *env) ordersOf(t *testing.T, cid string) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM orders WHERE customer_id = $1`, cid).Scan(&n))
	return n
}

func requireQueueNotOpen(t *testing.T, code int, body errBody, raw string, pre, opens time.Time) {
	t.Helper()
	require.Equal(t, 409, code, raw)
	require.Equal(t, "SALES_CLOSED", body.Error.Code, raw)
	require.Equal(t, map[string]any{"reason": "QUEUE_NOT_OPEN", "prequeueAt": pre.Format(time.RFC3339),
		"opensAt": opens.Format(time.RFC3339)}, body.Error.Details)
}

// The event is ON_SALE and its ticket type's sale window is open, but E's own waiting room is only
// SCHEDULED (prequeue_at in an hour): nobody may buy before E's queue opens, whatever main's state.
func TestGuardEventQueueNotOpen(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
	pre, opens := e.seedQueueSession(t, ev.EventID, "SCHEDULED", 1, time.Now().Add(time.Hour))

	t.Run("main off: an order with no admission is refused QUEUE_NOT_OPEN", func(t *testing.T) {
		b := e.buyer(t)
		code, body, raw := e.orderOf(ev, admittedT{buyerT: b})
		requireQueueNotOpen(t, code, body, raw, pre, opens)
		require.Zero(t, e.ordersOf(t, b.cid))
	})
	t.Run("main live: main's admission does not buy before E's queue opens", func(t *testing.T) {
		e.seedQueueLive(t, core.MainQid, 2)
		a := e.admittedIn(t, core.MainQid, 2)
		code, body, raw := e.orderOf(ev, a)
		requireQueueNotOpen(t, code, body, raw, pre, opens)
		require.Zero(t, e.ordersOf(t, a.cid))
		// a show of another event (no gate of its own) buys without any admission
		code, _, raw = e.orderOf(e.show, admittedT{buyerT: e.buyer(t)})
		require.Equal(t, 201, code, raw)
	})
}

func TestGuardEventQueueEndedAsBefore(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := seedShow(t, e.pool, showOpts{Capacity: 1000})
	// an ENDED session, even one whose prequeue_at lies in the future, blocks nothing
	e.seedQueueSession(t, ev.EventID, "ENDED", 1, time.Now().Add(time.Hour))
	code, _, raw := e.orderOf(ev, admittedT{buyerT: e.buyer(t)})
	require.Equal(t, 201, code, raw)
}

func TestGuardMainScheduledDoesNotBlock(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	// main's own upcoming session is site-wide: it does not refuse orders before it opens
	e.seedQueueSession(t, core.MainQid, "SCHEDULED", 1, time.Now().Add(time.Hour))
	code, _, raw := e.orderOf(e.show, admittedT{buyerT: e.buyer(t)})
	require.Equal(t, 201, code, raw)
}
